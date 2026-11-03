package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestRunLifecycle(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	t0 := time.Unix(1_800_000_000, 0)
	if err := s.AddDisk(ctx, Disk{Name: "castor", FSUUID: "u1", RepoID: "r1", EnrolledAt: t0}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddDisk(ctx, Disk{Name: "dup", FSUUID: "u1", RepoID: "r2", EnrolledAt: t0}); err == nil {
		t.Error("duplicate filesystem UUID accepted")
	}
	id, err := s.CreateRun(ctx, "castor", []string{"server", "coolify"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []ModuleResult{
		{Module: "server", Type: "files", Status: OK, StartedAt: t0, FinishedAt: t0.Add(time.Minute), BytesAdded: 10, Snapshots: []string{"s1"}},
		{Module: "coolify", Type: "libvirt_vm", Status: Warning, Warnings: []string{"w"}, StartedAt: t0, FinishedAt: t0},
	} {
		if err := s.AddModuleResult(ctx, id, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.FinishRun(ctx, Run{ID: id, Status: Warning, FinishedAt: t0.Add(time.Hour), BytesAdded: 10, CheckStatus: OK}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != Warning || len(r.Results) != 2 || r.Results[0].Module != "server" || r.Results[1].Warnings[0] != "w" || r.Modules[1] != "coolify" {
		t.Errorf("run = %+v", r)
	}
	last, err := s.LastSuccess(ctx)
	if err != nil || !last["castor"].Equal(t0) {
		t.Errorf("last success = %v, %v", last, err)
	}
	if _, err := s.Run(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing run err = %v", err)
	}
}

func TestFailInterrupted(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	s.AddDisk(ctx, Disk{Name: "castor", FSUUID: "u", RepoID: "r", EnrolledAt: time.Now()})
	id, _ := s.CreateRun(ctx, "castor", nil, time.Now())
	n, err := s.FailInterrupted(ctx, time.Now())
	if err != nil || n != 1 {
		t.Fatalf("n = %d, %v", n, err)
	}
	r, _ := s.Run(ctx, id)
	if r.Status != Failed {
		t.Errorf("status = %s", r.Status)
	}
	last, _ := s.LastSuccess(ctx)
	if len(last) != 0 {
		t.Errorf("failed run counted as success: %v", last)
	}
}

func TestReopenKeepsData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.SetMeta(context.Background(), "k", "v")
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v, _ := s.Meta(context.Background(), "k"); v != "v" {
		t.Errorf("meta = %q", v)
	}
}

func TestSnapshot(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	s.AddDisk(ctx, Disk{Name: "castor", FSUUID: "u", RepoID: "r", EnrolledAt: time.Now()})
	path := filepath.Join(t.TempDir(), "copy.db")
	if err := s.Snapshot(ctx, path); err != nil {
		t.Fatal(err)
	}
	c, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if d, err := c.Disk(ctx, "castor"); err != nil || d.RepoID != "r" {
		t.Errorf("copy: %+v, %v", d, err)
	}
}

func TestAllWarningsStored(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	s.AddDisk(ctx, Disk{Name: "castor", FSUUID: "u", RepoID: "r", EnrolledAt: time.Now()})
	id, _ := s.CreateRun(ctx, "castor", []string{"a", "b"}, time.Now())
	many := make([]string, 20000)
	for i := range many {
		many[i] = fmt.Sprintf("/home/f%05d: permission denied", i)
	}
	if err := s.AddModuleResult(ctx, id, ModuleResult{Module: "a", Status: Warning, Warnings: many}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddModuleResult(ctx, id, ModuleResult{Module: "b", Status: OK}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Results) != 2 || len(r.Results[0].Warnings) != len(many) || r.Results[0].Warnings[19999] != many[19999] || len(r.Results[1].Warnings) != 0 {
		t.Errorf("results: %d, warnings a=%d b=%d", len(r.Results), len(r.Results[0].Warnings), len(r.Results[1].Warnings))
	}
}

// A database from 0.3.x keeps its warnings when the table is introduced.
func TestMigrationMovesWarnings(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:2] {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	db.Exec(`PRAGMA user_version = 2`)
	db.Exec(`INSERT INTO disks (name, fs_uuid, repo_id, enrolled_at) VALUES ('castor', 'u', 'r', 1)`)
	db.Exec(`INSERT INTO runs (id, disk, started_at, status, modules) VALUES (1, 'castor', 1, 'warning', '["a"]')`)
	if _, err := db.Exec(`INSERT INTO module_results (run_id, seq, module, type, status, started_at, finished_at, files_new, files_changed, bytes_added, snapshots, warnings, error)
		VALUES (1, 0, 'a', 'files', 'warning', 1, 2, 0, 0, 0, '[]', '["w1","w2"]', '')`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.Run(ctx, 1)
	if err != nil || len(r.Results) != 1 || !slices.Equal(r.Results[0].Warnings, []string{"w1", "w2"}) {
		t.Errorf("migrated run = %+v, %v", r, err)
	}
}
