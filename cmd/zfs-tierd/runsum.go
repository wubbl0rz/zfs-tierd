package main

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/hooks"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/metrics"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/runlog"
)

// stopHookTimeout caps the after hook of a run stopped by a signal: the
// daemon must stop within its stopTimeout.
const stopHookTimeout = 30 * time.Second

// runSum collects the summary of one mover run (run-once, the daemon's
// nightly run, the emergency runs of one check) while it goes on. A run
// begins once it holds the lock and has a config with datasets: the
// before hook runs then. end saves the summary to the history and gives
// the same summary to the after hook. Methods on nil do nothing.
type runSum struct {
	log     *slog.Logger // the hooks' lines, not counted
	counter hooks.Counter
	cfg     *config.Config
	run     runlog.Run
	cut     bool // the window's end or a stop cut it short
	begun   bool
	// inSchedule: the run moves only inside the schedule (run-once
	// without --now); outside it with nothing to correct it is no run
	// (idle).
	inSchedule bool
	// totals are the run's numbers for the metrics: moved by pool and
	// direction, skipped by pool and reason, emergency runs by pool.
	totals metrics.Totals
	skips  map[string]map[string]int
}

type sumKey struct{}

// newRunSum starts collecting a run of kind (runlog.Kind*) started by
// command (daemon, run-once, move). It returns ctx carrying the collector
// for runner.move and the run's log, which counts its warnings and errors
// and marks every line, the hooks' too, with the kind (runLog).
func newRunSum(ctx context.Context, log *slog.Logger, kind, command string) (*runSum, context.Context, *slog.Logger) {
	log = runLog(log, kind)
	s := &runSum{log: log, counter: hooks.NewCounter(log.Handler()), run: runlog.Run{Kind: kind, Command: command}}
	return s, context.WithValue(ctx, sumKey{}, s), slog.New(s.counter)
}

// runLog returns log with every line marked run=kind (runlog.Kind*):
// a WARN or ERROR line alone in the journal still names its run.
func runLog(log *slog.Logger, kind string) *slog.Logger {
	return log.With(logx.RunKey, kind)
}

// summaryOf returns the collector ctx carries, nil if none (move).
func summaryOf(ctx context.Context) *runSum {
	s, _ := ctx.Value(sumKey{}).(*runSum)
	return s
}

// add counts the row of a moved dataset.
func (s *runSum) add(row dsRow) {
	if s == nil {
		return
	}
	s.run.Files += row.Files
	s.run.Bytes += row.Bytes
	s.run.ToSSD += row.ToSSD
	s.run.Skipped += row.Skipped
	if row.Status == "stopped" {
		s.cut = true
	}
}

// tally counts what the move of a dataset on pool did, for the
// metrics: moved to the HDDs and to the SSD, skipped by reason.
func (s *runSum) tally(pool string, toHDD, toSSD mover.Tally, skips map[string]int) {
	if s == nil {
		return
	}
	s.totals.Add(pool, metrics.ToHDD, uint64(toHDD.Files), toHDD.Bytes)
	s.totals.Add(pool, metrics.ToSSD, uint64(toSSD.Files), toSSD.Bytes)
	for why, n := range skips {
		if n <= 0 {
			continue
		}
		if s.skips == nil {
			s.skips = map[string]map[string]int{}
		}
		if s.skips[pool] == nil {
			s.skips[pool] = map[string]int{}
		}
		s.skips[pool][metrics.Label(why)] += n
	}
}

// corrected counts what a correction-only pass (an unfinished night,
// members back since a night) brought back to the SSD of pool, like the
// correction run of a move: in the run's to_ssd files and the metrics.
func (s *runSum) corrected(pool string, toSSD mover.Tally) {
	if s == nil {
		return
	}
	s.run.ToSSD += toSSD.Files
	s.tally(pool, mover.Tally{}, toSSD, nil)
}

// emergencyOn counts an emergency run on pool, for the metrics.
func (s *runSum) emergencyOn(pool string) {
	if s == nil {
		return
	}
	if s.totals.EmergencyRuns == nil {
		s.totals.EmergencyRuns = map[string]uint64{}
	}
	s.totals.EmergencyRuns[pool]++
}

// place records where the data of dataset is after the run.
func (s *runSum) place(dataset string, ssd, hdd uint64) {
	if s != nil {
		s.run.Placed = append(s.run.Placed, runlog.Placed{Dataset: dataset, SSD: ssd, HDD: hdd})
	}
}

// markCut records that the window's end or a stop cut the run short.
func (s *runSum) markCut() {
	if s != nil {
		s.cut = true
	}
}

// begin starts the run on pools (nil: the pools of the enabled datasets
// of cfg) and runs the before hook. Without datasets there is no run:
// no hook, no history.
func (s *runSum) begin(ctx context.Context, cfg *config.Config, pools []string) {
	if s == nil || s.begun || cfg == nil || cfg.Off() {
		return
	}
	if pools == nil {
		pools = emergencyPools(cfg)
	}
	in := map[string]bool{}
	for _, p := range pools {
		in[p] = true
	}
	var ds []string
	for _, d := range cfg.Datasets {
		if d.IsEnabled() && in[d.Pool()] {
			ds = append(ds, d.Name)
		}
	}
	s.cfg, s.begun = cfg, true
	s.run.Pools, s.run.Datasets, s.run.Started = pools, ds, time.Now()
	hookRunner(s.log).Run(ctx, hooks.Before, cfg.Hooks.Before, time.Duration(*cfg.Hooks.Timeout), s.vars(hooks.Before, s.run))
}

// idle reports whether the run will do nothing at now: run-once
// without --now outside the schedule, with no unfinished night and no
// member waiting for its correction. It is not begun then: no hooks, no
// history, its problems do not replace those of the last run.
func (s *runSum) idle(cfg *config.Config, now time.Time) bool {
	if s == nil || !s.inSchedule {
		return false
	}
	if _, inside := cfg.Schedule.EndAfter(now); inside || hasPending(cfg) {
		return false
	}
	recs, err := night.AwayStore{Dir: cfg.StateDir}.Load()
	return err == nil && len(recs) == 0
}

// end ends a begun run with exit code code: it saves the summary to the
// history, then runs the after hook with it. A stopped run's ctx is
// cancelled: the hook still runs, for at most stopHookTimeout.
func (s *runSum) end(ctx context.Context, code int) {
	if s == nil || !s.begun {
		return
	}
	run := s.finish(ctx, code, time.Now())
	// A failure is a warning: the history only serves status.
	if err := runlog.Append(s.cfg.StateDir, run, run.Ended); err != nil {
		s.log.Warn("cannot save the run history", "err", err)
	}
	saveProblems(s.log, s.cfg.StateDir, s.counter, run.Kind, run.Started, run.Warnings, run.Errors)
	s.saveTotals(s.cfg.StateDir, run)
	timeout := time.Duration(*s.cfg.Hooks.Timeout)
	if ctx.Err() != nil {
		timeout = min(timeout, stopHookTimeout)
	}
	hookRunner(s.log).Run(context.WithoutCancel(ctx), hooks.After, s.cfg.Hooks.After, timeout, s.vars(hooks.After, run))
}

// finish completes the summary at end; on nil the summary of a run
// that recorded nothing.
func (s *runSum) finish(ctx context.Context, code int, end time.Time) runlog.Run {
	if s == nil {
		s = &runSum{counter: hooks.NewCounter(slog.DiscardHandler)}
	}
	run := s.run
	run.Ended, run.ExitCode = end, code
	w, e := s.counter.Counts()
	run.Warnings, run.Errors = int(w), int(e)
	if code != 0 {
		run.Errors = max(run.Errors, 1)
	}
	run.Result = runlog.ResultOf(code, run.Files, ctx.Err() != nil, s.cut)
	return run
}

// saveTotals adds run to the metrics totals in stateDir. A failure is a
// warning: the totals only serve the metrics.
func (s *runSum) saveTotals(stateDir string, run runlog.Run) {
	err := metrics.UpdateTotals(stateDir, func(t *metrics.Totals) {
		s.addMoved(t)
		for pool, n := range s.totals.EmergencyRuns {
			if t.EmergencyRuns == nil {
				t.EmergencyRuns = map[string]uint64{}
			}
			t.EmergencyRuns[pool] += n
		}
		if t.Last == nil {
			t.Last = map[string]metrics.Last{}
		}
		t.Last[run.Kind] = metrics.Last{Started: run.Started, Ended: run.Ended, Result: run.Result}
		t.Skipped = &metrics.Skipped{Kind: run.Kind, Started: run.Started, Pools: s.skips}
	})
	if err != nil {
		s.log.Warn("cannot save the metrics totals", "err", err)
	}
}

// addMoved adds the moved numbers of the run to t.
func (s *runSum) addMoved(t *metrics.Totals) {
	for _, m := range s.totals.Moved {
		t.Add(m.Pool, m.Direction, m.Files, m.Bytes)
	}
}

// saveCorrected adds what a correction outside a run (the daemon's
// start) brought back to the metrics totals in stateDir. It is no run:
// the last runs and the skips stay as they are.
func (s *runSum) saveCorrected(stateDir string) {
	if s == nil || len(s.totals.Moved) == 0 {
		return
	}
	if err := metrics.UpdateTotals(stateDir, s.addMoved); err != nil {
		s.log.Warn("cannot save the metrics totals", "err", err)
	}
}

// endMove ends a move (never begun: no history, no hooks) that started
// at started: only the metrics totals in stateDir get its numbers.
func (s *runSum) endMove(ctx context.Context, stateDir string, started time.Time, code int) {
	if s == nil || started.IsZero() {
		return
	}
	s.run.Started = started
	s.saveTotals(stateDir, s.finish(ctx, code, time.Now()))
}

// vars are the variables of hook built from run: the after hook also
// gets the result.
func (s *runSum) vars(hook string, run runlog.Run) map[string]string {
	v := map[string]string{
		"HOOK":     hook,
		"KIND":     run.Kind,
		"COMMAND":  run.Command,
		"POOLS":    strings.Join(run.Pools, "\n"),
		"DATASETS": strings.Join(run.Datasets, "\n"),
		"START":    strconv.FormatInt(run.Started.Unix(), 10),
		"CONFIG":   s.cfg.Path,
	}
	if hook != hooks.After {
		return v
	}
	for k, x := range map[string]string{
		"STATUS":        run.Result,
		"EXIT_CODE":     strconv.Itoa(run.ExitCode),
		"MOVED_FILES":   strconv.Itoa(run.Files),
		"MOVED_BYTES":   strconv.FormatUint(run.Bytes, 10),
		"TO_SSD_FILES":  strconv.Itoa(run.ToSSD),
		"SKIPPED_FILES": strconv.Itoa(run.Skipped),
		"WARNINGS":      strconv.Itoa(run.Warnings),
		"ERRORS":        strconv.Itoa(run.Errors),
		"DURATION":      strconv.Itoa(int(run.Duration().Seconds())),
	} {
		v[k] = x
	}
	return v
}

// saveProblems replaces the recorded problems with the warnings and
// errors counter saw in a run of kind; status shows them.
func saveProblems(log *slog.Logger, stateDir string, counter hooks.Counter, kind string, started time.Time, warnings, errors int) {
	p := runlog.Problems{Kind: kind, Started: started, Warnings: warnings, Errors: errors, List: counter.Problems()}
	if err := runlog.SaveProblems(stateDir, p); err != nil {
		log.Warn("cannot save the problems of the run", "err", err)
	}
}

// recordDryRun makes log of run-once --dry-run count its warnings and
// errors; done saves them as the problems of the last run, with the
// exit code: a failed dry run has at least one error.
func recordDryRun(log *slog.Logger, cfg *config.Config) (counted *slog.Logger, done func(code int)) {
	if cfg.Off() {
		return log, func(int) {}
	}
	c, start := hooks.NewCounter(log.Handler()), time.Now()
	return slog.New(c), func(code int) {
		w, e := c.Counts()
		if code != 0 {
			e = max(e, 1)
		}
		saveProblems(log, cfg.StateDir, c, runlog.KindDryRun, start, int(w), int(e))
	}
}
