// Package restic wraps the restic CLI. The repository password is passed
// through an inherited pipe, never in argv or the environment.
package restic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"dioskuri/internal/execx"
	"dioskuri/internal/paths"
)

// GroupBy defines a snapshot series, for both the parent snapshot and
// retention: the machine the data comes from plus the module's tags.
const GroupBy = "host,tags"

var (
	ErrWrongPassword = errors.New("wrong repository password")
	ErrNoRepository  = errors.New("repository does not exist")
	ErrLocked        = errors.New("repository is locked")
)

// Repo is one restic repository.
type Repo struct {
	Runner   execx.Runner
	Path     string
	CacheDir string
	Password []byte
	// Record, if set, receives every restic call for the history.
	Record func(Call)
}

// Call is the full record of one restic invocation, kept for postmortems.
type Call struct {
	// Args are the restic arguments after the repository options; they
	// never contain the password.
	Args     []string
	Start    time.Time
	Duration time.Duration
	ExitCode int
	// Summary is the raw summary JSON of a backup.
	Summary string
	// Stdout is the full output; for backups without progress lines.
	Stdout string
	Stderr string
}

func (r *Repo) record(args []string, start time.Time, res execx.Result, err error, summary, stdout string) {
	if r.Record == nil {
		return
	}
	code := res.ExitCode
	if err != nil && code == 0 {
		code = execx.ExitCode(err)
	}
	r.Record(Call{Args: args, Start: start, Duration: time.Since(start), ExitCode: code,
		Summary: summary, Stdout: stdout, Stderr: string(res.Stderr)})
}

func (r *Repo) command(args ...string) (execx.Cmd, func(), error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return execx.Cmd{}, nil, err
	}
	// The password fits the pipe buffer, so writing before start cannot block.
	if _, err := pw.Write(r.Password); err != nil {
		pr.Close()
		pw.Close()
		return execx.Cmd{}, nil, err
	}
	pw.Close()
	base := []string{"--repo", r.Path, "--password-file", "/dev/fd/3"}
	if r.CacheDir != "" {
		base = append(base, "--cache-dir", r.CacheDir)
	}
	cmd := execx.Cmd{Path: paths.Restic, Args: append(base, args...), ExtraFiles: []*os.File{pr}}
	return cmd, func() { pr.Close() }, nil
}

func (r *Repo) run(ctx context.Context, args ...string) (execx.Result, error) {
	cmd, done, err := r.command(args...)
	if err != nil {
		return execx.Result{}, err
	}
	defer done()
	start := time.Now()
	res, err := r.Runner.Run(ctx, cmd)
	r.record(args, start, res, err, "", string(res.Stdout))
	return res, classify(err)
}

// classify maps restic exit codes (restic 0.17) to sentinel errors.
func classify(err error) error {
	if err == nil {
		return nil
	}
	var ee *execx.ExitError
	if !errors.As(err, &ee) {
		return err
	}
	switch {
	case ee.Code == 12 || strings.Contains(ee.Stderr, "wrong password"):
		return fmt.Errorf("%w: %v", ErrWrongPassword, err)
	case ee.Code == 10:
		return fmt.Errorf("%w: %v", ErrNoRepository, err)
	case ee.Code == 11:
		return fmt.Errorf("%w: %v", ErrLocked, err)
	}
	return err
}

// Init creates the repository.
func (r *Repo) Init(ctx context.Context) error {
	_, err := r.run(ctx, "init")
	return err
}

// ID returns the repository ID; it also proves the password is right.
func (r *Repo) ID(ctx context.Context) (string, error) {
	res, err := r.run(ctx, "cat", "config")
	if err != nil {
		return "", err
	}
	var cfg struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(res.Stdout, &cfg); err != nil {
		return "", fmt.Errorf("restic cat config: %w", err)
	}
	if cfg.ID == "" {
		return "", errors.New("restic cat config: empty repository id")
	}
	return cfg.ID, nil
}

// Unlock removes stale locks left by interrupted runs.
func (r *Repo) Unlock(ctx context.Context) error {
	_, err := r.run(ctx, "unlock")
	return err
}

// BackupOptions selects what one restic backup call stores.
type BackupOptions struct {
	Host        string
	Tags        []string
	Dir         string
	Paths       []string
	Excludes    []string
	IgnoreInode bool
	// StdinCommand, if set, is run by restic and its output stored as
	// StdinFilename instead of Paths.
	StdinCommand  []string
	StdinFilename string
}

// Status is a restic progress update.
type Status struct {
	PercentDone  float64  `json:"percent_done"`
	TotalFiles   int64    `json:"total_files"`
	FilesDone    int64    `json:"files_done"`
	TotalBytes   int64    `json:"total_bytes"`
	BytesDone    int64    `json:"bytes_done"`
	ErrorCount   int64    `json:"error_count"`
	SecondsLeft  int64    `json:"seconds_remaining"`
	SecondsSpent int64    `json:"seconds_elapsed"`
	CurrentFiles []string `json:"current_files"`
}

// Summary is the result of one backup call.
type Summary struct {
	FilesNew            int64   `json:"files_new"`
	FilesChanged        int64   `json:"files_changed"`
	FilesUnmodified     int64   `json:"files_unmodified"`
	DataAdded           int64   `json:"data_added"`
	DataAddedPacked     int64   `json:"data_added_packed"`
	TotalFilesProcessed int64   `json:"total_files_processed"`
	TotalBytesProcessed int64   `json:"total_bytes_processed"`
	TotalDuration       float64 `json:"total_duration"`
	SnapshotID          string  `json:"snapshot_id"`
	// Warnings lists every file restic could not read.
	Warnings []string `json:"-"`
	// Incomplete is true if restic exited 3: the snapshot exists but some
	// files were unreadable.
	Incomplete bool `json:"-"`
}

type message struct {
	MessageType string          `json:"message_type"`
	Error       json.RawMessage `json:"error"`
	During      string          `json:"during"`
	Item        string          `json:"item"`
}

// Backup runs restic backup and reports progress to onStatus.
func (r *Repo) Backup(ctx context.Context, o BackupOptions, onStatus func(Status)) (Summary, error) {
	// Series are host plus tags, so changing paths keeps the parent snapshot.
	args := []string{"backup", "--json", "--host", o.Host, "--group-by", GroupBy}
	for _, t := range o.Tags {
		args = append(args, "--tag", t)
	}
	for _, e := range o.Excludes {
		args = append(args, "--exclude", e)
	}
	if o.IgnoreInode {
		args = append(args, "--ignore-inode")
	}
	if len(o.StdinCommand) > 0 {
		args = append(args, "--stdin-from-command", "--stdin-filename", o.StdinFilename, "--")
		args = append(args, o.StdinCommand...)
	} else {
		args = append(args, "--")
		args = append(args, o.Paths...)
	}

	cmd, done, err := r.command(args...)
	if err != nil {
		return Summary{}, err
	}
	defer done()
	cmd.Dir = o.Dir
	var (
		mu         sync.Mutex
		sum        Summary
		warnings   []string
		gotSummary bool
		parseErr   error
	)
	addWarning := func(w string) {
		mu.Lock()
		defer mu.Unlock()
		warnings = append(warnings, w)
	}
	var stdout strings.Builder
	var summaryLine string
	cmd.OnStdoutLine = func(line string) {
		var m message
		if json.Unmarshal([]byte(line), &m) != nil {
			mu.Lock()
			stdout.WriteString(line + "\n")
			mu.Unlock()
			return
		}
		if m.MessageType != "status" {
			mu.Lock()
			stdout.WriteString(line + "\n")
			mu.Unlock()
		}
		switch m.MessageType {
		case "status":
			var s Status
			if json.Unmarshal([]byte(line), &s) == nil && onStatus != nil {
				onStatus(s)
			}
		case "error":
			addWarning(formatError(m))
		case "summary":
			mu.Lock()
			if err := json.Unmarshal([]byte(line), &sum); err != nil {
				parseErr = err
			}
			gotSummary = true
			summaryLine = line
			mu.Unlock()
		}
	}
	// restic writes per-file errors to stderr, as JSON with --json.
	cmd.OnStderrLine = func(line string) {
		var m message
		if json.Unmarshal([]byte(line), &m) == nil && m.MessageType == "error" {
			addWarning(formatError(m))
		}
	}
	start := time.Now()
	res, err := r.Runner.Run(ctx, cmd)
	r.record(args, start, res, err, summaryLine, stdout.String())
	sum.Warnings = warnings
	if err != nil && execx.ExitCode(err) == 3 && gotSummary {
		sum.Incomplete = true
		return sum, nil
	}
	if err != nil {
		return sum, classify(err)
	}
	if parseErr != nil {
		return sum, fmt.Errorf("restic backup summary: %w", parseErr)
	}
	if !gotSummary {
		return sum, errors.New("restic backup: no summary in output")
	}
	return sum, nil
}

func formatError(m message) string {
	msg := string(m.Error)
	var s string
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(m.Error, &s) == nil {
		msg = s
	} else if json.Unmarshal(m.Error, &obj) == nil && obj.Message != "" {
		msg = obj.Message
	}
	if m.Item != "" && !strings.Contains(msg, m.Item) {
		return m.Item + ": " + msg
	}
	return msg
}

// Policy is the retention applied per snapshot group (host and paths).
type Policy struct {
	KeepMonthly int
	KeepYearly  int
}

// Forget removes snapshots outside the policy and prunes unused data.
func (r *Repo) Forget(ctx context.Context, p Policy) error {
	args := []string{"forget", "--prune", "--group-by", GroupBy}
	if p.KeepMonthly > 0 {
		args = append(args, "--keep-monthly", strconv.Itoa(p.KeepMonthly))
	}
	if p.KeepYearly > 0 {
		args = append(args, "--keep-yearly", strconv.Itoa(p.KeepYearly))
	}
	_, err := r.run(ctx, args...)
	return err
}

// Snapshots returns the raw JSON list of all snapshots.
func (r *Repo) Snapshots(ctx context.Context) ([]byte, error) {
	res, err := r.run(ctx, "snapshots", "--json")
	return res.Stdout, err
}

// Stats describes the repository's actual storage use.
type Stats struct {
	TotalSize             int64   `json:"total_size"`
	TotalUncompressedSize int64   `json:"total_uncompressed_size"`
	CompressionRatio      float64 `json:"compression_ratio"`
	TotalBlobCount        int64   `json:"total_blob_count"`
	SnapshotsCount        int64   `json:"snapshots_count"`
}

// Stats returns storage use after deduplication and compression, parsed and
// as raw JSON.
func (r *Repo) Stats(ctx context.Context) (Stats, []byte, error) {
	res, err := r.run(ctx, "stats", "--mode", "raw-data", "--json")
	if err != nil {
		return Stats{}, nil, err
	}
	var s Stats
	if err := json.Unmarshal(res.Stdout, &s); err != nil {
		return Stats{}, res.Stdout, fmt.Errorf("restic stats: %w", err)
	}
	return s, res.Stdout, nil
}

// Check verifies repository structure and reads a subset of the data. The
// output combines stdout and stderr, where restic reports problems.
func (r *Repo) Check(ctx context.Context, readDataSubset string) (string, error) {
	res, err := r.run(ctx, "check", "--read-data-subset", readDataSubset)
	out := strings.TrimSpace(string(res.Stdout) + "\n" + string(res.Stderr))
	return out, err
}
