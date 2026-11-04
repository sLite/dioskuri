package schedule

import (
	"testing"
	"time"

	"dioskuri/internal/history"
)

var (
	disks = []history.Disk{{Name: "castor"}, {Name: "pollux"}}
	day   = 24 * time.Hour
	jan1  = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	feb15 = time.Date(2027, 2, 15, 0, 0, 0, 0, time.UTC)
)

func TestNextPrefersNeverUsedThenOldest(t *testing.T) {
	if d := Next(disks, nil, 15); d.Disk != "castor" || !d.At.IsZero() {
		t.Errorf("no runs: %+v", d)
	}
	d := Next(disks, map[string]time.Time{"castor": jan1}, 15)
	if d.Disk != "pollux" || !d.At.Equal(feb15) {
		t.Errorf("castor used: %+v", d)
	}
	d = Next(disks, map[string]time.Time{"castor": jan1, "pollux": feb15}, 15)
	if d.Disk != "castor" || !d.LastSuccess.Equal(feb15) {
		t.Errorf("both used: %+v", d)
	}
	if d := Next(nil, nil, 15); d.Disk != "" || d.Overdue(jan1) {
		t.Errorf("no disks: %+v", d)
	}
}

func TestNextKeepsDueDayWhenLate(t *testing.T) {
	cases := []struct {
		name string
		last time.Time
		want time.Time
	}{
		{"early in the month", time.Date(2027, 1, 3, 9, 0, 0, 0, time.UTC), feb15},
		{"late, same month", time.Date(2027, 1, 20, 9, 0, 0, 0, time.UTC), feb15},
		{"last day of the month", time.Date(2027, 1, 31, 23, 0, 0, 0, time.UTC), feb15},
		{"across the year", time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		if d := Next(disks, map[string]time.Time{"castor": c.last, "pollux": c.last}, 15); !d.At.Equal(c.want) {
			t.Errorf("%s: due %v, want %v", c.name, d.At, c.want)
		}
	}
}

func TestNextUsesLastSuccessLocation(t *testing.T) {
	vienna := time.FixedZone("CET", 3600)
	last := time.Date(2027, 1, 31, 23, 30, 0, 0, vienna)
	d := Next(disks, map[string]time.Time{"castor": last}, 15)
	if want := time.Date(2027, 2, 15, 0, 0, 0, 0, vienna); !d.At.Equal(want) {
		t.Errorf("due %v, want %v", d.At, want)
	}
}

func TestShouldRemind(t *testing.T) {
	due := Next(disks, map[string]time.Time{"castor": jan1}, 15)
	dueAt := feb15
	cases := []struct {
		name         string
		lastReminder time.Time
		now          time.Time
		want         bool
	}{
		{"not yet due", time.Time{}, dueAt.Add(-time.Hour), false},
		{"due, never reminded", time.Time{}, dueAt, true},
		{"reminder from previous cycle", jan1.Add(-day), dueAt.Add(time.Hour), true},
		{"reminded yesterday", dueAt.Add(day), dueAt.Add(2 * day), false},
		{"reminded three days ago", dueAt.Add(day), dueAt.Add(4 * day), true},
	}
	for _, c := range cases {
		if got := ShouldRemind(due, c.lastReminder, c.now, 3*day); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

func TestRecurrenceLatest(t *testing.T) {
	yearly := Recurrence{Month: time.November, Day: 1}
	monthly := Recurrence{Day: 15}
	date := func(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, time.UTC) }
	cases := []struct {
		name string
		r    Recurrence
		now  time.Time
		want time.Time
	}{
		{"yearly, on the day", yearly, date(2027, 11, 1, 18), date(2027, 11, 1, 0)},
		{"yearly, before the day", yearly, date(2027, 10, 31, 18), date(2026, 11, 1, 0)},
		{"yearly, after the day", yearly, date(2028, 2, 1, 0), date(2027, 11, 1, 0)},
		{"monthly, on the day", monthly, date(2027, 3, 15, 0), date(2027, 3, 15, 0)},
		{"monthly, before the day", monthly, date(2027, 1, 14, 18), date(2026, 12, 15, 0)},
	}
	for _, c := range cases {
		if got := c.r.Latest(c.now); !got.Equal(c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRecurrencePending(t *testing.T) {
	r := Recurrence{Month: time.November, Day: 1}
	nov1 := time.Date(2027, 11, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		lastSent time.Time
		now      time.Time
		want     bool
	}{
		{"never sent, on the day", time.Time{}, nov1.Add(18 * time.Hour), true},
		{"sent today", nov1.Add(18 * time.Hour), nov1.Add(42 * time.Hour), false},
		{"sent last year, server was off for days", nov1.AddDate(-1, 0, 0), nov1.Add(5 * day), true},
		{"never sent, occurrence long past", time.Time{}, nov1.Add(30 * day), false},
	}
	for _, c := range cases {
		if got := r.Pending(c.lastSent, c.now); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}
