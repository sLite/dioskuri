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
// The backup is due at the start of dueDay in the month after the newest
// success, so a late backup does not shift later due dates.
func Next(disks []history.Disk, lastSuccess map[string]time.Time, dueDay int) Due {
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
		due.At = dueInMonthAfter(due.LastSuccess, dueDay)
	}
	return due
}

func dueInMonthAfter(t time.Time, dueDay int) time.Time {
	y, m, _ := t.Date()
	return time.Date(y, m+1, dueDay, 0, 0, 0, 0, t.Location())
}

// Recurrence is a yearly date, or a monthly day when Month is 0.
type Recurrence struct {
	Month time.Month
	Day   int
}

// catchUp is how long after an occurrence a reminder is still sent, for
// example when the server was off that day.
const catchUp = 7 * 24 * time.Hour

// Latest returns the newest occurrence at or before now, at the start of the
// day in now's location.
func (r Recurrence) Latest(now time.Time) time.Time {
	y, m, _ := now.Date()
	if r.Month != 0 {
		m = r.Month
	}
	at := time.Date(y, m, r.Day, 0, 0, 0, 0, now.Location())
	if !at.After(now) {
		return at
	}
	if r.Month != 0 {
		return at.AddDate(-1, 0, 0)
	}
	return at.AddDate(0, -1, 0)
}

// Pending reports whether the newest occurrence still needs a reminder: none
// was sent since, and it is recent enough that a newly added reminder does not
// mail about a date long past.
func (r Recurrence) Pending(lastSent, now time.Time) bool {
	at := r.Latest(now)
	return lastSent.Before(at) && now.Sub(at) < catchUp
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
