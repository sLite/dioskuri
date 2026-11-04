package rclone

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"dioskuri/internal/execx"
)

func TestCommands(t *testing.T) {
	r := Remote{Config: "/c/rclone.conf", Name: "gdrive-daniel", Folder: "Takeout"}
	f := &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		if c.Args[2] == "lsjson" {
			return execx.Result{Stdout: []byte(`[{"Path":"a.zip","Name":"a.zip","Size":5,"ModTime":"2026-11-01T12:00:00.123Z","ID":"x","MimeType":"application/zip","IsDir":false}]`)}, nil
		}
		return execx.Result{}, nil
	}}
	entries, err := List(context.Background(), f, r)
	want := Entry{Path: "a.zip", Size: 5, ModTime: time.Date(2026, 11, 1, 12, 0, 0, 123e6, time.UTC), ID: "x", MimeType: "application/zip"}
	if err != nil || len(entries) != 1 || !entries[0].Same(want) {
		t.Fatalf("entries = %+v, %v", entries, err)
	}
	mp := filepath.Join(t.TempDir(), "mnt")
	if err := Mount(context.Background(), f, r, mp); err != nil {
		t.Fatal(err)
	}
	if err := Delete(context.Background(), f, r, "a.zip"); err != nil {
		t.Fatal(err)
	}
	cmds := f.Commands()
	for i, w := range []string{
		"/usr/bin/rclone --config /c/rclone.conf lsjson --recursive --files-only -- gdrive-daniel:Takeout",
		"/usr/bin/rclone --config /c/rclone.conf mount --read-only --vfs-cache-mode off --daemon --daemon-wait 1m -- gdrive-daniel:Takeout " + mp,
		"/usr/bin/rclone --config /c/rclone.conf deletefile --drive-use-trash=false -- gdrive-daniel:Takeout/a.zip",
	} {
		if cmds[i] != w {
			t.Errorf("command %d = %s\nwant %s", i, cmds[i], w)
		}
	}
	if got := (Remote{Name: "gdrive-daniel"}).Spec(); got != "gdrive-daniel:" {
		t.Errorf("root spec = %s", got)
	}
}
