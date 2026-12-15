package main

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/hooks"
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
}

type sumKey struct{}

// newRunSum starts collecting a run of kind (runlog.Kind*) started by
// command (daemon, run-once). It returns ctx carrying the collector for
// runner.move and the run's log, which counts its warnings and errors.
func newRunSum(ctx context.Context, log *slog.Logger, kind, command string) (*runSum, context.Context, *slog.Logger) {
	s := &runSum{log: log, counter: hooks.NewCounter(log.Handler()), run: runlog.Run{Kind: kind, Command: command}}
	return s, context.WithValue(ctx, sumKey{}, s), slog.New(s.counter)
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
	s.run.Corrected += row.Correct
	s.run.Skipped += row.Skipped
	if row.Status == "stopped" {
		s.cut = true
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

// end ends a begun run with exit code code: it saves the summary to the
// history and the metrics file, then runs the after hook with it. A stopped run's ctx is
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
	if err := writeMetrics(ctx, s.cfg, &run, nil, false, run.Ended); err != nil {
		s.log.Warn(MetricsSkippedMsg, metricsAttrs(s.cfg.Metrics.TextfileDir, err)...)
	}
	timeout := time.Duration(*s.cfg.Hooks.Timeout)
	if ctx.Err() != nil {
		timeout = min(timeout, stopHookTimeout)
	}
	hookRunner(s.log).Run(context.WithoutCancel(ctx), hooks.After, s.cfg.Hooks.After, timeout, s.vars(hooks.After, run))
}

// finish completes the summary at end.
func (s *runSum) finish(ctx context.Context, code int, end time.Time) runlog.Run {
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
		"STATUS":          run.Result,
		"EXIT_CODE":       strconv.Itoa(run.ExitCode),
		"MOVED_FILES":     strconv.Itoa(run.Files),
		"MOVED_BYTES":     strconv.FormatUint(run.Bytes, 10),
		"CORRECTED_FILES": strconv.Itoa(run.Corrected),
		"SKIPPED_FILES":   strconv.Itoa(run.Skipped),
		"WARNINGS":        strconv.Itoa(run.Warnings),
		"ERRORS":          strconv.Itoa(run.Errors),
		"DURATION":        strconv.Itoa(int(run.Duration().Seconds())),
	} {
		v[k] = x
	}
	return v
}
