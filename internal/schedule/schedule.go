// Package schedule decides when a backup is due, which disk to use, and when
// to send a reminder.
package schedule

import (
	"time"

	"dioskuri/internal/history"
)

// Due describes the next backup.
type Due struct {
	// Disk is the disk to use next; empty if none is enrolled.
	Disk string
	// LastSuccess is the newest successful run on any disk; zero if none.
	LastSuccess time.Time
	// At is when the next backup is due; zero means now.
	At time.Time
}

// Overdue reports whether the backup is due at now.
func (d Due) Overdue(now time.Time) bool { return d.Disk != "" && !now.Before(d.At) }

// Next computes the next backup from the enrolled disks and their newest
// successful runs. A never-used disk comes first, then the least recently used.
func Next(disks []history.Disk, lastSuccess map[string]time.Time, interval time.Duration) Due {
	var due Due
	for _, d := range disks {
		t := lastSuccess[d.Name]
		if t.After(due.LastSuccess) {
			due.LastSuccess = t
		}
		if due.Disk == "" || t.Before(lastSuccess[due.Disk]) {
			due.Disk = d.Name
		}
	}
	if !due.LastSuccess.IsZero() {
		due.At = due.LastSuccess.Add(interval)
	}
	return due
}

// ShouldRemind reports whether to mail a reminder: the backup is overdue and no
// reminder was sent since it became due, or the last one is older than repeat.
func ShouldRemind(due Due, lastReminder, now time.Time, repeat time.Duration) bool {
	if !due.Overdue(now) {
		return false
	}
	if lastReminder.IsZero() || lastReminder.Before(due.At) {
		return true
	}
	return !now.Before(lastReminder.Add(repeat))
}
