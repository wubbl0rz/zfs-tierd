// Package emergency decides when the daemon runs the mover during the day
// because the special class of a pool is filling up, tracks such a run
// batch by batch, and keeps the history of emergency runs and of the fill
// around the nightly runs in a small state file.
package emergency

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/mover"
)

// FileName is the state file in the state directory.
const FileName = "emergency.json"

// Path returns the state file in stateDir, "" if stateDir is empty (no
// persistence: tests).
func Path(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, FileName)
}

// FillPct is the fill of the special class as a percentage of its data
// limit (size less the metadata reserve); 0 without a special class.
func FillPct(sp mover.Special) float64 {
	l := sp.DataLimit()
	if l == 0 {
		return 0
	}
	return float64(sp.Alloc) * 100 / float64(l)
}

// at returns pct percent of the data limit of sp in bytes.
func at(sp mover.Special, pct config.Percent) uint64 {
	return uint64(float64(sp.DataLimit()) * float64(pct) / 100)
}

// Decision is the result of Decide.
type Decision struct {
	Start bool
	// Why the run does not start (Start false): "below start_at",
	// "cooldown", "no special vdev"; empty when it starts.
	Why string
	// Fill is the fill in percent of the data limit (FillPct).
	Fill float64
	// Until is the end of the cooldown (Why "cooldown").
	Until time.Time
}

// Decide says whether an emergency run starts on a pool whose special
// class is sp: the fill reached start_at and the last emergency run of
// the pool (last, zero if none) started more than the cooldown ago.
func Decide(e config.Emergency, sp mover.Special, last, now time.Time) Decision {
	d := Decision{Fill: FillPct(sp)}
	switch {
	case sp.Size == 0 || sp.DataLimit() == 0:
		d.Why = "no special vdev"
	case sp.Alloc < at(sp, e.StartAt):
		d.Why = "below start_at"
	case !last.IsZero() && now.Before(last.Add(time.Duration(CooldownOf(e)))):
		d.Why, d.Until = "cooldown", last.Add(time.Duration(CooldownOf(e)))
	default:
		d.Start = true
	}
	return d
}

// MinAgeOf and CooldownOf return the options with their defaults (a
// config not made by config.Parse has none set).
func MinAgeOf(e config.Emergency) config.Duration {
	if e.MinAge == nil {
		return config.DefaultEmergencyMinAge
	}
	return *e.MinAge
}

// CooldownOf: see MinAgeOf.
func CooldownOf(e config.Emergency) config.Duration {
	if e.Cooldown == nil {
		return config.DefaultEmergencyCooldown
	}
	return *e.Cooldown
}

// BudgetFactor: the plans of an emergency run may move up to this many
// times the bytes the fill is above stop_at. Moved bytes are logical
// sizes while the fill counts allocated (compressed) bytes, so freeing
// the gap needs more than the gap; the fill is read after every batch
// and stops the run at stop_at long before the budget on most pools.
const BudgetFactor = 2

// Budget is what an emergency run may move: BudgetFactor times the bytes
// the fill of sp is above stop_at (0 if it is not).
func Budget(e config.Emergency, sp mover.Special) uint64 {
	stop := at(sp, e.StopAt)
	if sp.Alloc <= stop {
		return 0
	}
	return (sp.Alloc - stop) * BudgetFactor
}

// NoProgressBatches and NoProgressShare decide when moving does not
// lower the fill: after this many batches, less than this share of the
// moved bytes left the special class (snapshots or clones hold the old
// blocks, dedup, or other programs write faster than the run moves).
const (
	NoProgressBatches = 3
	NoProgressShare   = 0.1
)

// Reasons Tracker.Check returns (Result.Enough of the mover).
const (
	ReasonReached    = "fill below stop_at"
	ReasonNoProgress = "no progress: the special vdev fill does not drop"
)

// Tracker follows the fill of the special class during an emergency
// run: Check is called after every batch (mover.Options.Enough).
type Tracker struct {
	cfg  config.Emergency
	read func(ctx context.Context) (mover.Special, error)
	// Start is the special class at the start of the run, Last the most
	// recent reading.
	Start, Last mover.Special
	// Moved is what the finished datasets of the run moved (Base) plus
	// the progress of the current one.
	base, Moved uint64
	batches     int
	// Why is the reason the run stopped early ("" while it goes on).
	Why string
}

// NewTracker starts tracking from the special class sp; read reads it
// again (zpool status -j).
func NewTracker(e config.Emergency, sp mover.Special, read func(ctx context.Context) (mover.Special, error)) *Tracker {
	return &Tracker{cfg: e, read: read, Start: sp, Last: sp}
}

// NextDataset adds the moved bytes of a finished dataset; the progress
// of the next one starts at 0 again.
func (t *Tracker) NextDataset(moved uint64) { t.base += moved; t.Moved = t.base }

// Reached reports whether the fill is below stop_at (the last reading).
func (t *Tracker) Reached() bool { return t.Last.Alloc < at(t.Last, t.cfg.StopAt) }

// Check reads the fill after a batch of the current dataset that moved
// done bytes so far: ReasonReached below stop_at, ReasonNoProgress when
// after NoProgressBatches batches less than NoProgressShare of the moved
// bytes were freed; "" to go on. A failing read goes on (the budget
// still bounds the run).
func (t *Tracker) Check(ctx context.Context, done uint64) string {
	t.Moved = t.base + done
	t.batches++
	sp, err := t.read(ctx)
	if err != nil || sp.Size == 0 {
		return ""
	}
	t.Last = sp
	switch {
	case t.Reached():
		t.Why = ReasonReached
	case t.batches >= NoProgressBatches && float64(t.Freed()) < float64(t.Moved)*NoProgressShare:
		t.Why = ReasonNoProgress
	}
	return t.Why
}

// Freed is how much the allocation of the special class dropped since
// the start (0 if it grew).
func (t *Tracker) Freed() uint64 {
	if t.Last.Alloc >= t.Start.Alloc {
		return 0
	}
	return t.Start.Alloc - t.Last.Alloc
}

// Outcomes of an emergency run in the state file.
const (
	OutcomeDone       = "done"        // the fill is below stop_at
	OutcomeShort      = "short"       // ran out of candidates or budget, fill still above stop_at
	OutcomeNoProgress = "no_progress" // moving did not lower the fill
	OutcomeFailed     = "failed"      // a dataset failed
	OutcomeStopped    = "stopped"     // stopped (signal, the schedule window began, the pool stopped)
)

// Run is one emergency run in the state file.
type Run struct {
	Pool    string    `json:"pool"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	// FillBefore and FillAfter are percent of the data limit.
	FillBefore float64 `json:"fill_before"`
	FillAfter  float64 `json:"fill_after"`
	Moved      uint64  `json:"moved_bytes"`
	Outcome    string  `json:"outcome"`
}

// Sample is the fill of the special class of a pool around a nightly run
// (for the fill trend check reports): Before the run's moves and After them.
type Sample struct {
	Time  time.Time `json:"time"`
	When  string    `json:"when"` // SampleBefore or SampleAfter
	Alloc uint64    `json:"alloc"`
	Limit uint64    `json:"data_limit"`
}

// Values of Sample.When.
const (
	SampleBefore = "before"
	SampleAfter  = "after"
)

// State is the content of the state file.
type State struct {
	Runs    []Run               `json:"runs"`
	Samples map[string][]Sample `json:"samples"` // by pool
}

// Keep bounds the history: runs and samples older than this are dropped
// when the file is written.
const Keep = 30 * 24 * time.Hour

// Load reads the state file; a missing file (or path "") is an empty
// state. A broken file is an empty state with the error.
func Load(path string) (*State, error) {
	s := &State{Samples: map[string][]Sample{}}
	if path == "" {
		return s, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, s); err != nil {
		return &State{Samples: map[string][]Sample{}}, fmt.Errorf("%s: %w", path, err)
	}
	if s.Samples == nil {
		s.Samples = map[string][]Sample{}
	}
	return s, nil
}

// prune drops what is older than Keep.
func (s *State) prune(now time.Time) {
	cut := now.Add(-Keep)
	runs := s.Runs[:0]
	for _, r := range s.Runs {
		if r.Started.After(cut) {
			runs = append(runs, r)
		}
	}
	s.Runs = runs
	for p, ss := range s.Samples {
		keep := ss[:0]
		for _, x := range ss {
			if x.Time.After(cut) {
				keep = append(keep, x)
			}
		}
		if len(keep) == 0 {
			delete(s.Samples, p)
		} else {
			s.Samples[p] = keep
		}
	}
}

// Save writes the state file atomically after pruning it (nothing for
// path "").
func (s *State) Save(path string, now time.Time) error {
	if path == "" {
		return nil
	}
	s.prune(now)
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.MkdirState(filepath.Dir(path)); err != nil {
		return err
	}
	return fsx.WriteAtomic(path, append(b, '\n'), 0o600)
}

// Update loads the state file, applies fn and saves it.
func Update(path string, now time.Time, fn func(*State)) error {
	if path == "" {
		return nil
	}
	s, err := Load(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// A broken file is replaced: it is history, not safety state.
		s = &State{Samples: map[string][]Sample{}}
	}
	fn(s)
	return s.Save(path, now)
}

// LastStart returns the start of the last emergency run on pool (zero if
// none).
func (s *State) LastStart(pool string) time.Time {
	var t time.Time
	for _, r := range s.Runs {
		if r.Pool == pool && r.Started.After(t) {
			t = r.Started
		}
	}
	return t
}

// Recent returns the emergency runs on pool that started within d before
// now, oldest first.
func (s *State) Recent(pool string, now time.Time, d time.Duration) []Run {
	var out []Run
	for _, r := range s.Runs {
		if r.Pool == pool && r.Started.After(now.Add(-d)) && !r.Started.After(now) {
			out = append(out, r)
		}
	}
	return out
}

// AddSample records a fill sample of pool.
func (s *State) AddSample(pool string, x Sample) {
	if s.Samples == nil {
		s.Samples = map[string][]Sample{}
	}
	s.Samples[pool] = append(s.Samples[pool], x)
}

// SampleOf returns the sample of sp at now.
func SampleOf(sp mover.Special, when string, now time.Time) Sample {
	return Sample{Time: now, When: when, Alloc: sp.Alloc, Limit: sp.DataLimit()}
}
