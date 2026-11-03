// Package agent is the root service: it mounts backup disks, runs modules and
// restic, records history, and sends mail. The web UI talks to it over a Unix
// socket.
package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"dioskuri/internal/api"
	"dioskuri/internal/config"
	"dioskuri/internal/disks"
	"dioskuri/internal/execx"
	"dioskuri/internal/history"
	"dioskuri/internal/hosts"
	"dioskuri/internal/mail"
	"dioskuri/internal/modules"
	"dioskuri/internal/mounts"
	"dioskuri/internal/paths"
	"dioskuri/internal/report"
	"dioskuri/internal/restic"
	"dioskuri/internal/schedule"
)

// Dirs are the filesystem locations the agent uses; tests replace them.
type Dirs struct {
	DiskMount string
	SourceDir string
	StageDir  string
	CacheDir  string
}

// DefaultDirs are the production locations.
var DefaultDirs = Dirs{
	DiskMount: paths.DiskMount,
	SourceDir: paths.SourceDir,
	StageDir:  paths.StageDir,
	CacheDir:  paths.CacheDir,
}

// Agent holds the backup state machine.
type Agent struct {
	cfg    *config.Config
	store  *history.Store
	runner execx.Runner
	log    *slog.Logger
	hub    *Hub
	dirs   Dirs

	now         func() time.Time
	listDevices func(ctx context.Context) ([]disks.Device, error)
	space       func(path string) (size, free int64, err error)
	// buildModules is replaceable in tests.
	buildModules func(cfg *config.Config, selected []string) ([]modules.Module, error)

	// localHost is the snapshot host for data from the server itself.
	localHost string

	mu      sync.Mutex
	state   api.State
	mounted *mountedDisk
	run     *activeRun
	// done is closed when the current run goroutine exits; used in tests.
	done chan struct{}
}

type mountedDisk struct {
	disk     history.Disk
	password []byte
}

type activeRun struct {
	info   api.RunInfo
	cancel context.CancelFunc
}

// New creates an agent.
func New(cfg *config.Config, store *history.Store, runner execx.Runner, log *slog.Logger, dirs Dirs) *Agent {
	a := &Agent{
		cfg: cfg, store: store, runner: runner, log: log, hub: NewHub(), dirs: dirs,
		now:          time.Now,
		space:        disks.Space,
		buildModules: modules.Build,
		state:        api.Idle,
		localHost:    shortHostname(),
	}
	a.listDevices = func(ctx context.Context) ([]disks.Device, error) { return disks.List(ctx, runner) }
	return a
}

// shortHostname is the server's host name without domain.
func shortHostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "server"
	}
	return strings.SplitN(h, ".", 2)[0]
}

// Hub returns the event hub for streaming.
func (a *Agent) Hub() *Hub { return a.hub }

// Recover cleans up after an agent that stopped unexpectedly: it marks
// interrupted runs failed and unmounts leftover sources and the backup disk.
func (a *Agent) Recover(ctx context.Context) error {
	n, err := a.store.FailInterrupted(ctx, a.now())
	if err != nil {
		return err
	}
	if n > 0 {
		a.log.Warn("marked interrupted runs as failed", "count", n)
	}
	points, err := mounts.List()
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range points {
		if strings.HasPrefix(p, a.dirs.SourceDir+"/") || p == a.dirs.DiskMount {
			a.log.Warn("unmounting leftover mount", "path", p)
			if err := mounts.Unmount(ctx, a.runner, p); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// repo opens the mounted disk's repository. Every restic call is recorded in
// the history under the disk and, if runID is not 0, the run.
func (a *Agent) repo(password []byte, disk string, runID int64) *restic.Repo {
	return &restic.Repo{
		Runner:   a.runner,
		Path:     filepath.Join(a.dirs.DiskMount, paths.RepoSubdir),
		CacheDir: a.dirs.CacheDir,
		Password: password,
		Record:   a.recorder(disk, runID),
	}
}

func (a *Agent) recorder(disk string, runID int64) func(restic.Call) {
	return func(c restic.Call) {
		step := ""
		a.mu.Lock()
		if a.run != nil && runID != 0 {
			step = a.run.info.Current
		}
		a.mu.Unlock()
		err := a.store.AddResticCall(context.Background(), history.ResticCall{
			RunID: runID, Disk: disk, Module: step, StartedAt: c.Start, Duration: c.Duration,
			ExitCode: c.ExitCode, Command: "restic " + strings.Join(c.Args, " "),
			Summary: c.Summary, Stdout: c.Stdout, Stderr: c.Stderr,
		})
		if err != nil {
			a.log.Error("storing restic call failed", "err", err)
		}
	}
}

// refreshState records the repository's snapshots and storage use. Failures
// are logged; the state is informational.
func (a *Agent) refreshState(ctx context.Context, repo *restic.Repo, disk string, runID int64) (restic.Stats, bool) {
	snaps, err := repo.Snapshots(ctx)
	if err != nil {
		a.log.Warn("listing snapshots failed", "disk", disk, "err", err)
		return restic.Stats{}, false
	}
	stats, raw, err := repo.Stats(ctx)
	if err != nil {
		a.log.Warn("repository stats failed", "disk", disk, "err", err)
		return restic.Stats{}, false
	}
	if err := a.store.AddRepoState(ctx, history.RepoState{Disk: disk, RunID: runID, TakenAt: a.now(), Snapshots: string(snaps), Stats: string(raw)}); err != nil {
		a.log.Error("storing repository state failed", "disk", disk, "err", err)
		return stats, false
	}
	a.log.Info("repository state recorded", "disk", disk, "snapshots", stats.SnapshotsCount, "size", stats.TotalSize)
	return stats, true
}

// Status reports the agent state, disks, and the next due backup.
func (a *Agent) Status(ctx context.Context) (api.Status, error) {
	a.mu.Lock()
	st := api.Status{State: a.state}
	if a.mounted != nil {
		st.MountedDisk = a.mounted.disk.Name
	}
	if a.run != nil {
		info := a.run.info
		st.Run = &info
	}
	a.mu.Unlock()

	enrolled, err := a.store.Disks(ctx)
	if err != nil {
		return st, err
	}
	last, err := a.store.LastSuccess(ctx)
	if err != nil {
		return st, err
	}
	devices, err := a.listDevices(ctx)
	if err != nil {
		a.log.Warn("listing block devices failed", "err", err)
	}
	for _, d := range enrolled {
		ds := api.DiskStatus{Name: d.Name, SizeBytes: d.SizeBytes, FreeBytes: d.FreeBytes, LastSeenAt: d.LastSeenAt, LastSuccessAt: last[d.Name]}
		if fs, disk, ok := disks.ByUUID(devices, d.FSUUID); ok {
			ds.Present, ds.Device, ds.Model = true, fs.Path, strings.TrimSpace(disk.Model)
		}
		st.Disks = append(st.Disks, ds)
	}
	due := schedule.Next(enrolled, last, a.interval())
	st.Due = api.Due{Disk: due.Disk, LastSuccess: due.LastSuccess, At: due.At, Overdue: due.Overdue(a.now())}
	st.Modules = describeModules(a.cfg)
	return st, nil
}

func (a *Agent) interval() time.Duration {
	return time.Duration(a.cfg.Schedule.IntervalDays) * 24 * time.Hour
}

func describeModules(cfg *config.Config) []api.Module {
	var out []api.Module
	host := func(name string) string {
		if name == "" {
			return "server"
		}
		h, _ := cfg.HostByName(name)
		return "host " + name + " (" + h.SSH + ")"
	}
	for _, f := range cfg.Files {
		where := host(f.Host)
		if f.Transport() == config.OverSMB {
			where = "smb " + f.SMB
		}
		out = append(out, api.Module{Name: f.Name, Type: "files", Summary: where + ": " + strings.Join(f.Paths, ", ")})
	}
	for _, v := range cfg.LibvirtVMs {
		out = append(out, api.Module{Name: v.Name, Type: "libvirt_vm", Summary: "VM " + v.Domain + " on " + host(v.Host)})
	}
	for _, h := range cfg.HomeAssistant {
		out = append(out, api.Module{Name: h.Name, Type: "homeassistant", Summary: "full backup from " + host(h.Host)})
	}
	for _, u := range cfg.UniFi {
		out = append(out, api.Module{Name: u.Name, Type: "unifi", Summary: "Network app backup from " + u.URL})
	}
	return out
}

// UserError is an error whose message is safe and useful to show in the UI.
type UserError struct{ Msg string }

func (e *UserError) Error() string { return e.Msg }

func userErr(format string, args ...any) error { return &UserError{fmt.Sprintf(format, args...)} }

// transition moves from one of the allowed states to Busy.
func (a *Agent) transition(allowed ...api.State) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range allowed {
		if a.state == s {
			a.state = api.Busy
			return nil
		}
	}
	return userErr("not possible while %s", a.state)
}

func (a *Agent) setState(s api.State) {
	a.mu.Lock()
	a.state = s
	a.mu.Unlock()
	a.hub.Publish(Event{Kind: "state", Data: string(s)})
}

// Mount mounts an enrolled disk and verifies the repository password.
func (a *Agent) Mount(ctx context.Context, name string, password []byte) (err error) {
	if len(password) == 0 {
		return userErr("password is empty")
	}
	if err := a.transition(api.Idle); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			a.setState(api.Idle)
		}
	}()
	disk, err := a.store.Disk(ctx, name)
	if errors.Is(err, history.ErrNotFound) {
		return userErr("disk %s is not enrolled", name)
	}
	if err != nil {
		return err
	}
	devices, err := a.listDevices(ctx)
	if err != nil {
		return err
	}
	if _, _, ok := disks.ByUUID(devices, disk.FSUUID); !ok {
		return userErr("disk %s is not connected", name)
	}
	a.log.Info("mounting backup disk", "disk", name)
	if err := mounts.Disk(ctx, a.runner, disk.FSUUID, a.dirs.DiskMount); err != nil {
		return err
	}
	unmount := func() {
		if uerr := mounts.Unmount(context.WithoutCancel(ctx), a.runner, a.dirs.DiskMount); uerr != nil {
			a.log.Error("unmount after failed mount", "err", uerr)
		}
	}
	pw := append([]byte{}, password...)
	repo := a.repo(pw, name, 0)
	id, err := repo.ID(ctx)
	if errors.Is(err, restic.ErrWrongPassword) {
		unmount()
		a.log.Warn("wrong repository password", "disk", name)
		return userErr("wrong password for disk %s", name)
	}
	if err != nil {
		unmount()
		return err
	}
	if id != disk.RepoID {
		unmount()
		return userErr("disk %s holds repository %s, expected %s", name, id, disk.RepoID)
	}
	a.updateSpace(ctx, name)
	a.refreshState(ctx, repo, name, 0)
	a.mu.Lock()
	a.mounted = &mountedDisk{disk: disk, password: pw}
	a.mu.Unlock()
	a.setState(api.Mounted)
	a.log.Info("backup disk mounted", "disk", name)
	return nil
}

func (a *Agent) updateSpace(ctx context.Context, name string) report.DiskSpace {
	size, free, err := a.space(a.dirs.DiskMount)
	if err != nil {
		a.log.Warn("reading disk space failed", "err", err)
		return report.DiskSpace{}
	}
	if err := a.store.UpdateDiskSpace(ctx, name, size, free, a.now()); err != nil {
		a.log.Warn("storing disk space failed", "err", err)
	}
	return report.DiskSpace{Size: size, Free: free}
}

// Eject unmounts the disk and forgets the password.
func (a *Agent) Eject(ctx context.Context) error {
	if err := a.transition(api.Mounted); err != nil {
		return err
	}
	err := a.unmountDisk(ctx)
	if err != nil {
		a.setState(api.Mounted)
		return err
	}
	a.setState(api.Idle)
	return nil
}

func (a *Agent) unmountDisk(ctx context.Context) error {
	a.runner.Run(ctx, execx.Cmd{Path: paths.Sync})
	if err := mounts.Unmount(ctx, a.runner, a.dirs.DiskMount); err != nil {
		a.log.Error("unmounting backup disk failed", "err", err)
		return err
	}
	a.mu.Lock()
	if a.mounted != nil {
		clear(a.mounted.password)
		a.log.Info("backup disk unmounted", "disk", a.mounted.disk.Name)
	}
	a.mounted = nil
	a.mu.Unlock()
	return nil
}

// Cancel stops the current run.
func (a *Agent) Cancel() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.run == nil {
		return userErr("no backup is running")
	}
	a.log.Warn("run cancelled by user", "run", a.run.info.ID)
	a.run.cancel()
	return nil
}

// Remind mails a reminder if a backup is overdue.
func (a *Agent) Remind(ctx context.Context) (bool, error) {
	enrolled, err := a.store.Disks(ctx)
	if err != nil {
		return false, err
	}
	if len(enrolled) == 0 {
		a.log.Info("no disks enrolled; no reminder")
		return false, nil
	}
	last, err := a.store.LastSuccess(ctx)
	if err != nil {
		return false, err
	}
	due := schedule.Next(enrolled, last, a.interval())
	var lastReminder time.Time
	if v, err := a.store.Meta(ctx, "last_reminder"); err != nil {
		return false, err
	} else if v != "" {
		lastReminder, _ = time.Parse(time.RFC3339, v)
	}
	now := a.now()
	repeat := time.Duration(a.cfg.Schedule.RepeatDays) * 24 * time.Hour
	if !schedule.ShouldRemind(due, lastReminder, now, repeat) {
		a.log.Debug("no reminder needed", "due", due.At)
		return false, nil
	}
	subject, body := report.Reminder(due, now, a.cfg.Web.BaseURL)
	if err := mail.Send(ctx, a.runner, mail.Message{From: a.cfg.Mail.From, To: a.cfg.Mail.To, Subject: subject, Body: body}); err != nil {
		return false, err
	}
	a.log.Info("reminder sent", "disk", due.Disk, "to", a.cfg.Mail.To)
	return true, a.store.SetMeta(ctx, "last_reminder", now.Format(time.RFC3339))
}

// ResticCalls lists a run's restic calls without output bodies.
func (a *Agent) ResticCalls(ctx context.Context, runID int64) ([]history.ResticCall, error) {
	return a.store.ResticCalls(ctx, runID)
}

// ResticCall returns one restic call with its full output.
func (a *Agent) ResticCall(ctx context.Context, id int64) (history.ResticCall, error) {
	return a.store.ResticCall(ctx, id)
}

// DiskState returns the newest recorded repository state of a disk.
func (a *Agent) DiskState(ctx context.Context, disk string) (history.RepoState, error) {
	return a.store.LatestRepoState(ctx, disk)
}

// Runs returns recent runs.
func (a *Agent) Runs(ctx context.Context, limit int) ([]history.Run, error) {
	return a.store.Runs(ctx, limit)
}

// Run returns one run with module results.
func (a *Agent) Run(ctx context.Context, id int64) (history.Run, error) {
	return a.store.Run(ctx, id)
}

func (a *Agent) logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	a.log.Info(msg)
	a.hub.Publish(Event{Kind: "log", Data: a.now().Format(time.TimeOnly) + " " + msg})
}

// prepareDirs creates the agent's working directories.
func (a *Agent) prepareDirs() error {
	for _, d := range []string{a.dirs.SourceDir, a.dirs.StageDir, a.dirs.CacheDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) identity() hosts.Identity {
	return hosts.Identity{Key: a.cfg.SSH.Key, KnownHosts: a.cfg.SSH.KnownHosts}
}
