package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"dioskuri/internal/api"
	"dioskuri/internal/history"
	"dioskuri/internal/mail"
	"dioskuri/internal/modules"
	"dioskuri/internal/report"
	"dioskuri/internal/restic"
	"dioskuri/internal/schedule"
)

// cleanupTimeout bounds module cleanup, which runs even after cancellation.
const cleanupTimeout = 30 * time.Minute

// StartRun starts a backup of the selected modules (all if empty) on the
// mounted disk.
func (a *Agent) StartRun(ctx context.Context, selected []string) (int64, error) {
	mods, err := a.buildModules(a.cfg, selected)
	if err != nil {
		return 0, &UserError{err.Error()}
	}
	if len(mods) == 0 {
		return 0, userErr("no modules configured")
	}
	host, err := a.snapshotHost()
	if err != nil {
		return 0, err
	}
	if err := a.prepareDirs(); err != nil {
		return 0, err
	}
	if err := a.transition(api.Mounted); err != nil {
		return 0, err
	}
	a.mu.Lock()
	disk := a.mounted.disk
	password := a.mounted.password
	a.mu.Unlock()

	names := make([]string, len(mods))
	for i, m := range mods {
		names[i] = m.Name()
	}
	started := a.now()
	id, err := a.store.CreateRun(ctx, disk.Name, names, started)
	if err != nil {
		a.setState(api.Mounted)
		return 0, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	a.hub.Reset()
	a.mu.Lock()
	steps := make([]api.Step, 0, len(names)+2)
	for _, n := range append(append([]string{}, names...), api.StepMaintenance, api.StepUnmount) {
		steps = append(steps, api.Step{Name: n, State: api.StepPending})
	}
	a.run = &activeRun{info: api.RunInfo{ID: id, Disk: disk.Name, StartedAt: started, Modules: names, Steps: steps}, cancel: cancel}
	a.done = make(chan struct{})
	done := a.done
	a.mu.Unlock()
	a.setState(api.Running)
	a.log.Info("backup run started", "run", id, "disk", disk.Name, "modules", strings.Join(names, ","), "host", host)

	go func() {
		defer close(done)
		defer cancel()
		a.execute(runCtx, history.Run{ID: id, Disk: disk.Name, StartedAt: started, Modules: names}, mods, a.repo(password, disk.Name, id), host)
	}()
	return id, nil
}

// setCurrent marks name as the running step.
func (a *Agent) setCurrent(name string) {
	a.mu.Lock()
	if a.run != nil {
		a.run.info.Current = name
	}
	a.mu.Unlock()
	a.setStep(name, api.StepRunning)
}

// setStep sets a timeline step's state and sends the timeline to the UI.
func (a *Agent) setStep(name, state string) {
	a.mu.Lock()
	if a.run == nil {
		a.mu.Unlock()
		return
	}
	for i := range a.run.info.Steps {
		if a.run.info.Steps[i].Name == name {
			a.run.info.Steps[i].State = state
		}
	}
	data, _ := json.Marshal(a.run.info.Steps)
	a.mu.Unlock()
	a.hub.Publish(Event{Kind: "steps", Data: string(data)})
}

// execute runs the modules and maintenance; host is the snapshot host for
// data from the server itself.
func (a *Agent) execute(ctx context.Context, run history.Run, mods []modules.Module, repo *restic.Repo, host string) {
	a.logf("run %d on disk %s: %d modules", run.ID, run.Disk, len(mods))
	var runErrs []string
	if err := repo.Unlock(ctx); err != nil {
		a.logf("restic unlock failed: %v", err)
	}

	anyFailed, anyWarning := false, false
	for _, m := range mods {
		if ctx.Err() != nil {
			break
		}
		a.setCurrent(m.Name())
		res := a.runModule(ctx, run.ID, m, repo, host)
		a.setStep(m.Name(), string(res.Status))
		run.BytesAdded += res.BytesAdded
		anyFailed = anyFailed || res.Status == history.Failed || res.Status == history.Cancelled
		anyWarning = anyWarning || res.Status == history.Warning
		if err := a.store.AddModuleResult(context.WithoutCancel(ctx), run.ID, res); err != nil {
			a.log.Error("storing module result failed", "err", err)
		}
	}

	a.setCurrent(api.StepMaintenance)
	// Storage before and after forget --prune gives what the prune freed.
	var before restic.Stats
	var haveBefore bool
	if ctx.Err() == nil {
		if s, _, err := repo.Stats(ctx); err == nil {
			before, haveBefore = s, true
		}
	}
	if ctx.Err() == nil {
		a.logf("removing old snapshots (keep %d monthly, %d yearly)", a.cfg.Retention.KeepMonthly, a.cfg.Retention.KeepYearly)
		if err := repo.Forget(ctx, restic.Policy{KeepMonthly: a.cfg.Retention.KeepMonthly, KeepYearly: a.cfg.Retention.KeepYearly}); err != nil {
			a.logf("forget failed: %v", err)
			runErrs = append(runErrs, "forget: "+err.Error())
		}
	}
	if ctx.Err() == nil {
		a.logf("checking repository, reading %s of the data", a.cfg.Check.ReadDataSubset)
		out, err := repo.Check(ctx, a.cfg.Check.ReadDataSubset)
		run.CheckOutput = out
		if err != nil {
			run.CheckStatus = history.Failed
			run.CheckOutput = strings.TrimSpace(out + "\n" + err.Error())
			a.logf("repository check FAILED: %v", err)
		} else {
			run.CheckStatus = history.OK
			a.logf("repository check passed")
		}
	}
	if ctx.Err() == nil {
		if after, ok := a.refreshState(ctx, repo, run.Disk, run.ID); ok {
			run.RepoSize, run.RepoUncompressed = after.TotalSize, after.TotalUncompressedSize
			if haveBefore && before.TotalSize > after.TotalSize {
				run.PruneFreed = before.TotalSize - after.TotalSize
			}
			a.logf("repository: %s stored, %d snapshots, prune freed %s", report.Bytes(after.TotalSize), after.SnapshotsCount, report.Bytes(run.PruneFreed))
		}
	}

	maintenance := history.OK
	switch {
	case ctx.Err() != nil:
		maintenance = history.Cancelled
	case len(runErrs) > 0 || run.CheckStatus == history.Failed:
		maintenance = history.Failed
	}
	a.setStep(api.StepMaintenance, string(maintenance))

	switch {
	case ctx.Err() != nil:
		run.Status = history.Cancelled
	case anyFailed || len(runErrs) > 0 || run.CheckStatus == history.Failed:
		run.Status = history.Failed
	case anyWarning:
		run.Status = history.Warning
	default:
		run.Status = history.OK
	}
	run.Error = strings.Join(runErrs, "; ")
	a.finish(run, repo, host)
}

// finish records the run, stores the report in the repository, unmounts the
// disk, and mails the report. It uses a fresh context so it also runs after
// cancellation.
func (a *Agent) finish(run history.Run, repo *restic.Repo, host string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	run.FinishedAt = a.now()
	if err := a.store.FinishRun(ctx, run); err != nil {
		a.log.Error("storing run failed", "run", run.ID, "err", err)
	}
	full, err := a.store.Run(ctx, run.ID)
	if err != nil {
		a.log.Error("loading run failed", "run", run.ID, "err", err)
		full = run
	}
	space := a.updateSpace(ctx, run.Disk)
	due := a.nextDue(ctx)
	text := report.Run(full, space, due, a.cfg.Web.BaseURL)
	text += "\nLog:\n" + strings.Join(a.hub.Lines(), "\n") + "\n"
	if err := a.storeRunRecord(ctx, repo, text, host); err != nil {
		a.logf("storing report and history in repository failed: %v", err)
	}

	a.setCurrent(api.StepUnmount)
	unmountErr := a.unmountDisk(ctx)
	if unmountErr != nil {
		a.setStep(api.StepUnmount, string(history.Failed))
	} else {
		a.setStep(api.StepUnmount, string(history.OK))
	}
	if unmountErr != nil {
		text += "\nWARNING: unmounting the backup disk failed: " + unmountErr.Error() + "\nDo not unplug it before it is ejected.\n"
	} else {
		text += "\nThe backup disk is unmounted and safe to unplug.\n"
	}
	msg := mail.Message{From: a.cfg.Mail.From, To: a.cfg.Mail.To, Subject: report.RunSubject(full), Body: text}
	if err := mail.Send(ctx, a.runner, msg); err != nil {
		a.log.Error("sending report failed", "run", run.ID, "err", err)
	}
	a.log.Info("backup run finished", "run", run.ID, "status", run.Status, "added", run.BytesAdded)
	a.logf("run %d finished: %s", run.ID, run.Status)

	a.mu.Lock()
	a.run = nil
	a.mu.Unlock()
	if unmountErr != nil {
		a.setState(api.Mounted)
	} else {
		a.setState(api.Idle)
	}
}

// Run record files in the dioskuri snapshot.
const (
	reportFile  = "dioskuri-report.txt"
	historyFile = "dioskuri-history.db"
)

// storeRunRecord stores this run's report and a consistent copy of the
// history database, including this run, as one snapshot, so the rotation
// history survives losing the server.
func (a *Agent) storeRunRecord(ctx context.Context, repo *restic.Repo, reportText, host string) error {
	dir := filepath.Join(a.dirs.StageDir, "dioskuri")
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, reportFile), []byte(reportText), 0o600); err != nil {
		return err
	}
	if err := a.store.Snapshot(ctx, filepath.Join(dir, historyFile)); err != nil {
		return err
	}
	_, err := repo.Backup(ctx, restic.BackupOptions{
		Host:  host,
		Tags:  []string{"module=dioskuri", "name=dioskuri"},
		Paths: []string{dir},
	}, nil)
	return err
}

func (a *Agent) nextDue(ctx context.Context) schedule.Due {
	enrolled, err := a.store.Disks(ctx)
	if err != nil {
		return schedule.Due{}
	}
	last, err := a.store.LastSuccess(ctx)
	if err != nil {
		return schedule.Due{}
	}
	return schedule.Next(enrolled, last, a.cfg.Schedule.DueDay)
}

func (a *Agent) runModule(ctx context.Context, runID int64, m modules.Module, repo *restic.Repo, host string) history.ModuleResult {
	res := history.ModuleResult{Module: m.Name(), Type: m.Type(), StartedAt: a.now()}
	a.logf("%s: starting (%s)", m.Name(), m.Type())
	env := &modules.Env{
		Runner:    a.runner,
		Log:       a.log.With("module", m.Name()),
		RunID:     runID,
		LocalHost: host,
		Identity:  a.identity(),
		SourceDir: a.dirs.SourceDir,
		StageDir:  a.dirs.StageDir,
		Logf:      a.logf,
		Warn: func(msg string) {
			res.Warnings = append(res.Warnings, msg)
			a.logf("%s: warning: %s", m.Name(), msg)
		},
	}

	var errs []error
	complete := true
	sources, err := m.Prepare(ctx, env)
	if err != nil {
		errs = append(errs, fmt.Errorf("prepare: %w", err))
	} else {
		for _, src := range sources {
			incomplete, err := a.backupSource(ctx, m.Name(), src, repo, &res)
			if err != nil {
				errs = append(errs, err)
				break
			}
			complete = complete && !incomplete
		}
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	backedUp := len(errs) == 0 && complete && ctx.Err() == nil
	if err := m.Cleanup(cctx, env, backedUp); err != nil {
		errs = append(errs, fmt.Errorf("cleanup: %w", err))
	}

	res.FinishedAt = a.now()
	switch {
	case ctx.Err() != nil:
		res.Status = history.Cancelled
	case len(errs) > 0:
		res.Status = history.Failed
	case len(res.Warnings) > 0:
		res.Status = history.Warning
	default:
		res.Status = history.OK
	}
	if err := errors.Join(errs...); err != nil {
		res.Error = err.Error()
		a.logf("%s: FAILED: %v", m.Name(), err)
		a.log.Error("module failed", "module", m.Name(), "err", err)
	}
	a.logf("%s: %s in %s, %s added", m.Name(), res.Status, report.Duration(res.FinishedAt.Sub(res.StartedAt)), report.Bytes(res.BytesAdded))
	return res
}

// backupSource stores one source and reports whether its snapshot is
// incomplete because restic could not read some items.
func (a *Agent) backupSource(ctx context.Context, module string, src modules.Source, repo *restic.Repo, res *history.ModuleResult) (bool, error) {
	what := strings.Join(src.Paths, ", ")
	if len(src.StdinCommand) > 0 {
		what = src.StdinFilename + " (streamed)"
	}
	a.logf("%s: backing up %s", module, what)
	var lastProgress time.Time
	var meter rateMeter
	onStatus := func(s restic.Status) {
		now := time.Now()
		meter.add(now, s.BytesDone)
		if now.Sub(lastProgress) < 2*time.Second {
			return
		}
		lastProgress = now
		a.hub.Publish(Event{Kind: "progress", Data: formatProgress(module, s, meter.rate())})
	}
	sum, err := repo.Backup(ctx, restic.BackupOptions{
		Host: src.Host, Tags: src.Tags, Dir: src.Dir, Paths: src.Paths,
		Excludes: src.Excludes, IgnoreInode: src.IgnoreInode,
		StdinCommand: src.StdinCommand, StdinFilename: src.StdinFilename,
	}, onStatus)
	if err != nil {
		return false, fmt.Errorf("restic backup: %w", err)
	}
	res.SnapshotHost = src.Host
	res.BytesProcessed += sum.TotalBytesProcessed
	res.BackupSeconds += sum.TotalDuration
	res.FilesNew += sum.FilesNew
	res.FilesChanged += sum.FilesChanged
	added := sum.DataAddedPacked
	if added == 0 {
		added = sum.DataAdded
	}
	res.BytesAdded += added
	if sum.SnapshotID != "" {
		res.Snapshots = append(res.Snapshots, sum.SnapshotID)
	}
	for i, w := range sum.Warnings {
		res.Warnings = append(res.Warnings, w)
		if i < 100 {
			a.log.Warn("unreadable item", "module", module, "item", w)
		}
	}
	if sum.Incomplete {
		msg := fmt.Sprintf("snapshot %s is incomplete: %d items could not be read", sum.SnapshotID, len(sum.Warnings))
		if len(sum.Warnings) == 0 {
			msg = fmt.Sprintf("snapshot %s is incomplete: restic reported unreadable items without details", sum.SnapshotID)
		}
		res.Warnings = append(res.Warnings, msg)
		a.logf("%s: warning: %s", module, msg)
	}
	return sum.Incomplete, nil
}

// rateMeter measures the current read speed over the last rateWindow.
type rateMeter struct {
	samples []rateSample
}

type rateSample struct {
	at    time.Time
	bytes int64
}

const rateWindow = 10 * time.Second

func (m *rateMeter) add(at time.Time, bytes int64) {
	m.samples = append(m.samples, rateSample{at, bytes})
	// Keep one sample older than the window as the reference point.
	for len(m.samples) > 2 && at.Sub(m.samples[1].at) > rateWindow {
		m.samples = m.samples[1:]
	}
}

// rate is bytes per second, or 0 without enough data.
func (m *rateMeter) rate() float64 {
	if len(m.samples) < 2 {
		return 0
	}
	first, last := m.samples[0], m.samples[len(m.samples)-1]
	dt := last.at.Sub(first.at).Seconds()
	if dt < 1 {
		return 0
	}
	return float64(last.bytes-first.bytes) / dt
}

func formatProgress(module string, s restic.Status, current float64) string {
	msg := fmt.Sprintf("%s: %.1f%%, %s of %s, %d of %d files", module, s.PercentDone*100,
		report.Bytes(s.BytesDone), report.Bytes(s.TotalBytes), s.FilesDone, s.TotalFiles)
	if current > 0 {
		msg += ", " + report.Bytes(int64(current)) + "/s"
	}
	if s.SecondsSpent > 0 {
		msg += " (avg " + report.Speed(s.BytesDone, float64(s.SecondsSpent)) + ")"
	}
	if s.SecondsLeft > 0 {
		msg += ", " + report.Duration(time.Duration(s.SecondsLeft)*time.Second) + " left"
	}
	if s.ErrorCount > 0 {
		msg += fmt.Sprintf(", %d errors", s.ErrorCount)
	}
	return msg
}

// Shutdown cancels a running backup and waits until its cleanup finished, so
// stopping the service never leaves VM snapshots or mounts behind.
func (a *Agent) Shutdown(ctx context.Context) {
	a.mu.Lock()
	run, done := a.run, a.done
	a.mu.Unlock()
	if run == nil {
		return
	}
	a.log.Warn("stopping: cancelling the running backup", "run", run.info.ID)
	run.cancel()
	select {
	case <-done:
	case <-ctx.Done():
		a.log.Error("stopping: run cleanup did not finish in time", "run", run.info.ID)
	}
}
