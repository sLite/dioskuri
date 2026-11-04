// Package archive extracts .zip and .tar.gz archives into a directory,
// verifying their checksums.
package archive

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Format is a supported archive format.
type Format string

const (
	Zip   Format = "zip"
	TarGz Format = "tar.gz"
)

// FormatOf returns the format of a file name and whether it is supported.
func FormatOf(name string) (Format, bool) {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return Zip, true
	case strings.HasSuffix(lower, ".tgz"), strings.HasSuffix(lower, ".tar.gz"):
		return TarGz, true
	}
	return "", false
}

// Stats describes an extraction.
type Stats struct {
	Files int
	Bytes int64
	// Skipped lists entries that are neither regular files nor directories,
	// such as symlinks.
	Skipped []string
}

// Extract unpacks src into dest. Entries are confined to dest; existing files
// are not overwritten, so parts of one export that overlap fail instead of
// silently replacing data. A checksum mismatch or truncated archive is an error.
func Extract(ctx context.Context, src, dest string) (Stats, error) {
	format, ok := FormatOf(src)
	if !ok {
		return Stats{}, fmt.Errorf("%s: unsupported archive format", src)
	}
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return Stats{}, err
	}
	if format == Zip {
		return extractZip(ctx, src, dest)
	}
	return extractTarGz(ctx, src, dest)
}

func extractZip(ctx context.Context, src, dest string) (Stats, error) {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return Stats{}, fmt.Errorf("%s: %w", src, err)
	}
	defer zr.Close()
	var st Stats
	for _, f := range zr.File {
		mode := f.Mode()
		switch {
		case mode.IsDir():
			if err := makeDir(dest, f.Name); err != nil {
				return st, err
			}
		case mode.IsRegular():
			rc, err := f.Open()
			if err != nil {
				return st, fmt.Errorf("%s: %s: %w", src, f.Name, err)
			}
			n, err := writeFile(ctx, dest, f.Name, rc, f.Modified)
			rc.Close()
			if err != nil {
				return st, fmt.Errorf("%s: %s: %w", src, f.Name, err)
			}
			st.Files++
			st.Bytes += n
		default:
			st.Skipped = append(st.Skipped, f.Name)
		}
	}
	return st, nil
}

func extractTarGz(ctx context.Context, src, dest string) (Stats, error) {
	file, err := os.Open(src)
	if err != nil {
		return Stats{}, err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return Stats{}, fmt.Errorf("%s: %w", src, err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var st Stats
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return st, fmt.Errorf("%s: %w", src, err)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := makeDir(dest, h.Name); err != nil {
				return st, err
			}
		case tar.TypeReg:
			n, err := writeFile(ctx, dest, h.Name, tr, h.ModTime)
			if err != nil {
				return st, fmt.Errorf("%s: %s: %w", src, h.Name, err)
			}
			st.Files++
			st.Bytes += n
		default:
			st.Skipped = append(st.Skipped, h.Name)
		}
	}
	// The tar end marker comes before the gzip trailer; read to the end so
	// gzip verifies its checksum and length.
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return st, fmt.Errorf("%s: %w", src, err)
	}
	return st, nil
}

// target maps an archive entry name to a path inside dest. Cleaning against
// "/" drops leading "..", so the result cannot leave dest.
func target(dest, name string) string {
	return filepath.Join(dest, filepath.FromSlash(path.Clean("/"+name)))
}

func makeDir(dest, name string) error {
	return os.MkdirAll(target(dest, name), 0o700)
}

func writeFile(ctx context.Context, dest, name string, r io.Reader, modTime time.Time) (int64, error) {
	p := target(dest, name)
	if p == filepath.Clean(dest) {
		return 0, errors.New("entry has no file name")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, ctxReader{ctx, r})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, err
	}
	if !modTime.IsZero() {
		if err := os.Chtimes(p, modTime, modTime); err != nil {
			return n, err
		}
	}
	return n, nil
}

// ctxReader stops a long copy when the run is cancelled.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
