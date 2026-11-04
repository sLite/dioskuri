// Package rclone lists, mounts, and deletes files on a configured rclone
// remote. OAuth tokens live in the rclone config file, which rclone updates
// when it refreshes them.
package rclone

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"time"

	"dioskuri/internal/execx"
	"dioskuri/internal/paths"
)

// Remote is a folder on an rclone remote.
type Remote struct {
	// Config is the rclone config file holding the remote and its token.
	Config string
	// Name is the remote's name in Config.
	Name string
	// Folder is the path below the remote's root; empty is the root.
	Folder string
}

// Spec is the remote path in rclone syntax, "name:folder".
func (r Remote) Spec() string { return r.Name + ":" + r.Folder }

// FileSpec is a file below the folder in rclone syntax.
func (r Remote) FileSpec(rel string) string { return r.Name + ":" + path.Join(r.Folder, rel) }

// Entry is one file from List.
type Entry struct {
	// Path is relative to the remote folder.
	Path     string    `json:"Path"`
	Size     int64     `json:"Size"`
	ModTime  time.Time `json:"ModTime"`
	MimeType string    `json:"MimeType"`
	ID       string    `json:"ID"`
}

// Same reports whether e and o describe the same unchanged file.
func (e Entry) Same(o Entry) bool {
	return e.Path == o.Path && e.ID == o.ID && e.Size == o.Size && e.ModTime.Equal(o.ModTime)
}

func (r Remote) cmd(args ...string) execx.Cmd {
	return execx.Cmd{Path: paths.Rclone, Args: append([]string{"--config", r.Config}, args...)}
}

// List returns all files below the folder, recursively.
func List(ctx context.Context, run execx.Runner, r Remote) ([]Entry, error) {
	res, err := run.Run(ctx, r.cmd("lsjson", "--recursive", "--files-only", "--", r.Spec()))
	if err != nil {
		return nil, err
	}
	var entries []Entry
	if err := json.Unmarshal(res.Stdout, &entries); err != nil {
		return nil, fmt.Errorf("rclone lsjson: %w", err)
	}
	return entries, nil
}

// Mount mounts the folder read-only at mountpoint and returns once the mount
// is ready. Reads are streamed without a local cache, so they need no disk
// space; rclone mounts without a cache can seek when reading.
func Mount(ctx context.Context, run execx.Runner, r Remote, mountpoint string) error {
	if err := os.MkdirAll(mountpoint, 0o700); err != nil {
		return err
	}
	_, err := run.Run(ctx, r.cmd("mount", "--read-only", "--vfs-cache-mode", "off",
		"--daemon", "--daemon-wait", "1m", "--", r.Spec(), mountpoint))
	return err
}

// Delete removes one file permanently, bypassing the Drive trash.
func Delete(ctx context.Context, run execx.Runner, r Remote, rel string) error {
	_, err := run.Run(ctx, r.cmd("deletefile", "--drive-use-trash=false", "--", r.FileSpec(rel)))
	return err
}
