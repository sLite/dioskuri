// Package history stores enrolled disks and backup runs in SQLite.
package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// Disk is an enrolled backup disk.
type Disk struct {
	Name       string
	FSUUID     string
	RepoID     string
	EnrolledAt time.Time
	LastSeenAt time.Time
	SizeBytes  int64
	FreeBytes  int64
}

// Status of a run or module.
type Status string

const (
	Running   Status = "running"
	OK        Status = "ok"
	Warning   Status = "warning"
	Failed    Status = "failed"
	Cancelled Status = "cancelled"
)

// Succeeded reports whether a run produced a usable backup.
func (s Status) Succeeded() bool { return s == OK || s == Warning }

// Run is one backup run on one disk.
type Run struct {
	ID          int64
	Disk        string
	StartedAt   time.Time
	FinishedAt  time.Time
	Status      Status
	Modules     []string
	BytesAdded  int64
	CheckStatus Status
	CheckOutput string
	Error       string
	// Repository storage after the run, and what forget --prune freed.
	RepoSize         int64
	RepoUncompressed int64
	PruneFreed       int64
	Results          []ModuleResult
}

// ResticCall is the full record of one restic invocation. RunID is 0 for
// calls outside a run, such as the password check when mounting.
type ResticCall struct {
	ID        int64
	RunID     int64
	Disk      string
	Module    string
	StartedAt time.Time
	Duration  time.Duration
	ExitCode  int
	Command   string
	Summary   string
	Stdout    string
	Stderr    string
	// StdoutBytes and StderrBytes are set by ResticCalls, which omits bodies.
	StdoutBytes int
	StderrBytes int
}

// RepoState is what a disk's repository held at one moment: restic's
// snapshot list and storage statistics, both as raw JSON.
type RepoState struct {
	ID        int64
	Disk      string
	RunID     int64
	TakenAt   time.Time
	Snapshots string
	Stats     string
}

// ModuleResult is the outcome of one module in a run.
type ModuleResult struct {
	Module       string
	Type         string
	Status       Status
	StartedAt    time.Time
	FinishedAt   time.Time
	FilesNew     int64
	FilesChanged int64
	BytesAdded   int64
	// BytesProcessed is what restic read; BackupSeconds is restic's own
	// backup time. Together they give the module's read speed.
	BytesProcessed int64
	BackupSeconds  float64
	// SnapshotHost is the restic host of the module's snapshots.
	SnapshotHost string
	Snapshots    []string
	Warnings     []string
	Error        string
}

// ErrNotFound is returned for unknown disks or runs.
var ErrNotFound = errors.New("not found")

// Store is the history database.
type Store struct{ db *sql.DB }

// Open opens or creates the database and applies migrations.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("history %s: %w", path, err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DB exposes the database for tests and ad-hoc queries.
func (s *Store) DB() *sql.DB { return s.db }

var migrations = []string{
	`CREATE TABLE disks (
		name TEXT PRIMARY KEY,
		fs_uuid TEXT NOT NULL UNIQUE,
		repo_id TEXT NOT NULL,
		enrolled_at INTEGER NOT NULL,
		last_seen_at INTEGER NOT NULL DEFAULT 0,
		size_bytes INTEGER NOT NULL DEFAULT 0,
		free_bytes INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE runs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		disk TEXT NOT NULL REFERENCES disks(name),
		started_at INTEGER NOT NULL,
		finished_at INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL,
		modules TEXT NOT NULL,
		bytes_added INTEGER NOT NULL DEFAULT 0,
		check_status TEXT NOT NULL DEFAULT '',
		check_output TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE module_results (
		run_id INTEGER NOT NULL REFERENCES runs(id),
		seq INTEGER NOT NULL,
		module TEXT NOT NULL,
		type TEXT NOT NULL,
		status TEXT NOT NULL,
		started_at INTEGER NOT NULL,
		finished_at INTEGER NOT NULL,
		files_new INTEGER NOT NULL,
		files_changed INTEGER NOT NULL,
		bytes_added INTEGER NOT NULL,
		snapshots TEXT NOT NULL,
		warnings TEXT NOT NULL,
		error TEXT NOT NULL,
		PRIMARY KEY (run_id, seq)
	);
	CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`,
	`ALTER TABLE module_results ADD COLUMN snapshot_host TEXT NOT NULL DEFAULT '';`,
	// Warnings get their own table so every unreadable file can be kept.
	`CREATE TABLE module_warnings (
		run_id INTEGER NOT NULL,
		seq INTEGER NOT NULL,
		idx INTEGER NOT NULL,
		text TEXT NOT NULL,
		PRIMARY KEY (run_id, seq, idx),
		FOREIGN KEY (run_id, seq) REFERENCES module_results(run_id, seq)
	);
	INSERT INTO module_warnings (run_id, seq, idx, text)
		SELECT m.run_id, m.seq, CAST(j.key AS INTEGER), j.value
		FROM module_results m, json_each(m.warnings) j;
	ALTER TABLE module_results DROP COLUMN warnings;`,
	// Postmortem data: every restic call, and the repository state per disk.
	`CREATE TABLE restic_calls (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		run_id INTEGER REFERENCES runs(id),
		disk TEXT NOT NULL,
		module TEXT NOT NULL,
		started_at INTEGER NOT NULL,
		duration_ms INTEGER NOT NULL,
		exit_code INTEGER NOT NULL,
		command TEXT NOT NULL,
		summary TEXT NOT NULL,
		stdout TEXT NOT NULL,
		stderr TEXT NOT NULL
	);
	CREATE INDEX restic_calls_run ON restic_calls(run_id);
	CREATE TABLE repo_states (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		disk TEXT NOT NULL REFERENCES disks(name),
		run_id INTEGER REFERENCES runs(id),
		taken_at INTEGER NOT NULL,
		snapshots TEXT NOT NULL,
		stats TEXT NOT NULL
	);
	CREATE INDEX repo_states_disk ON repo_states(disk, id);
	ALTER TABLE runs ADD COLUMN repo_size INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE runs ADD COLUMN repo_uncompressed INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE runs ADD COLUMN prune_freed INTEGER NOT NULL DEFAULT 0;`,
	`ALTER TABLE module_results ADD COLUMN bytes_processed INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE module_results ADD COLUMN backup_seconds REAL NOT NULL DEFAULT 0;`,
}

func (s *Store) migrate() error {
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	for i := version; i < len(migrations); i++ {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromUnix(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(v, 0)
}

// AddDisk records a newly enrolled disk.
func (s *Store) AddDisk(ctx context.Context, d Disk) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO disks (name, fs_uuid, repo_id, enrolled_at, last_seen_at, size_bytes, free_bytes) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		d.Name, d.FSUUID, d.RepoID, unix(d.EnrolledAt), unix(d.LastSeenAt), d.SizeBytes, d.FreeBytes)
	return err
}

// Disks returns all enrolled disks in enrollment order.
func (s *Store) Disks(ctx context.Context) ([]Disk, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, fs_uuid, repo_id, enrolled_at, last_seen_at, size_bytes, free_bytes FROM disks ORDER BY enrolled_at, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Disk
	for rows.Next() {
		var d Disk
		var enrolled, seen int64
		if err := rows.Scan(&d.Name, &d.FSUUID, &d.RepoID, &enrolled, &seen, &d.SizeBytes, &d.FreeBytes); err != nil {
			return nil, err
		}
		d.EnrolledAt, d.LastSeenAt = fromUnix(enrolled), fromUnix(seen)
		out = append(out, d)
	}
	return out, rows.Err()
}

// Disk returns one disk by name.
func (s *Store) Disk(ctx context.Context, name string) (Disk, error) {
	disks, err := s.Disks(ctx)
	if err != nil {
		return Disk{}, err
	}
	for _, d := range disks {
		if d.Name == name {
			return d, nil
		}
	}
	return Disk{}, fmt.Errorf("disk %q: %w", name, ErrNotFound)
}

// UpdateDiskSpace records the disk's size and free space as last seen.
func (s *Store) UpdateDiskSpace(ctx context.Context, name string, size, free int64, seen time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE disks SET size_bytes = ?, free_bytes = ?, last_seen_at = ? WHERE name = ?`, size, free, unix(seen), name)
	return err
}

// CreateRun starts a run record.
func (s *Store) CreateRun(ctx context.Context, disk string, modules []string, started time.Time) (int64, error) {
	mods, _ := json.Marshal(modules)
	res, err := s.db.ExecContext(ctx, `INSERT INTO runs (disk, started_at, status, modules) VALUES (?, ?, ?, ?)`, disk, unix(started), Running, string(mods))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// AddModuleResult stores the result of one module with all its warnings.
func (s *Store) AddModuleResult(ctx context.Context, runID int64, r ModuleResult) error {
	snaps, _ := json.Marshal(nonNil(r.Snapshots))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var seq int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM module_results WHERE run_id = ?`, runID).Scan(&seq); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO module_results (run_id, seq, module, type, status, started_at, finished_at, files_new, files_changed, bytes_added, bytes_processed, backup_seconds, snapshot_host, snapshots, error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		runID, seq, r.Module, r.Type, r.Status, unix(r.StartedAt), unix(r.FinishedAt), r.FilesNew, r.FilesChanged, r.BytesAdded, r.BytesProcessed, r.BackupSeconds, r.SnapshotHost, string(snaps), r.Error); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO module_warnings (run_id, seq, idx, text) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, w := range r.Warnings {
		if _, err := stmt.ExecContext(ctx, runID, seq, i, w); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// FinishRun stores the final state of a run.
func (s *Store) FinishRun(ctx context.Context, r Run) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET finished_at = ?, status = ?, bytes_added = ?, check_status = ?, check_output = ?, error = ?,
		repo_size = ?, repo_uncompressed = ?, prune_freed = ? WHERE id = ?`,
		unix(r.FinishedAt), r.Status, r.BytesAdded, r.CheckStatus, r.CheckOutput, r.Error,
		r.RepoSize, r.RepoUncompressed, r.PruneFreed, r.ID)
	return err
}

// FailInterrupted marks runs left "running" by a previous agent process.
func (s *Store) FailInterrupted(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET status = ?, finished_at = ?, error = 'agent stopped during the run' WHERE status = ?`, Failed, unix(now), Running)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

const runColumns = `id, disk, started_at, finished_at, status, modules, bytes_added, check_status, check_output, error, repo_size, repo_uncompressed, prune_freed`

func scanRun(scan func(...any) error) (Run, error) {
	var r Run
	var started, finished int64
	var mods string
	if err := scan(&r.ID, &r.Disk, &started, &finished, &r.Status, &mods, &r.BytesAdded, &r.CheckStatus, &r.CheckOutput, &r.Error, &r.RepoSize, &r.RepoUncompressed, &r.PruneFreed); err != nil {
		return Run{}, err
	}
	r.StartedAt, r.FinishedAt = fromUnix(started), fromUnix(finished)
	_ = json.Unmarshal([]byte(mods), &r.Modules)
	return r, nil
}

// Runs returns the newest runs first, without module results.
func (s *Store) Runs(ctx context.Context, limit int) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+runColumns+` FROM runs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Run returns one run with its module results.
func (s *Store) Run(ctx context.Context, id int64) (Run, error) {
	r, err := scanRun(s.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM runs WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, fmt.Errorf("run %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return Run{}, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT seq, module, type, status, started_at, finished_at, files_new, files_changed, bytes_added, bytes_processed, backup_seconds, snapshot_host, snapshots, error FROM module_results WHERE run_id = ? ORDER BY seq`, id)
	if err != nil {
		return Run{}, err
	}
	defer rows.Close()
	bySeq := map[int64]int{}
	for rows.Next() {
		var m ModuleResult
		var seq, started, finished int64
		var snaps string
		if err := rows.Scan(&seq, &m.Module, &m.Type, &m.Status, &started, &finished, &m.FilesNew, &m.FilesChanged, &m.BytesAdded, &m.BytesProcessed, &m.BackupSeconds, &m.SnapshotHost, &snaps, &m.Error); err != nil {
			return Run{}, err
		}
		m.StartedAt, m.FinishedAt = fromUnix(started), fromUnix(finished)
		_ = json.Unmarshal([]byte(snaps), &m.Snapshots)
		bySeq[seq] = len(r.Results)
		r.Results = append(r.Results, m)
	}
	if err := rows.Err(); err != nil {
		return Run{}, err
	}
	rows.Close()
	wrows, err := s.db.QueryContext(ctx, `SELECT seq, text FROM module_warnings WHERE run_id = ? ORDER BY seq, idx`, id)
	if err != nil {
		return Run{}, err
	}
	defer wrows.Close()
	for wrows.Next() {
		var seq int64
		var text string
		if err := wrows.Scan(&seq, &text); err != nil {
			return Run{}, err
		}
		if i, ok := bySeq[seq]; ok {
			r.Results[i].Warnings = append(r.Results[i].Warnings, text)
		}
	}
	return r, wrows.Err()
}

// LastSuccess returns the start time of each disk's newest successful run.
func (s *Store) LastSuccess(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT disk, MAX(started_at) FROM runs WHERE status IN (?, ?) GROUP BY disk`, OK, Warning)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var disk string
		var started int64
		if err := rows.Scan(&disk, &started); err != nil {
			return nil, err
		}
		out[disk] = fromUnix(started)
	}
	return out, rows.Err()
}

// Snapshot writes a consistent copy of the database to path, which must not
// exist.
func (s *Store) Snapshot(ctx context.Context, path string) error {
	_, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, path)
	return err
}

func nullable(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// AddResticCall stores one restic invocation.
func (s *Store) AddResticCall(ctx context.Context, c ResticCall) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO restic_calls (run_id, disk, module, started_at, duration_ms, exit_code, command, summary, stdout, stderr)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		nullable(c.RunID), c.Disk, c.Module, unix(c.StartedAt), c.Duration.Milliseconds(), c.ExitCode, c.Command, c.Summary, c.Stdout, c.Stderr)
	return err
}

// ResticCalls lists a run's restic calls in order, without output bodies.
func (s *Store) ResticCalls(ctx context.Context, runID int64) ([]ResticCall, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, disk, module, started_at, duration_ms, exit_code, command, summary, length(stdout), length(stderr)
		FROM restic_calls WHERE run_id = ? ORDER BY id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ResticCall
	for rows.Next() {
		c := ResticCall{RunID: runID}
		var started, ms int64
		if err := rows.Scan(&c.ID, &c.Disk, &c.Module, &started, &ms, &c.ExitCode, &c.Command, &c.Summary, &c.StdoutBytes, &c.StderrBytes); err != nil {
			return nil, err
		}
		c.StartedAt, c.Duration = fromUnix(started), time.Duration(ms)*time.Millisecond
		out = append(out, c)
	}
	return out, rows.Err()
}

// ResticCall returns one call with its full output.
func (s *Store) ResticCall(ctx context.Context, id int64) (ResticCall, error) {
	var c ResticCall
	var runID sql.NullInt64
	var started, ms int64
	err := s.db.QueryRowContext(ctx, `SELECT id, run_id, disk, module, started_at, duration_ms, exit_code, command, summary, stdout, stderr FROM restic_calls WHERE id = ?`, id).
		Scan(&c.ID, &runID, &c.Disk, &c.Module, &started, &ms, &c.ExitCode, &c.Command, &c.Summary, &c.Stdout, &c.Stderr)
	if errors.Is(err, sql.ErrNoRows) {
		return ResticCall{}, fmt.Errorf("restic call %d: %w", id, ErrNotFound)
	}
	c.RunID, c.StartedAt, c.Duration = runID.Int64, fromUnix(started), time.Duration(ms)*time.Millisecond
	c.StdoutBytes, c.StderrBytes = len(c.Stdout), len(c.Stderr)
	return c, err
}

// AddRepoState stores what a disk's repository holds now.
func (s *Store) AddRepoState(ctx context.Context, st RepoState) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO repo_states (disk, run_id, taken_at, snapshots, stats) VALUES (?, ?, ?, ?, ?)`,
		st.Disk, nullable(st.RunID), unix(st.TakenAt), st.Snapshots, st.Stats)
	return err
}

// LatestRepoState returns the newest recorded state of a disk.
func (s *Store) LatestRepoState(ctx context.Context, disk string) (RepoState, error) {
	var st RepoState
	var runID sql.NullInt64
	var taken int64
	err := s.db.QueryRowContext(ctx, `SELECT id, disk, run_id, taken_at, snapshots, stats FROM repo_states WHERE disk = ? ORDER BY id DESC LIMIT 1`, disk).
		Scan(&st.ID, &st.Disk, &runID, &taken, &st.Snapshots, &st.Stats)
	if errors.Is(err, sql.ErrNoRows) {
		return RepoState{}, fmt.Errorf("state of disk %s: %w", disk, ErrNotFound)
	}
	st.RunID, st.TakenAt = runID.Int64, fromUnix(taken)
	return st, err
}

// Meta reads a key; missing keys return "".
func (s *Store) Meta(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetMeta writes a key.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
