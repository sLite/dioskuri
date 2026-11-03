// Package mounts mounts and unmounts backup sources and the backup disk.
package mounts

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"

	"dioskuri/internal/execx"
	"dioskuri/internal/hosts"
	"dioskuri/internal/paths"
)

// SSHFS mounts remote "/" read-only at mountpoint. sftpServer, if set, is the
// remote command sshfs runs instead of the SFTP subsystem, used unchanged.
func SSHFS(ctx context.Context, r execx.Runner, h hosts.SSH, sftpServer, mountpoint string, compression bool) error {
	if err := os.MkdirAll(mountpoint, 0o700); err != nil {
		return err
	}
	compress := "no"
	if compression {
		compress = "yes"
	}
	// no_contain_symlinks: sshfs 3.7.6 (CVE-2026-47187) by default answers
	// readlink with EPERM for absolute or ".." targets, which restic then
	// records as unreadable. The protection is for local programs that follow
	// symlinks into the server's files; restic only stores link targets, the
	// mount is read-only, and only the root agent can reach it.
	opts := []string{"ro", "compression=" + compress, "idmap=none", "no_contain_symlinks", "port=" + fmt.Sprint(h.Port)}
	opts = append(opts, h.Options()...)
	if sftpServer != "" {
		opts = append(opts, "sftp_server="+sftpServer)
	}
	args := []string{"-o", strings.Join(opts, ","), h.Dest + ":/", mountpoint}
	_, err := r.Run(ctx, execx.Cmd{Path: paths.SSHFS, Args: args})
	return err
}

// CIFSOptions configures an SMB mount.
type CIFSOptions struct {
	Share       string
	Credentials string
	Version     string
}

// CIFS mounts an SMB share read-only with encryption.
func CIFS(ctx context.Context, r execx.Runner, o CIFSOptions, mountpoint string) error {
	if err := os.MkdirAll(mountpoint, 0o700); err != nil {
		return err
	}
	opts := "ro,seal,vers=" + o.Version + ",credentials=" + o.Credentials + ",iocharset=utf8,nosuid,nodev,noexec"
	_, err := r.Run(ctx, execx.Cmd{Path: paths.Mount, Args: []string{"-t", "cifs", "-o", opts, o.Share, mountpoint}})
	return err
}

// Disk mounts an ext4 backup disk by filesystem UUID.
func Disk(ctx context.Context, r execx.Runner, fsUUID, mountpoint string) error {
	if err := os.MkdirAll(mountpoint, 0o700); err != nil {
		return err
	}
	_, err := r.Run(ctx, execx.Cmd{Path: paths.Mount, Args: []string{"-t", "ext4", "-o", "nosuid,nodev,noexec,noatime", "UUID=" + fsUUID, mountpoint}})
	return err
}

// Unmount unmounts mountpoint if it is mounted.
func Unmount(ctx context.Context, r execx.Runner, mountpoint string) error {
	mounted, err := IsMounted(mountpoint)
	if err != nil {
		return err
	}
	if !mounted {
		return nil
	}
	_, err = r.Run(ctx, execx.Cmd{Path: paths.Umount, Args: []string{mountpoint}})
	return err
}

// MountInfo is the path to the mount table; tests override it.
var MountInfo = "/proc/self/mountinfo"

// IsMounted reports whether path is a mount point.
func IsMounted(path string) (bool, error) {
	points, err := List()
	if err != nil {
		return false, err
	}
	for _, p := range points {
		if p == path {
			return true, nil
		}
	}
	return false, nil
}

// List returns all mount points.
func List() ([]string, error) {
	f, err := os.Open(MountInfo)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var points []string
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) > 4 {
			points = append(points, unescape(fields[4]))
		}
	}
	return points, s.Err()
}

// unescape decodes the octal escapes mountinfo uses for spaces and the like.
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			var v int
			if _, err := fmt.Sscanf(s[i+1:i+4], "%03o", &v); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
