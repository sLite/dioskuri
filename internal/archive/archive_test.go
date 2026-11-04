package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var modTime = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

type entry struct {
	name, body string
	dir        bool
}

func writeZip(t *testing.T, path string, entries []entry) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		name := e.name
		if e.dir {
			name += "/"
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: modTime})
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(e.body))
	}
	zw.Close()
	os.WriteFile(path, buf.Bytes(), 0o600)
}

func tarGz(t *testing.T, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), ModTime: modTime, Typeflag: tar.TypeReg}
		if e.dir {
			h.Typeflag, h.Size = tar.TypeDir, 0
		}
		tw.WriteHeader(h)
		tw.Write([]byte(e.body))
	}
	tw.WriteHeader(&tar.Header{Name: "Takeout/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestExtractZipAndTarGzMerge(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "out")
	writeZip(t, filepath.Join(dir, "a-001.zip"), []entry{{name: "Takeout", dir: true}, {name: "Takeout/Mail/all.mbox", body: "mail"}})
	os.WriteFile(filepath.Join(dir, "a-002.tgz"), tarGz(t, []entry{{name: "Takeout/Photos/p.jpg", body: "jpeg"}}), 0o600)

	st, err := Extract(context.Background(), filepath.Join(dir, "a-001.zip"), dest)
	if err != nil || st.Files != 1 || st.Bytes != 4 {
		t.Fatalf("zip: %+v, %v", st, err)
	}
	st, err = Extract(context.Background(), filepath.Join(dir, "a-002.tgz"), dest)
	if err != nil || st.Files != 1 || len(st.Skipped) != 1 {
		t.Fatalf("tgz: %+v, %v", st, err)
	}
	if got := readFile(t, filepath.Join(dest, "Takeout/Mail/all.mbox")); got != "mail" {
		t.Errorf("mbox = %q", got)
	}
	fi, err := os.Lstat(filepath.Join(dest, "Takeout/Photos/p.jpg"))
	if err != nil || !fi.ModTime().Equal(modTime) {
		t.Errorf("photo: %v, %v", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "Takeout/link")); !os.IsNotExist(err) {
		t.Errorf("symlink was created: %v", err)
	}
}

func TestExtractConfinesEntries(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "out")
	writeZip(t, filepath.Join(dir, "evil.zip"), []entry{{name: "../../escape", body: "x"}, {name: "/abs", body: "y"}})
	if _, err := Extract(context.Background(), filepath.Join(dir, "evil.zip"), dest); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dest, "escape")) != "x" || readFile(t, filepath.Join(dest, "abs")) != "y" {
		t.Error("entries not placed inside dest")
	}
	if _, err := os.Stat(filepath.Join(dir, "..", "escape")); !os.IsNotExist(err) {
		t.Error("entry escaped dest")
	}
}

func TestExtractRefusesOverwrite(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "out")
	writeZip(t, filepath.Join(dir, "a.zip"), []entry{{name: "f", body: "1"}})
	writeZip(t, filepath.Join(dir, "b.zip"), []entry{{name: "f", body: "2"}})
	Extract(context.Background(), filepath.Join(dir, "a.zip"), dest)
	if _, err := Extract(context.Background(), filepath.Join(dir, "b.zip"), dest); !errors.Is(err, fs.ErrExist) {
		t.Errorf("err = %v", err)
	}
	if readFile(t, filepath.Join(dest, "f")) != "1" {
		t.Error("file overwritten")
	}
}

func TestExtractDetectsDamage(t *testing.T) {
	dir := t.TempDir()
	data := tarGz(t, []entry{{name: "f", body: strings.Repeat("data", 1000)}})
	os.WriteFile(filepath.Join(dir, "truncated.tgz"), data[:len(data)-10], 0o600)
	if _, err := Extract(context.Background(), filepath.Join(dir, "truncated.tgz"), filepath.Join(dir, "o1")); err == nil {
		t.Error("truncated tgz accepted")
	}
	// Flip a byte in the gzip trailer's CRC.
	bad := bytes.Clone(data)
	bad[len(bad)-8] ^= 0xff
	os.WriteFile(filepath.Join(dir, "badcrc.tgz"), bad, 0o600)
	if _, err := Extract(context.Background(), filepath.Join(dir, "badcrc.tgz"), filepath.Join(dir, "o2")); err == nil {
		t.Error("tgz with bad checksum accepted")
	}
	if _, err := Extract(context.Background(), filepath.Join(dir, "x.rar"), filepath.Join(dir, "o3")); err == nil {
		t.Error("unsupported format accepted")
	}
}

func TestExtractStopsWhenCancelled(t *testing.T) {
	dir := t.TempDir()
	writeZip(t, filepath.Join(dir, "a.zip"), []entry{{name: "f", body: "1"}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Extract(ctx, filepath.Join(dir, "a.zip"), filepath.Join(dir, "out")); err == nil {
		t.Error("cancelled extraction succeeded")
	}
}
