package web

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"dioskuri/internal/history"
)

// snapshot is the part of restic's snapshot JSON the disk page shows.
type snapshot struct {
	ID       string    `json:"id"`
	ShortID  string    `json:"short_id"`
	Time     time.Time `json:"time"`
	Hostname string    `json:"hostname"`
	Tags     []string  `json:"tags"`
	Paths    []string  `json:"paths"`
	Summary  *struct {
		TotalFilesProcessed int64 `json:"total_files_processed"`
		TotalBytesProcessed int64 `json:"total_bytes_processed"`
		DataAddedPacked     int64 `json:"data_added_packed"`
	} `json:"summary"`
}

// tag returns the value of a key=value tag, or "".
func (s snapshot) tag(key string) string {
	for _, t := range s.Tags {
		if v, ok := strings.CutPrefix(t, key+"="); ok {
			return v
		}
	}
	return ""
}

// series is one module's snapshots on a disk, newest first.
type series struct {
	Host      string
	Module    string
	Name      string
	Snapshots []snapshot
}

func (s series) Latest() snapshot { return s.Snapshots[0] }

// repoStats is restic's raw-data statistics.
type repoStats struct {
	TotalSize             int64   `json:"total_size"`
	TotalUncompressedSize int64   `json:"total_uncompressed_size"`
	CompressionRatio      float64 `json:"compression_ratio"`
	TotalBlobCount        int64   `json:"total_blob_count"`
	SnapshotsCount        int64   `json:"snapshots_count"`
}

// diskView is a recorded repository state prepared for the disk page.
type diskView struct {
	Name    string
	State   history.RepoState
	Stats   repoStats
	Series  []series
	Missing bool
	Error   string
}

// buildDiskView groups the snapshots by series (host and tags), the same
// grouping Dioskuri uses for parent snapshots and retention.
func buildDiskView(name string, st history.RepoState) diskView {
	v := diskView{Name: name, State: st}
	if err := json.Unmarshal([]byte(st.Stats), &v.Stats); err != nil {
		v.Error = "stats: " + err.Error()
	}
	var snaps []snapshot
	if err := json.Unmarshal([]byte(st.Snapshots), &snaps); err != nil {
		v.Error = "snapshots: " + err.Error()
		return v
	}
	groups := map[string]*series{}
	for _, s := range snaps {
		tags := slices.Clone(s.Tags)
		slices.Sort(tags)
		key := s.Hostname + "\x00" + strings.Join(tags, ",")
		g, ok := groups[key]
		if !ok {
			g = &series{Host: s.Hostname, Module: s.tag("module"), Name: s.tag("name")}
			if g.Name == "" {
				g.Name = strings.Join(s.Tags, ",")
			}
			groups[key] = g
		}
		g.Snapshots = append(g.Snapshots, s)
	}
	for _, g := range groups {
		slices.SortFunc(g.Snapshots, func(a, b snapshot) int { return b.Time.Compare(a.Time) })
		v.Series = append(v.Series, *g)
	}
	slices.SortFunc(v.Series, func(a, b series) int {
		return cmp.Or(cmp.Compare(a.Host, b.Host), cmp.Compare(a.Name, b.Name))
	})
	return v
}
