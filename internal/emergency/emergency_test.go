package emergency

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
)

const gib = 1 << 30

// sp is a special class of 100 GiB with the default reserve (data limit
// 75 GiB) at alloc GiB.
func sp(alloc float64) mover.Special {
	return mover.Special{Size: 100 * gib, Alloc: uint64(alloc * gib), ReservePct: 25}
}

func cfg(t *testing.T, extra string) config.Emergency {
	t.Helper()
	c, err := config.Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n" + extra))
	if err != nil {
		t.Fatal(err)
	}
	return c.Emergency
}

func TestDecide(t *testing.T) {
	e := cfg(t, "")
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name  string
		sp    mover.Special
		last  time.Time
		start bool
		why   string
	}{
		{"below start_at", sp(67), time.Time{}, false, "below start_at"}, // 89 % of 75 GiB
		{"at start_at", sp(67.5), time.Time{}, true, ""},                 // 90 %
		{"full", sp(80), time.Time{}, true, ""},
		{"in cooldown", sp(70), now.Add(-time.Hour), false, "cooldown"},
		{"cooldown over", sp(70), now.Add(-2 * time.Hour), true, ""},
		{"no special", mover.Special{}, time.Time{}, false, "no special vdev"},
	} {
		d := Decide(e, c.sp, c.last, now)
		if d.Start != c.start || d.Why != c.why {
			t.Errorf("%s: %+v", c.name, d)
		}
		if c.why == "cooldown" && !d.Until.Equal(c.last.Add(2*time.Hour)) {
			t.Errorf("%s: until %v", c.name, d.Until)
		}
	}
	if f := FillPct(sp(67.5)); f != 90 {
		t.Errorf("fill %v", f)
	}
	// A config not made by Parse: the defaults.
	if MinAgeOf(config.Emergency{}) != config.DefaultEmergencyMinAge || CooldownOf(config.Emergency{}) != config.DefaultEmergencyCooldown {
		t.Error("defaults of an empty config")
	}
}

func TestBudget(t *testing.T) {
	e := cfg(t, "")
	// stop_at 75 % of 75 GiB = 56.25 GiB; 70 GiB → 13.75 GiB × 2.
	if b := Budget(e, sp(70)); b != uint64(13.75*gib)*BudgetFactor {
		t.Errorf("budget %d", b)
	}
	if b := Budget(e, sp(50)); b != 0 {
		t.Errorf("below stop_at: %d", b)
	}
}

func TestTracker(t *testing.T) {
	e := cfg(t, "")
	ctx := context.Background()
	reads := []mover.Special{sp(68), sp(60), sp(56)}
	var fail bool
	read := func(context.Context) (mover.Special, error) {
		if fail {
			return mover.Special{}, errors.New("zpool status failed")
		}
		s := reads[0]
		reads = reads[1:]
		return s, nil
	}
	tr := NewTracker(e, sp(70), read)
	if why := tr.Check(ctx, gib); why != "" {
		t.Fatalf("batch 1: %q", why)
	}
	fail = true
	if why := tr.Check(ctx, 2*gib); why != "" {
		t.Fatalf("failed read: %q", why)
	}
	fail = false
	if why := tr.Check(ctx, 6*gib); why != "" {
		t.Fatalf("batch 3 (freed 10 of 6 GiB): %q", why)
	}
	tr.NextDataset(10 * gib)
	if why := tr.Check(ctx, gib); why != ReasonReached || tr.Moved != 11*gib || tr.Freed() != 14*gib {
		t.Fatalf("below stop_at: %q moved %d freed %d", why, tr.Moved, tr.Freed())
	}

	// Snapshots hold the blocks: the fill stays.
	reads = []mover.Special{sp(70), sp(70.05), sp(70)}
	tr = NewTracker(e, sp(70), read)
	for i, done := range []uint64{gib, 2 * gib} {
		if why := tr.Check(ctx, done); why != "" {
			t.Fatalf("batch %d: %q", i+1, why)
		}
	}
	if why := tr.Check(ctx, 3*gib); why != ReasonNoProgress {
		t.Fatalf("no progress: %q", why)
	}
	// Some, but less than a tenth, freed.
	reads = []mover.Special{sp(69.9), sp(69.9), sp(69.8)}
	tr = NewTracker(e, sp(70), read)
	tr.Check(ctx, gib)
	tr.Check(ctx, 2*gib)
	if why := tr.Check(ctx, 3*gib); why != ReasonNoProgress {
		t.Fatalf("too little progress: %q", why)
	}
}

func TestState(t *testing.T) {
	dir := t.TempDir()
	path := Path(dir)
	if Path("") != "" {
		t.Error("Path(\"\")")
	}
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	err := Update(path, now, func(s *State) {
		s.Runs = append(s.Runs,
			Run{Pool: "tank", Started: now.Add(-40 * 24 * time.Hour), Outcome: OutcomeDone}, // dropped
			Run{Pool: "tank", Started: now.Add(-3 * time.Hour), Outcome: OutcomeDone},
			Run{Pool: "other", Started: now.Add(-time.Hour), Outcome: OutcomeDone})
		s.AddSample("tank", Sample{Time: now.Add(-31 * 24 * time.Hour), When: SampleAfter}) // dropped
		s.AddSample("old", Sample{Time: now.Add(-31 * 24 * time.Hour), When: SampleAfter})  // pool dropped
		s.AddSample("tank", Sample{Time: now, When: SampleBefore})
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Runs) != 2 || len(s.Samples) != 1 || len(s.Samples["tank"]) != 1 {
		t.Errorf("pruned: %+v", s)
	}
	if !s.LastStart("tank").Equal(now.Add(-3*time.Hour)) || !s.LastStart("none").IsZero() {
		t.Errorf("last start %v", s.LastStart("tank"))
	}
	if n := len(s.Recent("tank", now, time.Hour)); n != 0 {
		t.Errorf("recent within 1h: %d", n)
	}
	// A broken file: an error on load, replaced by Update.
	os.WriteFile(path, []byte("{broken"), 0o600)
	if _, err := Load(path); err == nil {
		t.Error("broken file: no error")
	}
	if err := Update(path, now, func(s *State) { s.Runs = append(s.Runs, Run{Pool: "tank", Started: now}) }); err != nil {
		t.Fatal(err)
	}
	if s, err := Load(path); err != nil || len(s.Runs) != 1 {
		t.Errorf("after replacing a broken file: %+v %v", s, err)
	}
	if s, err := Load(filepath.Join(dir, "missing.json")); err != nil || len(s.Runs) != 0 {
		t.Errorf("missing file: %v", err)
	}
}

func TestNotes(t *testing.T) {
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	s := &State{}
	for i := 1; i <= 3; i++ {
		s.Runs = append(s.Runs, Run{Pool: "tank", Started: now.Add(-time.Duration(i) * day), Outcome: OutcomeDone})
	}
	msgs := func(ns []Note) string {
		var b []string
		for _, n := range ns {
			b = append(b, n.Level.String()+" "+n.Msg)
		}
		return strings.Join(b, "\n")
	}
	ns := s.Notes("tank", []string{"tank/data"}, now)
	if len(ns) != 1 || ns[0].Msg != FrequentMsg || ns[0].Level != slog.LevelWarn {
		t.Fatalf("frequent:\n%s", msgs(ns))
	}
	if ns := s.Notes("tank", nil, now.Add(5*day)); len(ns) != 0 {
		t.Errorf("runs older than a week:\n%s", msgs(ns))
	}
	// The last run without progress: a warning with the snapshot fix.
	s.Runs = append(s.Runs, Run{Pool: "tank", Started: now.Add(-time.Hour), Ended: now.Add(-50 * time.Minute),
		FillBefore: 90, FillAfter: 91, Outcome: OutcomeNoProgress})
	ns = s.Notes("tank", []string{"tank/data"}, now)
	if len(ns) != 2 || ns[1].Msg != NoProgressMsg || !strings.Contains(ns[1].Fix[0], "zfs list -t snapshot") {
		t.Fatalf("no progress:\n%s", msgs(ns))
	}
	// A later run that left the SSD as full as before: still true. One
	// that left it below the start of the emergency run: gone. A sample
	// from before the run does not count.
	s.Samples = map[string][]Sample{"tank": {{Time: now.Add(-2 * time.Hour), When: SampleAfter, Alloc: 10, Limit: 100}}}
	s.AddSample("tank", Sample{Time: now.Add(-20 * time.Minute), When: SampleAfter, Alloc: 92, Limit: 100})
	if ns = s.Notes("tank", []string{"tank/data"}, now); len(ns) != 2 || ns[1].Msg != NoProgressMsg {
		t.Fatalf("run without room:\n%s", msgs(ns))
	}
	s.AddSample("tank", Sample{Time: now.Add(-10 * time.Minute), When: SampleAfter, Alloc: 40, Limit: 100})
	for _, n := range s.Notes("tank", []string{"tank/data"}, now) {
		if n.Msg == NoProgressMsg {
			t.Fatalf("after a run that freed space:\n%s", msgs(s.Notes("tank", nil, now)))
		}
	}
	s.Samples = nil

	// Fill trend: 75 GiB limit; after the nights 40, 45, 50 GiB, the
	// next days grow by 30 GiB before the run → 25 GiB room < a day.
	s = &State{}
	lim := uint64(75 * gib)
	for i, a := range []float64{40, 45, 50} {
		night := now.Add(time.Duration(i-3) * day)
		s.AddSample("tank", Sample{Time: night.Add(-time.Minute), When: SampleBefore, Alloc: uint64((a + 30) * gib), Limit: lim})
		s.AddSample("tank", Sample{Time: night, When: SampleAfter, Alloc: uint64(a * gib), Limit: lim})
	}
	ns = s.Notes("tank", nil, now)
	if len(ns) != 2 || ns[0].Msg != FillDayMsg || ns[0].Level != slog.LevelWarn || ns[1].Msg != FillTrendMsg || ns[1].Level != slog.LevelWarn {
		t.Fatalf("trend:\n%s", msgs(ns))
	}
	// 5 GiB/day growth of the low point, 25 GiB room: 5 days.
	if got := attr(ns[1], "full_in_days"); got != "5" {
		t.Errorf("full_in_days %q", got)
	}
	if got := attr(ns[0], "full_after"); got != "17h" { // 25 GiB room at 35 GiB/day
		t.Errorf("full_after %q", got)
	}
	// Small daily writes, a flat low point: a note with the days.
	s = &State{}
	for i := range 3 {
		night := now.Add(time.Duration(i-3) * day)
		s.AddSample("tank", Sample{Time: night.Add(-time.Minute), When: SampleBefore, Alloc: 15 * gib, Limit: lim})
		s.AddSample("tank", Sample{Time: night, When: SampleAfter, Alloc: 10 * gib, Limit: lim})
	}
	ns = s.Notes("tank", nil, now)
	if len(ns) != 1 || ns[0].Msg != FillDaysMsg || ns[0].Level != slog.LevelInfo {
		t.Fatalf("room:\n%s", msgs(ns))
	}
}

// attr returns the value of key in the attributes of n.
func attr(n Note, key string) string {
	for i := 0; i+1 < len(n.Attrs); i += 2 {
		if n.Attrs[i] == key {
			return fmt.Sprint(n.Attrs[i+1])
		}
	}
	return ""
}

// Trend gives status the numbers behind the trend notes.
func TestTrend(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	const gib = 1 << 30
	const day = 24 * time.Hour
	s := &State{}
	if _, ok := s.Trend("tank"); ok {
		t.Error("trend without samples")
	}
	lim := uint64(75 * gib)
	for i, a := range []float64{40, 45, 50} {
		night := now.Add(time.Duration(i-3) * day)
		s.AddSample("tank", Sample{Time: night.Add(-time.Minute), When: SampleBefore, Alloc: uint64((a + 30) * gib), Limit: lim})
		s.AddSample("tank", Sample{Time: night, When: SampleAfter, Alloc: uint64(a * gib), Limit: lim})
	}
	tr, ok := s.Trend("tank")
	if !ok || tr.Room != 25*gib || tr.Nights != 3 {
		t.Fatalf("trend %+v %v", tr, ok)
	}
	// 2 nights of 35 GiB growth in 2 days minus 2 minutes; 25 GiB room.
	if tr.PerDay < 35*gib || tr.PerDay > 35.1*gib || tr.RoomDays < 0.71 || tr.RoomDays > 0.72 {
		t.Errorf("daily growth %.0f, room %.2f days", tr.PerDay, tr.RoomDays)
	}
	if tr.NightPerDay != 5*gib || tr.FullDays != 5 {
		t.Errorf("night growth %.0f, full in %.1f days", tr.NightPerDay, tr.FullDays)
	}
	// The notes show the same numbers.
	ns := s.Notes("tank", nil, now)
	if attr(ns[1], "full_in_days") != fmt.Sprintf("%.0f", tr.FullDays) {
		t.Errorf("notes and trend differ: %v", ns)
	}
}

// The spans status uses to say how many nights the forecast still
// needs; the daily writes are known even when no room is left.
func TestTrendSpans(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	const gib = 1 << 30
	const day = 24 * time.Hour
	s := &State{}
	lim := uint64(50 * gib)
	for i, a := range []uint64{40, 50} {
		night := now.Add(time.Duration(i-2) * day)
		s.AddSample("tank", Sample{Time: night.Add(-time.Hour), When: SampleBefore, Alloc: (a + 10) * gib, Limit: lim})
		s.AddSample("tank", Sample{Time: night, When: SampleAfter, Alloc: a * gib, Limit: lim})
	}
	tr, ok := s.Trend("tank")
	if !ok || tr.Span != day || tr.WriteSpan != 23*time.Hour || tr.Room != 0 || tr.PerDay <= 0 || tr.RoomDays != 0 {
		t.Fatalf("trend %+v %v", tr, ok)
	}
	for _, n := range s.Notes("tank", nil, now) {
		if n.Msg == FillDayMsg || n.Msg == FillDaysMsg {
			t.Errorf("room note without room: %v", n)
		}
	}
}
