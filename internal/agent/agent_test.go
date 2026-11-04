package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dioskuri/internal/api"
	"dioskuri/internal/config"
	"dioskuri/internal/disks"
	"dioskuri/internal/execx"
	"dioskuri/internal/history"
	"dioskuri/internal/modules"
	"dioskuri/internal/mounts"
	"dioskuri/internal/restic"
)

// fakeModule records calls and fails on demand.
type fakeModule struct {
	name       string
	prepareErr error
	warn       string
	mu         sync.Mutex
	prepared   bool
	cleaned    bool
	backedUp   bool
	block      chan struct{}
}

func (m *fakeModule) Name() string { return m.name }
func (m *fakeModule) Type() string { return "fake" }

func (m *fakeModule) Prepare(ctx context.Context, env *modules.Env) ([]modules.Source, error) {
	m.mu.Lock()
	m.prepared = true
	m.mu.Unlock()
	if m.block != nil {
		close(m.block)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if m.warn != "" {
		env.Warn(m.warn)
	}
	if m.prepareErr != nil {
		return nil, m.prepareErr
	}
	return []modules.Source{{Host: m.name, Paths: []string{"/" + m.name}}}, nil
}

func (m *fakeModule) Cleanup(ctx context.Context, env *modules.Env, backedUp bool) error {
	m.mu.Lock()
	m.cleaned = true
	m.backedUp = backedUp
	m.mu.Unlock()
	return nil
}

type harness struct {
	agent  *Agent
	runner *execx.Fake
	store  *history.Store
	mods   []*fakeModule
	repoID string
	// writeMountInfo marks the fake disk mount as present or absent.
	writeMountInfo func(mounted bool)
	statsCalls     int
	// incompleteBackup makes restic backup exit 3: snapshot stored, items unreadable.
	incompleteBackup bool
}

const summary = `{"message_type":"summary","files_new":1,"files_changed":2,"data_added":100,"data_added_packed":50,"snapshot_id":"snap"}`

func newHarness(t *testing.T, mods ...*fakeModule) *harness {
	t.Helper()
	dir := t.TempDir()
	store, err := history.Open(filepath.Join(dir, "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	ctx := context.Background()
	store.AddDisk(ctx, history.Disk{Name: "castor", FSUUID: "uuid-c", RepoID: "repo-c", EnrolledAt: time.Unix(1, 0)})
	store.AddDisk(ctx, history.Disk{Name: "pollux", FSUUID: "uuid-p", RepoID: "repo-p", EnrolledAt: time.Unix(2, 0)})

	h := &harness{store: store, mods: mods, repoID: "repo-c"}
	dirs := Dirs{
		DiskMount: filepath.Join(dir, "disk"),
		SourceDir: filepath.Join(dir, "src"),
		StageDir:  filepath.Join(dir, "stage"),
		CacheDir:  filepath.Join(dir, "cache"),
	}
	h.runner = &execx.Fake{Handler: h.handle(dirs.DiskMount)}
	cfg, _ := config.Parse("")
	cfg.Web.BaseURL = "http://dioskuri"
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := New(cfg, store, h.runner, log, dirs)
	a.hostname = func() (string, error) { return "server.local.slite.org", nil }
	a.listDevices = func(context.Context) ([]disks.Device, error) {
		return []disks.Device{{Name: "sda", Path: "/dev/sda", Type: "disk", Model: "ST3000",
			Children: []disks.Device{{Name: "sda1", Path: "/dev/sda1", Type: "part", UUID: "uuid-c"}}}}, nil
	}
	a.space = func(string) (int64, int64, error) { return 3000, 1000, nil }
	a.buildModules = func(_ *config.Config, selected []string) ([]modules.Module, error) {
		var out []modules.Module
		for _, m := range mods {
			if len(selected) == 0 || slices.Contains(selected, m.name) {
				out = append(out, m)
			}
		}
		return out, nil
	}
	h.agent = a
	h.setMountInfo(t, dirs.DiskMount)
	return h
}

// setMountInfo points mounts at a file that tracks the fake disk mount.
func (h *harness) setMountInfo(t *testing.T, diskMount string) {
	f := filepath.Join(t.TempDir(), "mountinfo")
	os.WriteFile(f, nil, 0o600)
	old := mounts.MountInfo
	mounts.MountInfo = f
	t.Cleanup(func() { mounts.MountInfo = old })
	h.writeMountInfo = func(mounted bool) {
		content := ""
		if mounted {
			content = "10 1 0:1 / " + diskMount + " rw - ext4 /dev/sda1 rw\n"
		}
		os.WriteFile(f, []byte(content), 0o600)
	}
}

func (h *harness) handle(diskMount string) func(execx.Cmd) (execx.Result, error) {
	return func(c execx.Cmd) (execx.Result, error) {
		switch c.Path {
		case "/usr/bin/mount":
			h.writeMountInfo(true)
		case "/usr/bin/umount":
			h.writeMountInfo(false)
		case "/usr/bin/restic":
			pw, _ := io.ReadAll(c.ExtraFiles[0])
			if string(pw) != "correct horse" {
				return execx.Result{ExitCode: 12}, &execx.ExitError{Cmd: "restic", Code: 12, Stderr: "wrong password"}
			}
			sub := c.Args[slices.Index(c.Args, "--cache-dir")+2]
			switch sub {
			case "cat":
				return execx.Result{Stdout: []byte(`{"id":"` + h.repoID + `"}`)}, nil
			case "backup":
				if h.incompleteBackup && !slices.Contains(c.Args, "name=dioskuri") {
					return execx.Result{Stdout: []byte(summary + "\n"), ExitCode: 3}, &execx.ExitError{Cmd: "restic", Code: 3}
				}
				return execx.Result{Stdout: []byte(summary + "\n")}, nil
			case "stats":
				// Before forget --prune 1000 bytes, afterwards 800.
				h.statsCalls++
				size := 1000
				if h.statsCalls%2 == 0 {
					size = 800
				}
				return execx.Result{Stdout: []byte(fmt.Sprintf(`{"total_size":%d,"total_uncompressed_size":%d,"snapshots_count":3}`, size, size*2))}, nil
			case "snapshots":
				return execx.Result{Stdout: []byte(`[{"id":"abc","hostname":"server","tags":["module=files","name=a"]}]`)}, nil
			case "forget":
				return execx.Result{Stdout: []byte("remove 1 snapshots\n"), Stderr: []byte("[0:00] 100.00%  1 / 1 files deleted\n")}, nil
			}
		}
		return execx.Result{}, nil
	}
}

func (h *harness) mount(t *testing.T) {
	t.Helper()
	if err := h.agent.Mount(context.Background(), "castor", []byte("correct horse")); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) runAndWait(t *testing.T, selected ...string) history.Run {
	t.Helper()
	id, err := h.agent.StartRun(context.Background(), selected)
	if err != nil {
		t.Fatal(err)
	}
	h.agent.mu.Lock()
	done := h.agent.done
	h.agent.mu.Unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not finish")
	}
	run, err := h.store.Run(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func (h *harness) commands(prefix string) []string {
	var out []string
	for _, c := range h.runner.Commands() {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func TestMountWrongPassword(t *testing.T) {
	h := newHarness(t)
	err := h.agent.Mount(context.Background(), "castor", []byte("nope"))
	var ue *UserError
	if !errors.As(err, &ue) || !strings.Contains(err.Error(), "wrong password") {
		t.Fatalf("err = %v", err)
	}
	if len(h.commands("/usr/bin/umount")) != 1 {
		t.Error("disk not unmounted after wrong password")
	}
	if st, _ := h.agent.Status(context.Background()); st.State != api.Idle {
		t.Errorf("state = %s", st.State)
	}
}

func TestMountRepoMismatch(t *testing.T) {
	h := newHarness(t)
	h.repoID = "other"
	err := h.agent.Mount(context.Background(), "castor", []byte("correct horse"))
	if err == nil || !strings.Contains(err.Error(), "holds repository other") {
		t.Fatalf("err = %v", err)
	}
}

func TestMountDiskNotConnected(t *testing.T) {
	h := newHarness(t)
	err := h.agent.Mount(context.Background(), "pollux", []byte("correct horse"))
	if err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunContinuesAfterModuleFailure(t *testing.T) {
	a := &fakeModule{name: "a", prepareErr: errors.New("host unreachable")}
	b := &fakeModule{name: "b", warn: "locked file skipped"}
	c := &fakeModule{name: "c"}
	h := newHarness(t, a, b, c)
	h.mount(t)
	run := h.runAndWait(t)

	if run.Status != history.Failed {
		t.Errorf("run status = %s", run.Status)
	}
	got := map[string]history.Status{}
	for _, r := range run.Results {
		got[r.Module] = r.Status
	}
	if got["a"] != history.Failed || got["b"] != history.Warning || got["c"] != history.OK {
		t.Errorf("module statuses = %v", got)
	}
	for _, m := range []*fakeModule{a, b, c} {
		if !m.cleaned {
			t.Errorf("%s: cleanup not called", m.name)
		}
	}
	if a.backedUp || !b.backedUp || !c.backedUp {
		t.Errorf("backedUp passed to cleanup: a=%v b=%v c=%v", a.backedUp, b.backedUp, c.backedUp)
	}
	if run.BytesAdded != 100 || run.CheckStatus != history.OK {
		t.Errorf("run = %+v", run)
	}
	if len(h.commands("/usr/bin/restic --repo")) == 0 || len(h.commands("/usr/sbin/sendmail")) != 1 {
		t.Errorf("commands = %v", h.runner.Commands())
	}
	// The report goes into the repository and the disk is unmounted afterwards.
	var reportIdx, umountIdx int
	for i, c := range h.runner.Commands() {
		if strings.Contains(c, "--tag name=dioskuri") {
			reportIdx = i
		}
		if strings.HasPrefix(c, "/usr/bin/umount") {
			umountIdx = i
		}
	}
	if !slices.ContainsFunc(h.runner.Commands(), func(c string) bool {
		return strings.Contains(c, "--tag module=dioskuri --tag name=dioskuri") && strings.HasSuffix(c, "/stage/dioskuri")
	}) {
		t.Error("report and history not stored as one snapshot")
	}
	if reportIdx == 0 || umountIdx < reportIdx {
		t.Errorf("report %d, umount %d", reportIdx, umountIdx)
	}
	mailBody := h.runner.Stdins[len(h.runner.Stdins)-1]
	for _, want := range []string{"Subject: Dioskuri: backup FAILED on castor", "[failed] a", "host unreachable", "locked file skipped", "safe to unplug", "Next backup: disk castor, due now"} {
		if !strings.Contains(mailBody, want) {
			t.Errorf("mail lacks %q:\n%s", want, mailBody)
		}
	}
	if st, _ := h.agent.Status(context.Background()); st.State != api.Idle || st.Due.Disk != "castor" {
		t.Errorf("status = %+v", st)
	}
}

func TestIncompleteSnapshotIsNotBackedUp(t *testing.T) {
	a := &fakeModule{name: "a"}
	h := newHarness(t, a)
	h.incompleteBackup = true
	h.mount(t)
	run := h.runAndWait(t)
	if len(run.Results) != 1 || run.Results[0].Status != history.Warning {
		t.Fatalf("results = %+v", run.Results)
	}
	if !a.cleaned || a.backedUp {
		t.Errorf("cleanup: cleaned=%v backedUp=%v", a.cleaned, a.backedUp)
	}
}

func TestRunOK(t *testing.T) {
	h := newHarness(t, &fakeModule{name: "a"})
	h.mount(t)
	run := h.runAndWait(t)
	if run.Status != history.OK {
		t.Errorf("status = %s", run.Status)
	}
	if st, _ := h.agent.Status(context.Background()); st.Due.Disk != "pollux" || st.Due.Overdue {
		t.Errorf("due after success = %+v", st.Due)
	}
	if body := h.runner.Stdins[len(h.runner.Stdins)-1]; !strings.Contains(body, "Next backup: disk pollux, due 20") {
		t.Errorf("mail = %s", body)
	}
	forget := h.commands("/usr/bin/restic")
	if !slices.ContainsFunc(forget, func(c string) bool {
		return strings.Contains(c, "forget --prune --group-by host,tags --keep-monthly 12 --keep-yearly 5")
	}) {
		t.Errorf("no forget: %v", forget)
	}
}

func TestCancelRun(t *testing.T) {
	blocker := &fakeModule{name: "slow", block: make(chan struct{})}
	after := &fakeModule{name: "after"}
	h := newHarness(t, blocker, after)
	h.mount(t)
	id, err := h.agent.StartRun(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	<-blocker.block
	if err := h.agent.Cancel(); err != nil {
		t.Fatal(err)
	}
	h.agent.mu.Lock()
	done := h.agent.done
	h.agent.mu.Unlock()
	<-done
	run, _ := h.store.Run(context.Background(), id)
	if run.Status != history.Cancelled {
		t.Errorf("status = %s", run.Status)
	}
	if after.prepared {
		t.Error("module after cancel ran")
	}
	if !blocker.cleaned || blocker.backedUp {
		t.Errorf("cancelled module: cleaned=%v backedUp=%v", blocker.cleaned, blocker.backedUp)
	}
	if slices.ContainsFunc(h.commands("/usr/bin/restic"), func(c string) bool { return strings.Contains(c, " forget ") }) {
		t.Error("forget ran after cancel")
	}
	if len(h.commands("/usr/bin/umount")) == 0 {
		t.Error("disk not unmounted after cancel")
	}
}

func TestStartRunRequiresMountedDisk(t *testing.T) {
	h := newHarness(t, &fakeModule{name: "a"})
	_, err := h.agent.StartRun(context.Background(), nil)
	var ue *UserError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v", err)
	}
}

// recordHost returns the --host of the run record backup (name=dioskuri).
func (h *harness) recordHost(t *testing.T) string {
	t.Helper()
	for _, c := range h.runner.Calls {
		if c.Path == "/usr/bin/restic" && slices.Contains(c.Args, "backup") && slices.Contains(c.Args, "name=dioskuri") {
			return c.Args[slices.Index(c.Args, "--host")+1]
		}
	}
	t.Fatal("no run record backup")
	return ""
}

func TestSnapshotHostIsShortHostNameAtRunStart(t *testing.T) {
	h := newHarness(t, &fakeModule{name: "a"})
	h.mount(t)
	h.runAndWait(t)
	if got := h.recordHost(t); got != "server" {
		t.Fatalf("host = %q, want server", got)
	}
}

func TestConfiguredSnapshotHostOverridesHostName(t *testing.T) {
	h := newHarness(t, &fakeModule{name: "a"})
	h.agent.cfg.Server.Host = "nas-server"
	h.agent.hostname = func() (string, error) { return "localhost", nil }
	h.mount(t)
	h.runAndWait(t)
	if got := h.recordHost(t); got != "nas-server" {
		t.Fatalf("host = %q, want nas-server", got)
	}
}

func TestPlaceholderHostNameRefusesRun(t *testing.T) {
	for _, name := range []string{"localhost", "localhost.localdomain", ""} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, &fakeModule{name: "a"})
			h.agent.hostname = func() (string, error) { return name, nil }
			h.mount(t)
			_, err := h.agent.StartRun(context.Background(), nil)
			var ue *UserError
			if !errors.As(err, &ue) || !strings.Contains(ue.Msg, "[server] host") {
				t.Fatalf("err = %v", err)
			}
			if h.mods[0].prepared {
				t.Fatal("module ran")
			}
			if runs, _ := h.store.Runs(context.Background(), 10); len(runs) != 0 {
				t.Fatalf("runs = %v", runs)
			}
			if s, _ := h.agent.Status(context.Background()); s.State != api.Mounted {
				t.Fatalf("state = %s, want mounted", s.State)
			}
		})
	}
}

func TestRemind(t *testing.T) {
	h := newHarness(t)
	now := time.Date(2027, 3, 1, 18, 0, 0, 0, time.UTC)
	h.agent.now = func() time.Time { return now }
	sent, err := h.agent.Remind(context.Background())
	if err != nil || sent != 1 {
		t.Fatalf("first reminder: %v, %v", sent, err)
	}
	if body := h.runner.Stdins[len(h.runner.Stdins)-1]; !strings.Contains(body, "plug in castor") {
		t.Errorf("body = %s", body)
	}
	sent, _ = h.agent.Remind(context.Background())
	if sent != 0 {
		t.Error("reminder repeated the same day")
	}
	now = now.Add(3 * 24 * time.Hour)
	if sent, _ = h.agent.Remind(context.Background()); sent != 1 {
		t.Error("no reminder after repeat interval")
	}
}

func TestRemindCustom(t *testing.T) {
	h := newHarness(t)
	h.agent.cfg.Reminders = []config.Reminder{{Name: "takeout", Month: 11, Day: 1, Subject: "Recreate the Google Takeout schedule", Body: "It expires after 12 exports."}}
	now := time.Date(2027, 10, 31, 18, 0, 0, 0, time.UTC)
	h.agent.now = func() time.Time { return now }
	// takeoutMails runs the reminder check and returns the takeout mails it
	// sent; the backup reminder is due too and ignored.
	takeoutMails := func() []string {
		t.Helper()
		before := len(h.runner.Stdins)
		if _, err := h.agent.Remind(context.Background()); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range h.runner.Stdins[before:] {
			if strings.Contains(m, "Google Takeout") {
				out = append(out, m)
			}
		}
		return out
	}
	if got := takeoutMails(); len(got) != 0 {
		t.Errorf("day before: %d mails", len(got))
	}
	now = now.Add(24 * time.Hour)
	got := takeoutMails()
	if len(got) != 1 {
		t.Fatalf("on the day: %d mails", len(got))
	}
	for _, want := range []string{"Subject: Dioskuri reminder: Recreate the Google Takeout schedule", "It expires after 12 exports."} {
		if !strings.Contains(got[0], want) {
			t.Errorf("mail lacks %q:\n%s", want, got[0])
		}
	}
	now = now.Add(24 * time.Hour)
	if got := takeoutMails(); len(got) != 0 {
		t.Errorf("day after: %d mails", len(got))
	}
	now = time.Date(2028, 11, 1, 18, 0, 0, 0, time.UTC)
	if got := takeoutMails(); len(got) != 1 {
		t.Errorf("next year: %d mails", len(got))
	}
}

func TestRecoverMarksInterruptedRuns(t *testing.T) {
	h := newHarness(t)
	id, _ := h.store.CreateRun(context.Background(), "castor", nil, time.Now())
	h.writeMountInfo(true)
	if err := h.agent.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	run, _ := h.store.Run(context.Background(), id)
	if run.Status != history.Failed || len(h.commands("/usr/bin/umount")) != 1 {
		t.Errorf("status %s, commands %v", run.Status, h.runner.Commands())
	}
}

func TestShutdownWaitsForCleanup(t *testing.T) {
	blocker := &fakeModule{name: "slow", block: make(chan struct{})}
	h := newHarness(t, blocker)
	h.mount(t)
	if _, err := h.agent.StartRun(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	<-blocker.block
	h.agent.Shutdown(context.Background())
	if !blocker.cleaned {
		t.Error("shutdown returned before cleanup")
	}
	if st, _ := h.agent.Status(context.Background()); st.State != api.Idle {
		t.Errorf("state = %s", st.State)
	}
}

func TestRunRecordsPostmortemData(t *testing.T) {
	h := newHarness(t, &fakeModule{name: "a"})
	// Mounting checks the stats once (mount state), so align the counter.
	h.mount(t)
	h.statsCalls = 0
	run := h.runAndWait(t)
	if run.RepoSize != 800 || run.RepoUncompressed != 1600 || run.PruneFreed != 200 {
		t.Errorf("repo size %d, uncompressed %d, freed %d", run.RepoSize, run.RepoUncompressed, run.PruneFreed)
	}
	ctx := context.Background()
	calls, err := h.store.ResticCalls(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var cmds []string
	for _, c := range calls {
		cmds = append(cmds, strings.Fields(c.Command)[1])
		if strings.Contains(c.Command, "correct horse") {
			t.Fatal("password in recorded command")
		}
	}
	want := []string{"unlock", "backup", "stats", "forget", "check", "snapshots", "stats", "backup"}
	if !slices.Equal(cmds, want) {
		t.Errorf("recorded calls = %v, want %v", cmds, want)
	}
	if calls[1].Module != "a" || calls[1].Summary == "" {
		t.Errorf("backup call: module %q summary %q", calls[1].Module, calls[1].Summary)
	}
	forget, _ := h.store.ResticCall(ctx, calls[3].ID)
	if forget.Stdout != "remove 1 snapshots\n" || !strings.Contains(forget.Stderr, "files deleted") || forget.Module != "maintenance" {
		t.Errorf("forget call = %+v", forget)
	}
	st, err := h.store.LatestRepoState(ctx, "castor")
	if err != nil || st.RunID != run.ID || !strings.Contains(st.Snapshots, `"name=a"`) || !strings.Contains(st.Stats, `"total_size":800`) {
		t.Errorf("state = %+v, %v", st, err)
	}
	// The mount also recorded calls and a state, outside any run.
	var outside int
	h.store.DB().QueryRow(`SELECT COUNT(*) FROM restic_calls WHERE run_id IS NULL`).Scan(&outside)
	if outside < 3 {
		t.Errorf("calls outside runs = %d, want cat config, snapshots, stats", outside)
	}
	if body := h.runner.Stdins[len(h.runner.Stdins)-1]; !strings.Contains(body, "Repository: 800 B stored (1.6 KiB uncompressed), prune freed 200 B") {
		t.Errorf("report lacks repository line:\n%s", body)
	}
}

func TestRateMeter(t *testing.T) {
	var m rateMeter
	t0 := time.Unix(1000, 0)
	if m.rate() != 0 {
		t.Error("rate without samples")
	}
	// 100 MiB/s for 30 s, then 10 MiB/s: the window reflects the recent speed.
	for i := 0; i <= 30; i++ {
		m.add(t0.Add(time.Duration(i)*time.Second), int64(i)*100<<20)
	}
	if r := m.rate(); r < 99<<20 || r > 101<<20 {
		t.Errorf("rate = %.0f", r)
	}
	for i := 1; i <= 20; i++ {
		m.add(t0.Add(time.Duration(30+i)*time.Second), 3000<<20+int64(i)*10<<20)
	}
	if r := m.rate(); r < 9<<20 || r > 11<<20 {
		t.Errorf("rate after slowdown = %.0f", r)
	}
	if len(m.samples) > 13 {
		t.Errorf("kept %d samples", len(m.samples))
	}
}

func TestFormatProgressSpeed(t *testing.T) {
	s := restic.Status{PercentDone: 0.061, BytesDone: 56 << 30, TotalBytes: 938 << 30, FilesDone: 42025, TotalFiles: 105675, SecondsSpent: 700, SecondsLeft: 9484}
	got := formatProgress("nas", s, 109<<20)
	for _, want := range []string{"109.0 MiB/s", "(avg 81.9 MiB/s)", "2h38m4s left"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
}

func TestRunTimeline(t *testing.T) {
	h := newHarness(t, &fakeModule{name: "a", prepareErr: errors.New("down")}, &fakeModule{name: "b", warn: "w"}, &fakeModule{name: "c"})
	_, events := h.agent.Hub().Subscribe()
	h.mount(t)
	h.runAndWait(t)
	var last string
	for len(events) > 0 {
		e := <-events
		if e.Kind == "steps" {
			last = e.Data
		}
	}
	var steps []api.Step
	if err := json.Unmarshal([]byte(last), &steps); err != nil {
		t.Fatalf("steps event %q: %v", last, err)
	}
	want := []api.Step{{Name: "a", State: "failed"}, {Name: "b", State: "warning"}, {Name: "c", State: "ok"},
		{Name: "maintenance", State: "ok"}, {Name: "unmount", State: "ok"}}
	if !slices.Equal(steps, want) {
		t.Errorf("timeline = %v, want %v", steps, want)
	}
}
