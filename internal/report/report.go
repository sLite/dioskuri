// Package report formats run reports and reminders as plain text.
package report

import (
	"fmt"
	"strings"
	"time"

	"dioskuri/internal/history"
	"dioskuri/internal/schedule"
)

// DiskSpace is the backup disk's usage at the end of a run.
type DiskSpace struct {
	Size int64
	Free int64
}

// RunSubject is the mail subject for a finished run.
func RunSubject(r history.Run) string {
	return fmt.Sprintf("Dioskuri: backup %s on %s (run %d)", strings.ToUpper(string(r.Status)), r.Disk, r.ID)
}

// Run formats a finished run.
func Run(r history.Run, space DiskSpace, next schedule.Due, baseURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Backup run %d on disk %s: %s\n\n", r.ID, r.Disk, strings.ToUpper(string(r.Status)))
	fmt.Fprintf(&b, "Started:  %s\n", r.StartedAt.Format(time.DateTime))
	fmt.Fprintf(&b, "Finished: %s (%s)\n", r.FinishedAt.Format(time.DateTime), Duration(r.FinishedAt.Sub(r.StartedAt)))
	fmt.Fprintf(&b, "Added:    %s\n", Bytes(r.BytesAdded))
	if r.Error != "" {
		fmt.Fprintf(&b, "Error:    %s\n", r.Error)
	}
	b.WriteString("\nModules:\n")
	for _, m := range r.Results {
		fmt.Fprintf(&b, "  [%s] %s (%s), %s, %d new and %d changed files, %s read at %s, %s added\n",
			m.Status, m.Module, m.Type, Duration(m.FinishedAt.Sub(m.StartedAt)), m.FilesNew, m.FilesChanged,
			Bytes(m.BytesProcessed), Speed(m.BytesProcessed, m.BackupSeconds), Bytes(m.BytesAdded))
		if m.Error != "" {
			fmt.Fprintf(&b, "      error: %s\n", m.Error)
		}
		for i, w := range m.Warnings {
			if i == 10 {
				fmt.Fprintf(&b, "      ... %d more warnings\n", len(m.Warnings)-10)
				break
			}
			fmt.Fprintf(&b, "      warning: %s\n", w)
		}
	}
	missing := notRun(r)
	if len(missing) > 0 {
		fmt.Fprintf(&b, "  not run: %s\n", strings.Join(missing, ", "))
	}
	if snaps := snapshotLines(r); len(snaps) > 0 {
		b.WriteString("\nSnapshots (restic host, tags module=<type> name=<module>):\n")
		for _, l := range snaps {
			b.WriteString(l)
		}
	}
	check := string(r.CheckStatus)
	if check == "" {
		check = "not run"
	}
	fmt.Fprintf(&b, "\nRepository check: %s\n", check)
	if r.CheckStatus == history.Failed && r.CheckOutput != "" {
		fmt.Fprintf(&b, "%s\n", indent(r.CheckOutput))
	}
	if r.RepoSize > 0 {
		fmt.Fprintf(&b, "Repository: %s stored (%s uncompressed), prune freed %s\n", Bytes(r.RepoSize), Bytes(r.RepoUncompressed), Bytes(r.PruneFreed))
	}
	if space.Size > 0 {
		fmt.Fprintf(&b, "Disk %s: %s used, %s free of %s\n", r.Disk, Bytes(space.Size-space.Free), Bytes(space.Free), Bytes(space.Size))
	}
	if next.Disk != "" {
		when := "now"
		if next.At.After(r.FinishedAt) {
			when = next.At.Format(time.DateOnly)
		}
		fmt.Fprintf(&b, "\nNext backup: disk %s, due %s.\n", next.Disk, when)
	}
	if baseURL != "" {
		fmt.Fprintf(&b, "Details: %s/runs/%d\n", strings.TrimRight(baseURL, "/"), r.ID)
	}
	return b.String()
}

func snapshotLines(r history.Run) []string {
	var out []string
	for _, m := range r.Results {
		for _, id := range m.Snapshots {
			out = append(out, fmt.Sprintf("  %-16s host=%-14s %s\n", m.Module, m.SnapshotHost, id))
		}
	}
	return out
}

func notRun(r history.Run) []string {
	done := map[string]bool{}
	for _, m := range r.Results {
		done[m.Module] = true
	}
	var out []string
	for _, m := range r.Modules {
		if !done[m] {
			out = append(out, m)
		}
	}
	return out
}

// Reminder formats the "plug in a disk" mail.
func Reminder(due schedule.Due, now time.Time, baseURL string) (subject, body string) {
	subject = fmt.Sprintf("Dioskuri: time to swap, plug in %s", due.Disk)
	var b strings.Builder
	if due.LastSuccess.IsZero() {
		b.WriteString("No successful backup has run yet.\n")
	} else {
		fmt.Fprintf(&b, "The last successful backup ran %d days ago (%s).\n", int(now.Sub(due.LastSuccess).Hours()/24), due.LastSuccess.Format(time.DateOnly))
	}
	fmt.Fprintf(&b, "Plug in disk %s and start the backup", due.Disk)
	if baseURL != "" {
		fmt.Fprintf(&b, " at %s", baseURL)
	}
	b.WriteString(".\n")
	return subject, b.String()
}

// Custom formats a configured reminder mail.
func Custom(subject, body string) (string, string) {
	if body == "" {
		body = subject
	}
	return "Dioskuri reminder: " + subject, strings.TrimRight(body, "\n") + "\n"
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n  ")
}

// Bytes formats a byte count with binary units.
func Bytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// Speed formats a transfer rate, or "–" if it is unknown.
func Speed(bytes int64, seconds float64) string {
	if bytes <= 0 || seconds <= 0 {
		return "–"
	}
	return Bytes(int64(float64(bytes)/seconds)) + "/s"
}

// Duration formats d rounded to seconds.
func Duration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return d.Round(time.Second).String()
}
