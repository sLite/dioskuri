package modules

import (
	"archive/zip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dioskuri/internal/config"
	"dioskuri/internal/execx"
	"dioskuri/internal/paths"
	"dioskuri/internal/rclone"
)

var driveTime = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

// fakeDrive answers rclone commands from a listing that tests can change
// between Prepare and Cleanup.
type fakeDrive struct {
	t       *testing.T
	listing []rclone.Entry
	deleted []string
	mounts  int
}

func (d *fakeDrive) runner() *execx.Fake {
	return &execx.Fake{Handler: func(c execx.Cmd) (execx.Result, error) {
		if c.Path != paths.Rclone {
			return execx.Result{}, nil
		}
		if c.Args[0] != "--config" || c.Args[1] != "/creds/rclone.conf" {
			d.t.Errorf("rclone without config: %v", c.Args)
		}
		switch c.Args[2] {
		case "lsjson":
			out, _ := json.Marshal(d.listing)
			return execx.Result{Stdout: out}, nil
		case "mount":
			d.mounts++
		case "deletefile":
			if !slices.Contains(c.Args, "--drive-use-trash=false") {
				d.t.Errorf("delete through the trash: %v", c.Args)
			}
			d.deleted = append(d.deleted, c.Args[len(c.Args)-1])
		default:
			d.t.Errorf("unexpected rclone command: %v", c.Args)
		}
		return execx.Result{}, nil
	}}
}

func newGDrive(takeout bool) *GDrive {
	return &GDrive{cfg: config.GDrive{Name: "takeout-daniel", Remote: "gdrive-daniel", Folder: "Takeout", TakeoutFolder: takeout},
		rcloneConfig: "/creds/rclone.conf"}
}

// putZip writes a zip into the fake mount and returns its listing entry.
func putZip(t *testing.T, mount, name string, files map[string]string) rclone.Entry {
	t.Helper()
	os.MkdirAll(mount, 0o700)
	f, err := os.Create(filepath.Join(mount, name))
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for n, body := range files {
		w, _ := zw.Create(n)
		w.Write([]byte(body))
	}
	zw.Close()
	fi, _ := f.Stat()
	f.Close()
	return rclone.Entry{Path: name, Size: fi.Size(), ModTime: driveTime, ID: "id-" + name}
}

func TestGDriveExtractsTakeoutAndDeletes(t *testing.T) {
	d := &fakeDrive{t: t}
	env, warnings := testEnv(t, d.runner())
	mount := filepath.Join(env.SourceDir, "takeout-daniel")
	p1 := putZip(t, mount, "takeout-20261101T120000Z-001.zip", map[string]string{"Takeout/Mail/all.mbox": "mail"})
	p2 := putZip(t, mount, "takeout-20261101T120000Z-002.zip", map[string]string{"Takeout/Photos/p.jpg": "jpeg"})
	d.listing = []rclone.Entry{p2, p1, {Path: "notes.txt", Size: 3, ModTime: driveTime, ID: "n"}}

	g := newGDrive(true)
	sources, err := g.Prepare(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(env.StageDir, "takeout-daniel")
	s := sources[0]
	if s.Host != "gdrive-daniel" || s.Dir != stage || !slices.Equal(s.Paths, []string{"."}) || !s.IgnoreInode ||
		!slices.Equal(s.Tags, []string{"module=gdrive", "name=takeout-daniel"}) {
		t.Errorf("source = %+v", s)
	}
	for _, f := range []string{"Takeout/Mail/all.mbox", "Takeout/Photos/p.jpg"} {
		if _, err := os.Stat(filepath.Join(stage, "takeout-20261101T120000Z", f)); err != nil {
			t.Errorf("%s not extracted: %v", f, err)
		}
	}
	if len(*warnings) != 1 || !strings.Contains((*warnings)[0], "skipping notes.txt") {
		t.Errorf("warnings = %v", *warnings)
	}

	if err := g.Cleanup(context.Background(), env, true); err != nil {
		t.Fatal(err)
	}
	want := []string{"gdrive-daniel:Takeout/takeout-20261101T120000Z-001.zip", "gdrive-daniel:Takeout/takeout-20261101T120000Z-002.zip"}
	if !slices.Equal(d.deleted, want) {
		t.Errorf("deleted = %v", d.deleted)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Errorf("stage not removed: %v", err)
	}
}

func TestGDriveKeepsFilesUnlessSafe(t *testing.T) {
	d := &fakeDrive{t: t}
	env, warnings := testEnv(t, d.runner())
	mount := filepath.Join(env.SourceDir, "takeout-daniel")
	a := putZip(t, mount, "a.zip", map[string]string{"a": "1"})
	b := putZip(t, mount, "b.zip", map[string]string{"b": "2"})
	d.listing = []rclone.Entry{a, b}

	g := newGDrive(true)
	if _, err := g.Prepare(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	// a was replaced during the backup; b is unchanged.
	changed := a
	changed.ModTime = driveTime.Add(time.Hour)
	d.listing = []rclone.Entry{changed, b}
	g.Cleanup(context.Background(), env, true)
	if !slices.Equal(d.deleted, []string{"gdrive-daniel:Takeout/b.zip"}) {
		t.Errorf("deleted = %v", d.deleted)
	}
	if len(*warnings) != 1 || !strings.Contains((*warnings)[0], "a.zip changed") {
		t.Errorf("warnings = %v", *warnings)
	}

	d.deleted = nil
	g = newGDrive(true)
	g.Prepare(context.Background(), env)
	g.Cleanup(context.Background(), env, false)
	if len(d.deleted) != 0 {
		t.Errorf("deleted after incomplete backup: %v", d.deleted)
	}
}

func TestGDriveTakeoutSkipsDuplicateArchives(t *testing.T) {
	d := &fakeDrive{t: t}
	env, warnings := testEnv(t, d.runner())
	mount := filepath.Join(env.SourceDir, "takeout-daniel")
	a := putZip(t, mount, "a.zip", map[string]string{"a": "1"})
	b := putZip(t, mount, "b.zip", map[string]string{"b": "2"})
	twin := b
	twin.ID = "other"
	d.listing = []rclone.Entry{a, b, twin}
	g := newGDrive(true)
	if _, err := g.Prepare(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(env.StageDir, "takeout-daniel", "b", "b")); !os.IsNotExist(err) {
		t.Errorf("duplicate archive extracted: %v", err)
	}
	if len(*warnings) != 1 || !strings.Contains((*warnings)[0], "2 files on Drive are named b.zip; skipped and not deleted") {
		t.Errorf("warnings = %v", *warnings)
	}
	g.Cleanup(context.Background(), env, true)
	if !slices.Equal(d.deleted, []string{"gdrive-daniel:Takeout/a.zip"}) {
		t.Errorf("deleted = %v", d.deleted)
	}
}

func TestGDrivePlainMount(t *testing.T) {
	d := &fakeDrive{t: t, listing: []rclone.Entry{
		{Path: "docs/report.pdf", Size: 10, ModTime: driveTime, ID: "r"},
		{Path: "takeout-1.zip", Size: 10, ModTime: driveTime, ID: "t"},
		{Path: "dup.txt", Size: 1, ModTime: driveTime, ID: "d1"},
		{Path: "dup.txt", Size: 2, ModTime: driveTime, ID: "d2"},
	}}
	env, warnings := testEnv(t, d.runner())
	g := newGDrive(false)
	sources, err := g.Prepare(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if mount := filepath.Join(env.SourceDir, "takeout-daniel"); sources[0].Dir != mount || d.mounts != 1 {
		t.Errorf("source = %+v, mounts = %d", sources[0], d.mounts)
	}
	if len(*warnings) != 1 || !strings.Contains((*warnings)[0], "2 files on Drive are named dup.txt") {
		t.Errorf("warnings = %v", *warnings)
	}
	if err := g.Cleanup(context.Background(), env, true); err != nil || len(d.deleted) != 0 {
		t.Errorf("cleanup: %v, deleted %v", err, d.deleted)
	}
	if _, err := os.Stat(filepath.Join(env.StageDir, "takeout-daniel")); !os.IsNotExist(err) {
		t.Errorf("plain folder extracted: %v", err)
	}
}

func TestGDriveEmptyFolder(t *testing.T) {
	d := &fakeDrive{t: t}
	env, warnings := testEnv(t, d.runner())
	g := newGDrive(true)
	sources, err := g.Prepare(context.Background(), env)
	if err != nil || len(sources) != 0 || d.mounts != 0 {
		t.Fatalf("sources = %v, err = %v, mounts = %d", sources, err, d.mounts)
	}
	if len(*warnings) != 1 || !strings.Contains((*warnings)[0], "nothing to back up") {
		t.Errorf("warnings = %v", *warnings)
	}
	if err := g.Cleanup(context.Background(), env, true); err != nil || len(d.deleted) != 0 {
		t.Errorf("cleanup: %v, deleted %v", err, d.deleted)
	}
}

func TestExportDir(t *testing.T) {
	for in, want := range map[string]string{
		"takeout-20261101T120000Z-001.zip":    "takeout-20261101T120000Z",
		"sub/takeout-20261101T120000Z-12.TGZ": "takeout-20261101T120000Z",
		// Product groups, as in real exports from 2026-11-04.
		"takeout-20261104T132533Z-1-001.tgz": "takeout-20261104T132533Z",
		"takeout-20261104T132533Z-3-002.tgz": "takeout-20261104T132533Z",
		"photos.tar.gz":                      "photos",
		"2026.zip":                           "2026",
	} {
		if got := exportDir(in); got != want {
			t.Errorf("exportDir(%q) = %q, want %q", in, got, want)
		}
	}
}
