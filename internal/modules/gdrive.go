package modules

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"dioskuri/internal/archive"
	"dioskuri/internal/config"
	"dioskuri/internal/mounts"
	"dioskuri/internal/rclone"
	"dioskuri/internal/report"
)

// GDrive backs up a Google Drive folder through a read-only rclone mount. A
// Takeout folder is handled differently: its archives are extracted into the
// stage directory and backed up as one tree, then deleted permanently if the
// snapshot is complete and they are unchanged since they were listed. They are
// not trashed: Takeout exports the Drive trash, so the next export would
// contain this one.
type GDrive struct {
	cfg          config.GDrive
	rcloneConfig string
	remote       rclone.Remote
	mountpoint   string
	stage        string
	// archives are the Takeout archives this run extracted.
	archives []rclone.Entry
}

func (g *GDrive) Name() string { return g.cfg.Name }
func (g *GDrive) Type() string { return "gdrive" }

func (g *GDrive) Prepare(ctx context.Context, env *Env) ([]Source, error) {
	g.remote = rclone.Remote{Config: g.rcloneConfig, Name: g.cfg.Remote, Folder: strings.Trim(g.cfg.Folder, "/")}
	env.Logf("%s: listing %s", g.cfg.Name, g.remote.Spec())
	entries, err := rclone.List(ctx, env.Runner, g.remote)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", g.remote.Spec(), err)
	}
	var archives []rclone.Entry
	if g.cfg.TakeoutFolder {
		archives = g.selectArchives(env, entries)
	} else {
		warnDuplicates(env, entries)
	}
	if len(entries) == 0 || (g.cfg.TakeoutFolder && len(archives) == 0) {
		// An empty snapshot would become the newest of the series and could
		// push a real one out of retention.
		env.Warn(fmt.Sprintf("nothing to back up in %s", g.remote.Spec()))
		return nil, nil
	}

	g.mountpoint = filepath.Join(env.SourceDir, g.cfg.Name)
	env.Logf("%s: mounting %s read-only", g.cfg.Name, g.remote.Spec())
	if err := rclone.Mount(ctx, env.Runner, g.remote, g.mountpoint); err != nil {
		return nil, fmt.Errorf("rclone mount %s: %w", g.remote.Spec(), err)
	}
	src := Source{Host: g.cfg.Remote, Tags: Tags(g), Dir: g.mountpoint, Paths: []string{"."}, IgnoreInode: true}
	if g.cfg.TakeoutFolder {
		if err := g.extract(ctx, env, archives); err != nil {
			return nil, err
		}
		g.archives = archives
		src.Dir = g.stage
	}
	return []Source{src}, nil
}

// duplicates counts the paths that several Drive files share. Drive allows
// that; the mount shows only one of them and rclone cannot address them apart.
func duplicates(entries []rclone.Entry) map[string]int {
	count := map[string]int{}
	for _, e := range entries {
		count[e.Path]++
	}
	for p, n := range count {
		if n < 2 {
			delete(count, p)
		}
	}
	return count
}

func warnDuplicates(env *Env, entries []rclone.Entry) {
	for p, n := range duplicates(entries) {
		env.Warn(fmt.Sprintf("%d files on Drive are named %s; only one is backed up (rclone dedupe can rename them)", n, p))
	}
}

// selectArchives returns the Takeout archives to extract, sorted by path.
// Other files and archives sharing a name are skipped with a warning.
func (g *GDrive) selectArchives(env *Env, entries []rclone.Entry) []rclone.Entry {
	dups := duplicates(entries)
	for p, n := range dups {
		env.Warn(fmt.Sprintf("%d files on Drive are named %s; skipped and not deleted (rclone dedupe can rename them)", n, p))
	}
	var out []rclone.Entry
	for _, e := range entries {
		if dups[e.Path] > 0 {
			continue
		}
		if _, ok := archive.FormatOf(e.Path); !ok {
			env.Warn(fmt.Sprintf("skipping %s: not a .zip or .tgz archive", e.Path))
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// extract unpacks every archive into its own directory in the stage, named
// after the export, so the parts of one export merge and different exports
// stay apart.
func (g *GDrive) extract(ctx context.Context, env *Env, archives []rclone.Entry) error {
	g.stage = filepath.Join(env.StageDir, g.cfg.Name)
	if err := os.RemoveAll(g.stage); err != nil {
		return err
	}
	for i, a := range archives {
		env.Logf("%s: extracting %s (%d/%d, %s)", g.cfg.Name, a.Path, i+1, len(archives), report.Bytes(a.Size))
		dest := filepath.Join(g.stage, exportDir(a.Path))
		st, err := archive.Extract(ctx, filepath.Join(g.mountpoint, filepath.FromSlash(a.Path)), dest)
		if err != nil {
			return fmt.Errorf("extract %s: %w", a.Path, err)
		}
		env.Logf("%s: %s: %d files, %s", g.cfg.Name, a.Path, st.Files, report.Bytes(st.Bytes))
		for _, s := range st.Skipped {
			env.Warn(fmt.Sprintf("%s: skipped %s: not a regular file", a.Path, s))
		}
	}
	return nil
}

// Google names parts "-<part>" or, when it splits an export into product
// groups, "-<group>-<part>".
var partSuffixRe = regexp.MustCompile(`(-[0-9]+)+$`)

// exportDir names the directory of an archive: its base name without the
// extension and the group and part numbers, so
// "takeout-20261101T120000Z-001.zip" and "-3-002.zip" share
// "takeout-20261101T120000Z". Extraction never overwrites, so groups with
// overlapping paths would fail the module instead of mixing.
func exportDir(name string) string {
	base := path.Base(name)
	lower := strings.ToLower(base)
	for _, ext := range []string{".tar.gz", ".tgz", ".zip"} {
		if strings.HasSuffix(lower, ext) {
			base = base[:len(base)-len(ext)]
			break
		}
	}
	if trimmed := partSuffixRe.ReplaceAllString(base, ""); trimmed != "" {
		base = trimmed
	}
	return base
}

// Cleanup deletes the extracted archives from Drive if the backup is complete,
// then unmounts and removes the extracted files. Delete failures are warnings:
// the data is safe in the repository and the archives stay on Drive.
func (g *GDrive) Cleanup(ctx context.Context, env *Env, backedUp bool) error {
	if len(g.archives) > 0 {
		if backedUp {
			g.deleteArchives(ctx, env)
		} else {
			env.Logf("%s: keeping files on Drive because the backup is not complete", g.cfg.Name)
		}
	}
	var errs []error
	if g.mountpoint != "" {
		if err := mounts.Unmount(ctx, env.Runner, g.mountpoint); err != nil {
			errs = append(errs, fmt.Errorf("unmount %s: %w", g.mountpoint, err))
		}
	}
	if g.stage != "" {
		if err := os.RemoveAll(g.stage); err != nil {
			errs = append(errs, fmt.Errorf("remove extracted files: %w", err))
		}
	}
	return errors.Join(errs...)
}

// deleteArchives deletes the extracted archives from Drive, skipping any that
// changed or gained a namesake since they were listed.
func (g *GDrive) deleteArchives(ctx context.Context, env *Env) {
	current, err := rclone.List(ctx, env.Runner, g.remote)
	if err != nil {
		env.Warn(fmt.Sprintf("could not list %s to delete backed-up archives: %v", g.remote.Spec(), err))
		return
	}
	byPath := map[string][]rclone.Entry{}
	for _, c := range current {
		byPath[c.Path] = append(byPath[c.Path], c)
	}
	for _, s := range g.archives {
		now := byPath[s.Path]
		switch {
		case len(now) == 0:
			env.Logf("%s: %s is already gone from Drive", g.cfg.Name, s.Path)
		case len(now) > 1 || !now[0].Same(s):
			env.Warn(fmt.Sprintf("%s changed on Drive during the backup; not deleted", s.Path))
		default:
			if err := rclone.Delete(ctx, env.Runner, g.remote, s.Path); err != nil {
				env.Warn(fmt.Sprintf("could not delete %s: %v", s.Path, err))
				continue
			}
			env.Logf("%s: deleted %s from Drive", g.cfg.Name, s.Path)
		}
	}
}
