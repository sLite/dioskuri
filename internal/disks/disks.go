// Package disks finds block devices and prepares new backup disks.
package disks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"syscall"

	"dioskuri/internal/execx"
	"dioskuri/internal/paths"
)

// Device is one lsblk entry.
type Device struct {
	Name        string   `json:"name"`
	Path        string   `json:"path"`
	Type        string   `json:"type"`
	FSType      string   `json:"fstype"`
	Label       string   `json:"label"`
	UUID        string   `json:"uuid"`
	Size        int64    `json:"size"`
	Model       string   `json:"model"`
	Serial      string   `json:"serial"`
	Tran        string   `json:"tran"`
	Mountpoints []string `json:"mountpoints"`
	Children    []Device `json:"children"`
}

// Mounted reports whether the device or any descendant is mounted.
func (d Device) Mounted() bool {
	for _, m := range d.Mountpoints {
		if m != "" {
			return true
		}
	}
	for _, c := range d.Children {
		if c.Mounted() {
			return true
		}
	}
	return false
}

// Flatten returns the device and all descendants.
func (d Device) Flatten() []Device {
	out := []Device{d}
	for _, c := range d.Children {
		out = append(out, c.Flatten()...)
	}
	return out
}

// List returns all block devices as a tree.
func List(ctx context.Context, r execx.Runner, device ...string) ([]Device, error) {
	args := []string{"--json", "--bytes", "--output", "NAME,PATH,TYPE,FSTYPE,LABEL,UUID,SIZE,MODEL,SERIAL,TRAN,MOUNTPOINTS"}
	args = append(args, device...)
	res, err := r.Run(ctx, execx.Cmd{Path: paths.Lsblk, Args: args})
	if err != nil {
		return nil, err
	}
	return parse(res.Stdout)
}

func parse(b []byte) ([]Device, error) {
	var out struct {
		BlockDevices []Device `json:"blockdevices"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("lsblk: %w", err)
	}
	return out.BlockDevices, nil
}

// ByUUID finds the filesystem with the given UUID and the disk holding it.
func ByUUID(devices []Device, uuid string) (fs Device, disk Device, ok bool) {
	for _, top := range devices {
		for _, d := range top.Flatten() {
			if d.UUID != "" && strings.EqualFold(d.UUID, uuid) {
				return d, top, true
			}
		}
	}
	return Device{}, Device{}, false
}

// Space returns total and free bytes of the filesystem at path.
func Space(path string) (size, free int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Blocks) * st.Bsize, int64(st.Bavail) * st.Bsize, nil
}

// ErrNotEligible is returned when a device must not be enrolled.
var ErrNotEligible = errors.New("device not eligible")

// CheckEligible refuses devices that are in use or are not whole disks.
func CheckEligible(d Device, allowNonUSB bool) error {
	if d.Type != "disk" {
		return fmt.Errorf("%w: %s is a %s, not a whole disk", ErrNotEligible, d.Path, d.Type)
	}
	if d.Mounted() {
		return fmt.Errorf("%w: %s or one of its partitions is mounted", ErrNotEligible, d.Path)
	}
	for _, c := range d.Children {
		if len(c.Children) > 0 {
			return fmt.Errorf("%w: %s has an open device on top of %s (for example an unlocked LUKS volume)", ErrNotEligible, d.Path, c.Path)
		}
	}
	if d.Tran != "usb" && !allowNonUSB {
		return fmt.Errorf("%w: %s is not a USB disk (transport %q)", ErrNotEligible, d.Path, d.Tran)
	}
	return nil
}

// Format wipes the disk and creates one GPT partition with ext4 labeled label.
// It returns the partition device.
func Format(ctx context.Context, r execx.Runner, d Device, label string) (Device, error) {
	for _, c := range d.Children {
		if _, err := r.Run(ctx, execx.Cmd{Path: paths.Wipefs, Args: []string{"--all", c.Path}}); err != nil {
			return Device{}, err
		}
	}
	steps := []execx.Cmd{
		{Path: paths.Wipefs, Args: []string{"--all", d.Path}},
		{Path: paths.Sfdisk, Args: []string{"--wipe", "always", d.Path}, Stdin: strings.NewReader("label: gpt\n,,L\n")},
		{Path: paths.Udevadm, Args: []string{"settle"}},
	}
	for _, c := range steps {
		if _, err := r.Run(ctx, c); err != nil {
			return Device{}, err
		}
	}
	devs, err := List(ctx, r, d.Path)
	if err != nil {
		return Device{}, err
	}
	if len(devs) != 1 || len(devs[0].Children) != 1 {
		return Device{}, fmt.Errorf("%s: expected exactly one partition after partitioning", d.Path)
	}
	part := devs[0].Children[0]
	if _, err := r.Run(ctx, execx.Cmd{Path: paths.MkfsExt4, Args: []string{"-F", "-L", label, "-m", "0", "-T", "largefile", part.Path}}); err != nil {
		return Device{}, err
	}
	if _, err := r.Run(ctx, execx.Cmd{Path: paths.Udevadm, Args: []string{"settle"}}); err != nil {
		return Device{}, err
	}
	devs, err = List(ctx, r, part.Path)
	if err != nil {
		return Device{}, err
	}
	if len(devs) != 1 || devs[0].UUID == "" {
		return Device{}, fmt.Errorf("%s: no filesystem UUID after mkfs", part.Path)
	}
	return devs[0], nil
}
