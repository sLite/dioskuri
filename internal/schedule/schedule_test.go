package schedule

import (
	"testing"
	"time"

	"dioskuri/internal/history"
)

var (
	disks = []history.Disk{{Name: "castor"}, {Name: "pollux"}}
	month = 30 * 24 * time.Hour
	day   = 24 * time.Hour
	jan1  = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
)

func TestNextPrefersNeverUsedThenOldest(t *testing.T) {
	if d := Next(disks, nil, month); d.Disk != "castor" || !d.At.IsZero() {
		t.Errorf("no runs: %+v", d)
	}
	d := Next(disks, map[string]time.Time{"castor": jan1}, month)
	if d.Disk != "pollux" || !d.At.Equal(jan1.Add(month)) {
		t.Errorf("castor used: %+v", d)
	}
	d = Next(disks, map[string]time.Time{"castor": jan1, "pollux": jan1.Add(month)}, month)
	if d.Disk != "castor" || !d.LastSuccess.Equal(jan1.Add(month)) {
		t.Errorf("both used: %+v", d)
	}
	if d := Next(nil, nil, month); d.Disk != "" || d.Overdue(jan1) {
		t.Errorf("no disks: %+v", d)
	}
}

func TestShouldRemind(t *testing.T) {
	due := Next(disks, map[string]time.Time{"castor": jan1}, month)
	dueAt := jan1.Add(month)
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
