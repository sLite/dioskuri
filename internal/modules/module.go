// Package modules implements the backup targets. Each configured target is a
// Module instance created fresh for every run.
package modules

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"dioskuri/internal/config"
	"dioskuri/internal/execx"
	"dioskuri/internal/hosts"
	"dioskuri/internal/paths"
)

// Source is one restic backup call produced by a module. Host is the machine
// the data comes from; Tags identify the module (see Tags). Together they form
// the snapshot series used for the parent snapshot and retention.
type Source struct {
	Host string
	Tags []string
	// Dir is the working directory; Paths are relative to it when set.
	Dir         string
	Paths       []string
	Excludes    []string
	IgnoreInode bool
	// StdinCommand streams one file into restic as StdinFilename.
	StdinCommand  []string
	StdinFilename string
}

// Env carries what modules need from the run.
type Env struct {
	Runner execx.Runner
	Log    *slog.Logger
	RunID  int64
	// LocalHost is the snapshot host for data from the server itself.
	LocalHost string
	// Identity is the SSH identity for remote hosts.
	Identity hosts.Identity
	// SourceDir holds temporary mounts; StageDir holds files a module writes.
	SourceDir string
	StageDir  string
	// Logf reports progress to the run log shown in the UI.
	Logf func(format string, args ...any)
	// Warn records a warning for the module result.
	Warn func(msg string)
}

// Module is one backup target.
type Module interface {
	Name() string
	Type() string
	// Prepare makes the sources consistent and reachable.
	Prepare(ctx context.Context, env *Env) ([]Source, error)
	// Cleanup undoes Prepare. It runs even if Prepare or the backup failed, so
	// it must only undo steps that happened. backedUp is true only if every
	// source was stored in the repository and no snapshot is incomplete.
	Cleanup(ctx context.Context, env *Env, backedUp bool) error
}

// Build creates module instances for the selected names, in config order.
// An empty selection means all modules.
func Build(cfg *config.Config, selected []string) ([]Module, error) {
	want := map[string]bool{}
	for _, n := range selected {
		want[n] = true
	}
	// Matched names are deleted from want to find unknown ones, so "all" must
	// be decided up front rather than from an emptied want.
	all := len(selected) == 0
	pick := func(name string) bool {
		if all || want[name] {
			delete(want, name)
			return true
		}
		return false
	}
	// Validation guarantees that referenced hosts exist.
	lookup := func(name string) *config.Host {
		if name == "" {
			return nil
		}
		h, _ := cfg.HostByName(name)
		return &h
	}
	var mods []Module
	for _, f := range cfg.Files {
		if pick(f.Name) {
			mods = append(mods, &Files{cfg: f, remote: lookup(f.Host)})
		}
	}
	for _, v := range cfg.LibvirtVMs {
		if pick(v.Name) {
			mods = append(mods, &LibvirtVM{cfg: v, remote: lookup(v.Host)})
		}
	}
	for _, h := range cfg.HomeAssistant {
		if pick(h.Name) {
			mods = append(mods, &HomeAssistant{cfg: h, remote: *lookup(h.Host)})
		}
	}
	for _, u := range cfg.UniFi {
		if pick(u.Name) {
			mods = append(mods, &UniFi{cfg: u})
		}
	}
	for _, g := range cfg.GDrives {
		if pick(g.Name) {
			mods = append(mods, &GDrive{cfg: g, rcloneConfig: paths.RcloneConfig})
		}
	}
	if len(want) > 0 {
		var unknown []string
		for n := range want {
			unknown = append(unknown, n)
		}
		return nil, fmt.Errorf("unknown modules: %s", strings.Join(unknown, ", "))
	}
	return mods, nil
}

// Tags are the stable snapshot tags of a module: its type and its name.
// They must not change between runs, or the series breaks.
func Tags(m Module) []string {
	return []string{"module=" + m.Type(), "name=" + m.Name()}
}

// snapshotHost is the snapshot host of a module: its remote host's name, or
// the server for local modules.
func snapshotHost(remote *config.Host, env *Env) string {
	if remote != nil {
		return remote.Name
	}
	return env.LocalHost
}

// sshHost is the SSH connection to a configured host.
func sshHost(h config.Host, id hosts.Identity) hosts.SSH {
	if h.SSHKey != "" {
		id.Key = h.SSHKey
	}
	return hosts.SSH{Dest: h.SSH, Port: h.SSHPort, Identity: id}
}

// relative turns absolute remote paths into paths relative to a mount of "/".
func relative(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		rel := strings.TrimPrefix(filepath.Clean("/"+p), "/")
		if rel == "" {
			rel = "."
		}
		out[i] = rel
	}
	return out
}

// anchorExcludes prefixes anchored exclude patterns with the mount point, since
// restic matches them against local absolute paths.
func anchorExcludes(mountpoint string, excludes []string) []string {
	out := make([]string, len(excludes))
	for i, e := range excludes {
		if strings.HasPrefix(e, "/") {
			out[i] = filepath.Join(mountpoint, e)
		} else {
			out[i] = e
		}
	}
	return out
}
