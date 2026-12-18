package emergency

import (
	"fmt"
	"log/slog"
	"time"

	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
)

// Note is a finding about a pool for check and the nightly log: most
// users never run check after setup, the nightly log is what they see.
type Note struct {
	Level slog.Level
	Msg   string
	Attrs []any
	Fix   []string
}

// FrequentRuns emergency runs on a pool within FrequentWindow are
// reported: the SSD is too small for the daily writes, or the night too
// short, or min_age too long.
const (
	FrequentRuns   = 3
	FrequentWindow = 7 * 24 * time.Hour
)

// Messages of the notes.
const (
	FrequentMsg   = "frequent emergency runs: the SSD fills up during the day"
	NoProgressMsg = "last emergency run freed no SSD space"
	FillDayMsg    = "SSD reaches its data limit before the next night"
	FillDaysMsg   = "SSD room after the nightly run"
	FillTrendMsg  = "SSD fill after the nightly run keeps growing"
)

// SSDFix is the suggestion to add SSD space to pool.
func SSDFix(pool string) string {
	return "zpool add " + shell.Quote(pool) + " special mirror SSD1 SSD2   # more SSD space"
}

// NoProgressFix lists the snapshots of dataset, which hold moved blocks
// on the SSD.
func NoProgressFix(dataset string) string {
	return "zfs list -t snapshot -o name,used,creation -s creation -r " + shell.Quote(dataset) + "   # old snapshots"
}

// Notes returns the findings of the state about pool at now: frequent
// emergency runs, a last run without progress (until a later run ends
// with the SSD below the fill it started at), and the fill trend from
// the samples around the nightly runs. datasets are the configured
// datasets of the pool (fix lines).
func (s *State) Notes(pool string, datasets []string, now time.Time) []Note {
	var out []Note
	recent := s.Recent(pool, now, FrequentWindow)
	if len(recent) >= FrequentRuns {
		last := recent[len(recent)-1]
		out = append(out, Note{Level: slog.LevelWarn, Msg: FrequentMsg,
			Attrs: []any{"pool", pool, "runs", len(recent), "days", int(FrequentWindow.Hours() / 24),
				"last", last.Started.Format(logx.Minute)},
			Fix: []string{SSDFix(pool)}})
	}
	if len(recent) > 0 && recent[len(recent)-1].Outcome == OutcomeNoProgress && !s.freedSince(pool, recent[len(recent)-1]) {
		r := recent[len(recent)-1]
		var fix []string
		for _, d := range datasets {
			fix = append(fix, NoProgressFix(d))
		}
		out = append(out, Note{Level: slog.LevelWarn, Msg: NoProgressMsg,
			Attrs: []any{"pool", pool, "started", r.Started.Format(logx.Minute), "moved", ui.Bytes(r.Moved),
				"fill_before", pct(r.FillBefore), "fill_after", pct(r.FillAfter)},
			Fix: fix})
	}
	out = append(out, s.trend(pool)...)
	return out
}

// freedSince reports whether a nightly or manual run after r ended with
// the SSD fill of pool below the fill r started at: the SSD got space
// back, so r's lack of progress no longer matters.
func (s *State) freedSince(pool string, r Run) bool {
	end := r.Ended
	if end.IsZero() {
		end = r.Started
	}
	for _, x := range s.Samples[pool] {
		if x.When == SampleAfter && x.Time.After(end) && x.Limit > 0 &&
			float64(x.Alloc)*100/float64(x.Limit) < r.FillBefore {
			return true
		}
	}
	return false
}

func pct(f float64) string { return fmt.Sprintf("%.0f%%", f) }

// MinTrendSpan: the fill trend needs samples over at least this time.
const MinTrendSpan = 6 * time.Hour

// MinTrendNights and MinTrendDays: the trend of the fill left after the
// runs needs that many runs over that many days.
const (
	MinTrendNights = 3
	MinTrendDays   = 2
)

// TrendWarnDays: a growing low point that reaches the data limit in
// fewer days is a warning, else a note.
const TrendWarnDays = 30

// Trend is the fill trend of a pool from the samples around the nightly
// runs.
type Trend struct {
	// PerDay is the daily growth between the end of a nightly run and
	// the start of the next one (the writes of a day that stay on the
	// SSD) in bytes, 0 if unknown or not growing; RoomDays is how many
	// days of such writes fit into Room, the room left after the last
	// run (0 if Room is not positive). WriteSpan is the time between
	// runs PerDay is measured over.
	PerDay    float64
	Room      int64
	RoomDays  float64
	WriteSpan time.Duration
	// NightPerDay is the daily growth of the fill left after the runs
	// (at least 3 runs over 2 days), 0 if unknown or not growing;
	// FullDays is when it reaches the data limit.
	NightPerDay float64
	FullDays    float64
	Nights      int
	// Span is the time from the first to the last sample after a run.
	Span time.Duration
}

// Trend computes the fill trend of pool; false without a sample after a
// nightly run.
func (s *State) Trend(pool string) (Trend, bool) {
	ss := s.Samples[pool]
	var lastAfter *Sample
	var grow int64
	var span time.Duration
	var afters []Sample
	for i := range ss {
		x := ss[i]
		switch x.When {
		case SampleAfter:
			lastAfter = &ss[i]
			afters = append(afters, x)
		case SampleBefore:
			if lastAfter != nil && x.Time.After(lastAfter.Time) {
				grow += int64(x.Alloc) - int64(lastAfter.Alloc)
				span += x.Time.Sub(lastAfter.Time)
				lastAfter = nil // one pair per night
			}
		}
	}
	if len(afters) == 0 {
		return Trend{}, false
	}
	last := afters[len(afters)-1]
	t := Trend{Room: int64(last.Limit) - int64(last.Alloc), Nights: len(afters),
		WriteSpan: span, Span: last.Time.Sub(afters[0].Time)}
	if span >= MinTrendSpan && grow > 0 {
		t.PerDay = float64(grow) / span.Hours() * 24
		if t.Room > 0 {
			t.RoomDays = float64(t.Room) / t.PerDay
		}
	}
	if len(afters) >= MinTrendNights {
		first := afters[0]
		days := last.Time.Sub(first.Time).Hours() / 24
		if days >= MinTrendDays && last.Alloc > first.Alloc && t.Room > 0 {
			t.NightPerDay = float64(last.Alloc-first.Alloc) / days
			t.FullDays = float64(t.Room) / t.NightPerDay
		}
	}
	return t, true
}

// trend turns the fill trend of pool into notes: the daily growth
// against the room left after the last run, and the growth of the fill
// left after the runs.
func (s *State) trend(pool string) []Note {
	t, ok := s.Trend(pool)
	if !ok {
		return nil
	}
	var out []Note
	if t.PerDay > 0 && t.Room > 0 {
		hours := t.RoomDays * 24
		attrs := []any{"pool", pool, "growth_per_day", ui.Bytes(uint64(t.PerDay)),
			"room_after_night", ui.Bytes(uint64(t.Room))}
		if hours < 24 {
			out = append(out, Note{Level: slog.LevelWarn, Msg: FillDayMsg,
				Attrs: append(attrs, "full_after", fmt.Sprintf("%.0fh", hours)),
				Fix:   []string{SSDFix(pool)}})
		} else {
			out = append(out, Note{Level: slog.LevelInfo, Msg: FillDaysMsg,
				Attrs: append(attrs, "days_of_writes", fmt.Sprintf("%.1f", t.RoomDays))})
		}
	}
	if t.NightPerDay > 0 {
		n := Note{Level: slog.LevelInfo, Msg: FillTrendMsg,
			Attrs: []any{"pool", pool, "growth_per_day", ui.Bytes(uint64(t.NightPerDay)),
				"full_in_days", fmt.Sprintf("%.0f", t.FullDays), "nights", t.Nights}}
		if t.FullDays < TrendWarnDays {
			n.Level = slog.LevelWarn
			n.Fix = []string{SSDFix(pool)}
		}
		out = append(out, n)
	}
	return out
}
