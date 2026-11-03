package restic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"dioskuri/internal/execx"
)

func TestPasswordIsPassedThroughPipe(t *testing.T) {
	var got string
	f := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		if len(c.ExtraFiles) != 1 {
			t.Fatalf("extra files = %d", len(c.ExtraFiles))
		}
		b, _ := io.ReadAll(c.ExtraFiles[0])
		got = string(b)
		return execx.Result{Stdout: []byte(`{"version":2,"id":"abc123","chunker_polynomial":"1"}`)}, nil
	}}
	r := &Repo{Runner: f, Path: "/mnt/x/restic", CacheDir: "/cache", Password: []byte("s3cret")}
	id, err := r.ID(context.Background())
	if err != nil || id != "abc123" {
		t.Fatalf("ID = %q, %v", id, err)
	}
	if got != "s3cret" {
		t.Errorf("password via pipe = %q", got)
	}
	args := f.Calls[0].Args
	if !slices.Contains(args, "/dev/fd/3") || slices.Contains(args, "s3cret") {
		t.Errorf("args = %v", args)
	}
	for _, e := range f.Calls[0].Env {
		if e == "RESTIC_PASSWORD=s3cret" {
			t.Error("password in environment")
		}
	}
}

func TestWrongPassword(t *testing.T) {
	f := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		return execx.Result{ExitCode: 12}, &execx.ExitError{Cmd: "restic", Code: 12, Stderr: "Fatal: wrong password or no key found"}
	}}
	r := &Repo{Runner: f, Path: "/r", Password: []byte("x")}
	if _, err := r.ID(context.Background()); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("err = %v", err)
	}
}

const backupOutput = `{"message_type":"status","percent_done":0.5,"total_files":10,"files_done":5,"total_bytes":100,"bytes_done":50}
{"message_type":"error","error":{"message":"open /x/locked.pst: permission denied"},"during":"archival","item":"/x/locked.pst"}
{"message_type":"summary","files_new":3,"files_changed":2,"files_unmodified":5,"data_added":1000,"data_added_packed":400,"total_files_processed":10,"total_bytes_processed":100,"total_duration":1.5,"snapshot_id":"deadbeef"}
`

func TestBackupIncomplete(t *testing.T) {
	var statuses int
	f := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		return execx.Result{Stdout: []byte(backupOutput), ExitCode: 3}, &execx.ExitError{Cmd: "restic", Code: 3}
	}}
	r := &Repo{Runner: f, Path: "/r", Password: []byte("x")}
	sum, err := r.Backup(context.Background(), BackupOptions{
		Host: "pc", Tags: []string{"module=files"}, Dir: "/mnt/pc", Paths: []string{"x"},
		Excludes: []string{"*.tmp"}, IgnoreInode: true,
	}, func(Status) { statuses++ })
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Incomplete || sum.SnapshotID != "deadbeef" || sum.FilesNew != 3 || sum.DataAddedPacked != 400 {
		t.Errorf("summary = %+v", sum)
	}
	if len(sum.Warnings) != 1 || sum.Warnings[0] != "open /x/locked.pst: permission denied" {
		t.Errorf("warnings = %v", sum.Warnings)
	}
	if statuses != 1 {
		t.Errorf("statuses = %d", statuses)
	}
	c := f.Calls[0]
	if c.Dir != "/mnt/pc" {
		t.Errorf("dir = %s", c.Dir)
	}
	want := []string{"backup", "--json", "--host", "pc", "--group-by", "host,tags", "--tag", "module=files", "--exclude", "*.tmp", "--ignore-inode", "--", "x"}
	if !slices.Equal(c.Args[len(c.Args)-len(want):], want) {
		t.Errorf("args = %v", c.Args)
	}
}

func TestBackupFatal(t *testing.T) {
	f := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		return execx.Result{ExitCode: 1}, &execx.ExitError{Cmd: "restic", Code: 1, Stderr: "Fatal: unable to save snapshot"}
	}}
	r := &Repo{Runner: f, Path: "/r", Password: []byte("x")}
	if _, err := r.Backup(context.Background(), BackupOptions{Host: "h", Paths: []string{"/a"}}, nil); err == nil {
		t.Fatal("expected error")
	}
}

func TestForgetArgs(t *testing.T) {
	f := &execx.Fake{}
	r := &Repo{Runner: f, Path: "/r", Password: []byte("x")}
	if err := r.Forget(context.Background(), Policy{KeepMonthly: 12, KeepYearly: 5}); err != nil {
		t.Fatal(err)
	}
	args := f.Calls[0].Args
	want := []string{"forget", "--prune", "--group-by", "host,tags", "--keep-monthly", "12", "--keep-yearly", "5"}
	if !slices.Equal(args[len(args)-len(want):], want) {
		t.Errorf("args = %v", args)
	}
}

func TestBackupStdinFromCommand(t *testing.T) {
	f := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		return execx.Result{Stdout: []byte(`{"message_type":"summary","snapshot_id":"s"}` + "\n")}, nil
	}}
	r := &Repo{Runner: f, Path: "/r", Password: []byte("x")}
	_, err := r.Backup(context.Background(), BackupOptions{
		Host: "homeassistant", StdinFilename: "homeassistant.tar",
		StdinCommand: []string{"/usr/bin/ssh", "root@ha", "--", "cat /backup/a.tar"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	args := f.Calls[0].Args
	want := []string{"--stdin-from-command", "--stdin-filename", "homeassistant.tar", "--", "/usr/bin/ssh", "root@ha", "--", "cat /backup/a.tar"}
	if !slices.Equal(args[len(args)-len(want):], want) {
		t.Errorf("args = %v", args)
	}
}

// restic 0.17 writes per-file errors to stderr when --json is set.
func TestBackupErrorsOnStderr(t *testing.T) {
	stderr := `{"message_type":"error","error":{"message":"open /home/daniel/.config/app/lock: no such file or directory"},"during":"archival","item":"/home/daniel/.config/app/lock"}
Warning: at least one source file could not be read
`
	f := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		return execx.Result{Stdout: []byte(`{"message_type":"summary","snapshot_id":"s"}` + "\n"), Stderr: []byte(stderr), ExitCode: 3},
			&execx.ExitError{Cmd: "restic", Code: 3, Stderr: stderr}
	}}
	r := &Repo{Runner: f, Path: "/r", Password: []byte("x")}
	sum, err := r.Backup(context.Background(), BackupOptions{Host: "h", Paths: []string{"/home"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Incomplete || len(sum.Warnings) != 1 ||
		sum.Warnings[0] != "open /home/daniel/.config/app/lock: no such file or directory" {
		t.Errorf("summary = %+v", sum)
	}
}

func TestBackupKeepsAllWarnings(t *testing.T) {
	const n = 5000
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, `{"message_type":"error","error":{"message":"e%d"},"item":"/f%d"}`+"\n", i, i)
	}
	f := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		return execx.Result{Stdout: []byte(`{"message_type":"summary"}` + "\n"), Stderr: []byte(b.String())}, nil
	}}
	r := &Repo{Runner: f, Path: "/r", Password: []byte("x")}
	sum, _ := r.Backup(context.Background(), BackupOptions{Host: "h", Paths: []string{"/"}}, nil)
	if len(sum.Warnings) != n || sum.Warnings[n-1] != "/f4999: e4999" {
		t.Errorf("kept %d, last %q", len(sum.Warnings), sum.Warnings[len(sum.Warnings)-1])
	}
}
