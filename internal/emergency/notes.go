package emergency

import (
	"fmt"
	"log/slog"
	"time"

	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/shell"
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
	FrequentMsg = "frequent emergency runs: the SSD filled up during the day again and again " +
		"(SSD too small for the daily writes, or the night too short, or min_age too long)"
	NoProgressMsg = "the last emergency run could not lower the special vdev fill: moving does not free SSD space " +
		"while snapshots or clones still hold the moved blocks"
	FillDayMsg = "at the current write rate the SSD reaches its data limit before the next night: " +
		"new writes then go to the HDDs (or start an emergency run)"
	FillDaysMsg  = "special vdev room after the nightly run"
	FillTrendMsg = "the special vdev fill left after the nightly run keeps growing: " +
		"soon the SSD stays full after the night (pinned files, snapshots holding moved data, files younger than min_age)"
)

// SSDFix is the suggestion to add SSD space to pool.
func SSDFix(pool string) string {
	return "zpool add " + shell.Quote(pool) + " special mirror <ssd1> <ssd2>   # more SSD space"
}

// NoProgressFixes are the suggestions when moving does not free SSD
// space (snapshots, clones).
func NoProgressFixes(dataset string) []string {
	return []string{
		"zfs list -t snapshot -o name,used,creation -s creation -r " + shell.Quote(dataset) + "   # destroy old snapshots (zfs destroy <snapshot>)",
		"rules.snapshot_shared: skip   # in the config, for datasets with long-lived snapshots: their data is not moved",
	}
}

// Notes returns the findings of the state about pool at now: frequent
// emergency runs, a last run without progress, and the fill trend from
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
			Fix: []string{SSDFix(pool),
				"rules.min_age: <shorter>   # in the config: the SSD holds about min_age plus a day of writes",
				"schedule: <longer window>   # in the config, if the nightly run ends before it moved everything"}})
	}
	if len(recent) > 0 && recent[len(recent)-1].Outcome == OutcomeNoProgress {
		r := recent[len(recent)-1]
		var fix []string
		for _, d := range datasets {
			fix = append(fix, NoProgressFixes(d)[0])
		}
		fix = append(fix, NoProgressFixes("")[1])
		out = append(out, Note{Level: slog.LevelWarn, Msg: NoProgressMsg,
			Attrs: []any{"pool", pool, "started", r.Started.Format(logx.Minute), "moved", mover.HumanBytes(r.Moved),
				"fill_before", pct(r.FillBefore), "fill_after", pct(r.FillAfter)},
			Fix: fix})
	}
	out = append(out, s.trend(pool, now)...)
	return out
}

func pct(f float64) string { return fmt.Sprintf("%.0f%%", f) }

// MinTrendSpan: the fill trend needs samples over at least this time.
const MinTrendSpan = 6 * time.Hour

// TrendWarnDays: a growing low point that reaches the data limit in
// fewer days is a warning, else a note.
const TrendWarnDays = 30

// trend computes the fill trend of pool from its samples: the daily
// growth between the end of a nightly run and the start of the next one
// (the writes of a day that stay on the SSD), against the room left
// after the last run; and the growth of the fill left after the runs.
func (s *State) trend(pool string, now time.Time) []Note {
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
		return nil
	}
	last := afters[len(afters)-1]
	var out []Note
	room := int64(last.Limit) - int64(last.Alloc)
	if span >= MinTrendSpan && grow > 0 && room > 0 {
		perDay := float64(grow) / span.Hours() * 24
		hours := float64(room) / perDay * 24
		attrs := []any{"pool", pool, "growth_per_day", mover.HumanBytes(uint64(perDay)),
			"room_after_night", mover.HumanBytes(uint64(room))}
		if hours < 24 {
			out = append(out, Note{Level: slog.LevelWarn, Msg: FillDayMsg,
				Attrs: append(attrs, "full_after", fmt.Sprintf("%.0fh", hours)),
				Fix: []string{SSDFix(pool),
					"rules.min_age: <shorter>   # in the config: less of each day's writes stays on the SSD"}})
		} else {
			out = append(out, Note{Level: slog.LevelInfo, Msg: FillDaysMsg,
				Attrs: append(attrs, "days_of_writes", fmt.Sprintf("%.1f", hours/24))})
		}
	}
	if len(afters) >= 3 {
		first := afters[0]
		days := last.Time.Sub(first.Time).Hours() / 24
		if days >= 2 && last.Alloc > first.Alloc && room > 0 {
			perDay := float64(last.Alloc-first.Alloc) / days
			full := float64(room) / perDay
			n := Note{Level: slog.LevelInfo, Msg: FillTrendMsg,
				Attrs: []any{"pool", pool, "growth_per_day", mover.HumanBytes(uint64(perDay)),
					"full_in_days", fmt.Sprintf("%.0f", full), "nights", len(afters)}}
			if full < TrendWarnDays {
				n.Level = slog.LevelWarn
				n.Fix = []string{SSDFix(pool),
					"zfs list -o name,usedbysnapshots -r " + shell.Quote(pool) + "   # snapshots holding moved data",
					"rules.pinned: <fewer patterns>   # in the config"}
			}
			out = append(out, n)
		}
	}
	return out
}
