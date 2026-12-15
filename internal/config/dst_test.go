package config

import (
	"strings"
	"testing"
	"time"
)

// berlin loads Europe/Berlin (tzdata of the system or Go's embedded copy).
func berlin(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	return loc
}

// TestScheduleDST checks the window on the DST change days: start and end
// are wall-clock times of that day.
func TestScheduleDST(t *testing.T) {
	loc := berlin(t)
	s, _ := ParseSchedule("02:00-06:00")
	f := func(tm time.Time) string { return tm.Format("2006-01-02 15:04 MST") }
	for _, tc := range []struct {
		name       string
		at         time.Time // a time inside the window
		start, end string
		next       time.Time // NextStart(next) is the start
	}{
		// Spring forward: 02:00 does not exist and normalizes to 03:00
		// CEST; the window ends at 06:00 CEST (3 h).
		{"spring forward", time.Date(2027, 3, 28, 4, 0, 0, 0, loc),
			"2027-03-28 03:00 CEST", "2027-03-28 06:00 CEST", time.Date(2027, 3, 27, 12, 0, 0, 0, loc)},
		// Fall back: 02:00 exists twice, the second one (CET) is the
		// start; the window ends at 06:00 CET (4 h as on other days).
		{"fall back", time.Date(2027, 10, 31, 4, 0, 0, 0, loc),
			"2027-10-31 02:00 CET", "2027-10-31 06:00 CET", time.Date(2027, 10, 30, 12, 0, 0, 0, loc)},
		// An ordinary day for comparison.
		{"ordinary", time.Date(2027, 6, 1, 4, 0, 0, 0, loc),
			"2027-06-01 02:00 CEST", "2027-06-01 06:00 CEST", time.Date(2027, 5, 31, 12, 0, 0, 0, loc)},
	} {
		st, end, ok := s.Window(tc.at)
		if !ok || f(st) != tc.start || f(end) != tc.end {
			t.Errorf("%s: window %s – %s (%v), want %s – %s", tc.name, f(st), f(end), ok, tc.start, tc.end)
		}
		if n := s.NextStart(tc.next); f(n) != tc.start {
			t.Errorf("%s: next start %s, want %s", tc.name, f(n), tc.start)
		}
		// Just before the end is inside, the end itself is outside.
		if _, _, ok := s.Window(end.Add(-time.Minute)); !ok {
			t.Errorf("%s: a minute before the end is outside", tc.name)
		}
		if _, _, ok := s.Window(end); ok {
			t.Errorf("%s: the end is inside", tc.name)
		}
	}
	// Fall back: the first 02:30 (CEST) lies before the start.
	first := time.Date(2027, 10, 31, 0, 30, 0, 0, time.UTC).In(loc) // 02:30 CEST
	if !strings.HasSuffix(f(first), "02:30 CEST") {
		t.Fatalf("setup: %s", f(first))
	}
	if _, _, ok := s.Window(first); ok {
		t.Error("fall back: 02:30 CEST is inside")
	}
	if n := s.NextStart(first); f(n) != "2027-10-31 02:00 CET" {
		t.Errorf("fall back: next start after 02:30 CEST is %s", f(n))
	}
}

// TestScheduleDSTMidnight: a window over midnight on the DST change days.
func TestScheduleDSTMidnight(t *testing.T) {
	loc := berlin(t)
	s, _ := ParseSchedule("23:00-03:30")
	f := func(tm time.Time) string { return tm.Format("2006-01-02 15:04 MST") }
	for _, tc := range []struct {
		at         time.Time
		start, end string
	}{
		{time.Date(2027, 3, 27, 23, 30, 0, 0, loc), "2027-03-27 23:00 CET", "2027-03-28 03:30 CEST"},
		{time.Date(2027, 3, 28, 1, 30, 0, 0, loc), "2027-03-27 23:00 CET", "2027-03-28 03:30 CEST"},
		{time.Date(2027, 10, 31, 1, 30, 0, 0, loc), "2027-10-30 23:00 CEST", "2027-10-31 03:30 CET"},
		{time.Date(2027, 10, 31, 23, 30, 0, 0, loc), "2027-10-31 23:00 CET", "2027-11-01 03:30 CET"},
	} {
		st, end, ok := s.Window(tc.at)
		if !ok || f(st) != tc.start || f(end) != tc.end {
			t.Errorf("%s: window %s – %s (%v), want %s – %s", f(tc.at), f(st), f(end), ok, tc.start, tc.end)
		}
	}
	if n := s.NextStart(time.Date(2027, 3, 27, 12, 0, 0, 0, loc)); f(n) != "2027-03-27 23:00 CET" {
		t.Errorf("next start %s", f(n))
	}
	// A window whose end does not exist on the spring forward day
	// (02:30 → 03:30 CEST).
	s, _ = ParseSchedule("23:00-02:30")
	if _, end, ok := s.Window(time.Date(2027, 3, 28, 1, 0, 0, 0, loc)); !ok || f(end) != "2027-03-28 03:30 CEST" {
		t.Errorf("non-existent end: %s %v", f(end), ok)
	}
}

func TestValidDatasetName(t *testing.T) {
	for _, n := range []string{
		"tank", "tank/data", "tiertest-spaces/sp ace", "tank/a b/c d", "tank/a:b", "tank/a.b_c-d",
		"tank/ lead", "tank/trail ", "tank/.hidden", "tank/...",
		"t/" + strings.Repeat("x", 253),
		"t" + strings.Repeat("/x", 49),
	} {
		if err := ValidDatasetName(n); err != nil {
			t.Errorf("%q: %v", n, err)
		}
	}
	for _, n := range []string{
		"", "/tank", "tank/", "tank//a", "tank/.", "tank/..", "tank/./a", "tank@snap", "tank#bm",
		"tank/a\tb", "tank/a\nb", "tank/ä", "tank/a%b", "tank/a*b", "tank/a,b", "tank/a\"b",
		"t/" + strings.Repeat("x", 254),
		"t" + strings.Repeat("/x", 50),
	} {
		if err := ValidDatasetName(n); err == nil {
			t.Errorf("%q accepted", n)
		}
	}
}

// TestDatasetEntryQuoting: the template entry of any valid name parses
// back to the same name.
func TestDatasetEntryQuoting(t *testing.T) {
	for _, n := range []string{"tank/sp ace", "tank/a: b", "tank/trail ", "tank/x :y", "on", "null", "tank/a:b"} {
		text := TemplateTrees([]TemplateDataset{{Name: n}})
		c, err := Parse([]byte(text))
		if err != nil {
			t.Errorf("%q: %v\n%s", n, err, text)
			continue
		}
		if c.Datasets[0].Name != n {
			t.Errorf("%q parsed as %q", n, c.Datasets[0].Name)
		}
		names, err := DatasetNames([]byte(text))
		if err != nil || len(names) != 1 || names[0] != n {
			t.Errorf("%q: DatasetNames %q %v", n, names, err)
		}
	}
}
