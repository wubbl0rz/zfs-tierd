package main

import (
	"context"
	"log/slog"
	"time"

	"zfs-tierd/internal/runlog"
)

// runRec collects the summary of one run for the run history
// (runlog) while it goes on. A nil runRec records nothing.
type runRec struct {
	run      runlog.Run
	stateDir string
	stopped  bool
	// r is the runner of the run, once it has one: its failed datasets
	// and files count as errors.
	r *runner
}

// newRunRec starts the summary of a run of kind (runlog.Kind*) on pool
// (emergency runs; "" otherwise).
func newRunRec(kind, pool, stateDir string, start time.Time) *runRec {
	return &runRec{run: runlog.Run{Kind: kind, Pool: pool, Started: start}, stateDir: stateDir}
}

// add counts the row of a moved dataset.
func (rr *runRec) add(row dsRow) {
	if rr == nil {
		return
	}
	rr.run.Files += row.Files
	rr.run.Bytes += row.Bytes
	rr.run.Skipped += row.Skipped
	if row.Status == "stopped" {
		rr.stopped = true
	}
}

// markStopped records that the run was cut short (window end, signal).
func (rr *runRec) markStopped() {
	if rr != nil {
		rr.stopped = true
	}
}

// save appends the run, ended now with exit code code, to the history.
// ctx is the run's: cancelled means stopped. A failure is a warning:
// the history only serves status.
func (rr *runRec) save(ctx context.Context, log *slog.Logger, code int) {
	if rr == nil {
		return
	}
	run := rr.finish(ctx, code, time.Now())
	if err := runlog.Append(rr.stateDir, run, run.Ended); err != nil {
		log.Warn("cannot save the run history", "err", err)
	}
}

// finish completes the summary at end.
func (rr *runRec) finish(ctx context.Context, code int, end time.Time) runlog.Run {
	run := rr.run
	run.Ended = end
	if rr.r != nil {
		run.Errors = rr.r.failed + rr.r.rewriteFailed
	}
	if code != 0 {
		// A failure before or outside the datasets (recover, the
		// correction of an unfinished night) is an error too.
		run.Errors = max(run.Errors, 1)
	}
	run.Result = runlog.ResultOf(code, run.Files, run.Errors, rr.stopped || ctx.Err() != nil)
	return run
}
