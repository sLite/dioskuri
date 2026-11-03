package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/term"

	"dioskuri/internal/disks"
	"dioskuri/internal/execx"
	"dioskuri/internal/history"
	"dioskuri/internal/mounts"
	"dioskuri/internal/paths"
	"dioskuri/internal/report"
	"dioskuri/internal/restic"
)

var diskNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

const minPasswordLen = 12

// runEnroll formats a disk and creates its repository. It is interactive and
// root-only on purpose: it is the only destructive operation.
func runEnroll(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("enroll", flag.ExitOnError)
	name := fs.String("name", "", "disk name, for example castor")
	device := fs.String("device", "", "whole-disk device, for example /dev/sdb")
	allowNonUSB := fs.Bool("allow-non-usb", false, "allow disks not attached over USB")
	fs.Parse(args)
	log := newLogger(false)

	if os.Geteuid() != 0 {
		return errors.New("enroll must run as root")
	}
	if !diskNameRe.MatchString(*name) {
		return errors.New("--name must be lowercase letters, digits, and dashes")
	}
	if *device == "" {
		return errors.New("--device is required")
	}
	if err := os.MkdirAll(paths.StateDir, 0o750); err != nil {
		return err
	}
	store, err := history.Open(paths.HistoryDB)
	if err != nil {
		return err
	}
	defer store.Close()
	if _, err := store.Disk(ctx, *name); err == nil {
		return fmt.Errorf("disk %s is already enrolled", *name)
	}

	runner := execx.OS{Log: log}
	devs, err := disks.List(ctx, runner, *device)
	if err != nil {
		return err
	}
	if len(devs) != 1 {
		return fmt.Errorf("%s: expected one device", *device)
	}
	dev := devs[0]
	if err := disks.CheckEligible(dev, *allowNonUSB); err != nil {
		return err
	}

	fmt.Printf("Device:  %s\nModel:   %s\nSize:    %s\nContent:\n", dev.Path, strings.TrimSpace(dev.Model), report.Bytes(dev.Size))
	for _, c := range dev.Children {
		fmt.Printf("  %s %s %s %s\n", c.Path, c.FSType, c.Label, c.UUID)
	}
	if len(dev.Children) == 0 {
		fmt.Println("  (no partitions)")
	}
	fmt.Printf("\nALL DATA ON %s WILL BE DESTROYED.\nType the device name (%s) to continue: ", dev.Path, dev.Name)
	answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if strings.TrimSpace(answer) != dev.Name {
		return errors.New("aborted")
	}
	password, err := readNewPassword()
	if err != nil {
		return err
	}
	defer clear(password)

	log.Warn("formatting disk for enrollment", "device", dev.Path, "name", *name)
	part, err := disks.Format(ctx, runner, dev, *name)
	if err != nil {
		return err
	}
	if _, err := store.Disk(ctx, *name); err == nil {
		return fmt.Errorf("disk %s is already enrolled", *name)
	}

	mp, err := os.MkdirTemp("/run", "dioskuri-enroll-")
	if err != nil {
		return err
	}
	defer os.Remove(mp)
	if err := mounts.Disk(ctx, runner, part.UUID, mp); err != nil {
		return err
	}
	defer func() {
		if err := mounts.Unmount(context.WithoutCancel(ctx), runner, mp); err != nil {
			log.Error("unmount failed", "path", mp, "err", err)
		}
	}()

	repoDir := filepath.Join(mp, paths.RepoSubdir)
	if err := os.MkdirAll(paths.CacheDir, 0o700); err != nil {
		return err
	}
	repo := &restic.Repo{Runner: runner, Path: repoDir, CacheDir: paths.CacheDir, Password: password}
	fmt.Println("Creating restic repository...")
	if err := repo.Init(ctx); err != nil {
		return err
	}
	id, err := repo.ID(ctx)
	if err != nil {
		return err
	}
	size, free, err := disks.Space(mp)
	if err != nil {
		return err
	}
	now := time.Now()
	d := history.Disk{Name: *name, FSUUID: part.UUID, RepoID: id, EnrolledAt: now, LastSeenAt: now, SizeBytes: size, FreeBytes: free}
	if err := store.AddDisk(ctx, d); err != nil {
		return err
	}
	log.Info("disk enrolled", "name", *name, "fs_uuid", part.UUID, "repo_id", id)
	fmt.Printf("\nEnrolled %s: filesystem %s, repository %s, %s free.\n", *name, part.UUID, id, report.Bytes(free))
	fmt.Println("Store the repository password in your password manager; without it there is no restore.")
	return nil
}

func readNewPassword() ([]byte, error) {
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return nil, fmt.Errorf("a terminal is required to enter the password: %w", err)
	}
	defer tty.Close()
	fd := int(tty.Fd())
	fmt.Print("Repository password: ")
	p1, err := term.ReadPassword(fd)
	fmt.Println()
	if err != nil {
		return nil, err
	}
	if len(p1) < minPasswordLen {
		return nil, fmt.Errorf("password must have at least %d characters", minPasswordLen)
	}
	fmt.Print("Repeat password: ")
	p2, err := term.ReadPassword(fd)
	fmt.Println()
	defer clear(p2)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(p1, p2) {
		clear(p1)
		return nil, errors.New("passwords do not match")
	}
	return p1, nil
}
