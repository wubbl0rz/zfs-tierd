package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/health"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// guard keeps the pools of one run (or dry run) healthy: it
// decides before the first dataset of a pool whether the pool may be
// touched tonight, re-checks it between batches, and stops a pool after
// a slow zfs/zpool/zdb command. Datasets run one after the other, so a
// slow command belongs to the pool being worked on.
type guard struct {
	log *slog.Logger
	// c runs every command of the run through a zfs.TimedRunner.
	c         *zfs.Client
	statePath string
	state     *health.State
	save      bool // run: store the baseline; dry run: read only

	mu    sync.Mutex
	cur   string
	pools map[string]*poolState
}

type poolState struct {
	skip  string          // why the pool is left alone (from the start or since a stop), "" if fine
	start *zfs.PoolHealth // health when the run started work on it
	slow  string          // the slow command, "" if none
	// failed is the error of a health read that failed during the run;
	// later checks of the pool return it without asking zpool again.
	failed error
}

// newGuard loads the health state from the state directory. save: store the
// counters when a pool passes the gate (run-once, daemon).
func newGuard(log *slog.Logger, c *zfs.Client, cfg *config.Config, save bool) *guard {
	g := &guard{log: log, statePath: health.Path(cfg.StateDir), save: save, pools: map[string]*poolState{}}
	st, err := health.Load(g.statePath)
	if err != nil {
		log.Warn("pool health state unreadable: starting a new baseline", "err", err)
	}
	g.state = st
	g.c = &zfs.Client{R: &zfs.TimedRunner{R: c.R, Limit: zfs.SlowCommand, OnSlow: g.slow}, Log: c.Log, Known: c.Known}
	return g
}

// slow marks the current pool after a command that took too long: a
// dying disk. The command was not killed; no further work is issued.
func (g *guard) slow(cmd string, took time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	ps := g.pools[g.cur]
	if ps == nil || ps.slow != "" {
		return
	}
	ps.slow = cmd
	g.log.Warn(fmt.Sprintf("%s took %s (limit %s): pool %s skipped tonight",
		cmd, ui.Duration(took), ui.Duration(zfs.SlowCommand), g.cur), "pool", g.cur, "command", cmd, "took", took.Round(time.Millisecond))
}

// slowCmd returns the slow command of pool, "" if none.
func (g *guard) slowCmd(pool string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ps := g.pools[pool]; ps != nil {
		return ps.slow
	}
	return ""
}

// enter is called before each dataset. It returns why the pool of the
// dataset is left alone ("" if not) and whether that is an error (the
// health could not be read). The first call per pool reads the health
// and applies the gate; a passing pool's counters become the new
// baseline.
func (g *guard) enter(ctx context.Context, pool string) (skip string, failed bool) {
	g.mu.Lock()
	g.cur = pool
	ps := g.pools[pool]
	if ps == nil {
		ps = &poolState{}
		g.pools[pool] = ps
	}
	g.mu.Unlock()
	if g.slowCmd(pool) != "" {
		return "slow command", false
	}
	if ps.start != nil || ps.skip != "" {
		return ps.skip, false
	}
	h, err := g.c.PoolHealth(ctx, pool)
	if mover.Interrupted(ctx) {
		// Stopped (SIGTERM): no reading, no failure; asked again
		// by the next run.
		return "interrupted", false
	}
	if err != nil {
		g.log.Error("cannot read pool health: pool skipped", "pool", pool, "err", err)
		ps.skip = "pool health unknown"
		return ps.skip, true
	}
	v := health.Gate(h, g.state.Baseline(pool))
	if v.Reason != "" {
		ps.skip = v.Reason
		attrs := []any{"pool", pool, "reason", v.Reason}
		if len(v.Details) > 0 {
			attrs = append(attrs, "errors", strings.Join(v.Details, ", "))
		}
		for _, f := range health.Fix(pool, v) {
			attrs = append(attrs, "fix", f)
		}
		g.log.Warn("pool skipped tonight", attrs...)
		return ps.skip, false
	}
	ps.start = h
	if g.save {
		g.state.Pools[pool] = h.Counters()
		if err := g.state.Save(g.statePath); err != nil {
			g.log.Warn("cannot save the pool health state", "path", g.statePath, "err", err)
		}
	}
	if g.slowCmd(pool) != "" {
		return "slow command", false
	}
	return "", false
}

// peek reports whether pool would pass the gate now, without recording
// a baseline or logging: the gate itself runs at enter. The pool becomes
// the current one, so a slow command of the caller's work counts for it.
func (g *guard) peek(ctx context.Context, pool string) bool {
	g.mu.Lock()
	g.cur = pool
	ps := g.pools[pool]
	if ps == nil {
		ps = &poolState{}
		g.pools[pool] = ps
	}
	g.mu.Unlock()
	if g.slowCmd(pool) != "" || ps.skip != "" {
		return false
	}
	if ps.start != nil {
		return true
	}
	h, err := g.c.PoolHealth(ctx, pool)
	if err != nil || ctx.Err() != nil {
		return false
	}
	return health.Gate(h, g.state.Baseline(pool)).Reason == ""
}

// current returns the pool worked on; setCurrent sets it (prefetch
// restores it after its peeks).
func (g *guard) current() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cur
}

func (g *guard) setCurrent(pool string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cur = pool
}

// stopped records that work on pool stopped during the run.
func (g *guard) stopped(pool, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ps := g.pools[pool]; ps != nil && ps.skip == "" {
		ps.skip = reason
	}
}

// check is mover.Options.Health for pool: between two batches the pool
// must still be ONLINE, without a scrub or resilver, without new errors
// since the start, and no command may have been slow.
func (g *guard) check(pool string) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		g.mu.Lock()
		ps := g.pools[pool]
		g.mu.Unlock()
		slowStop := func() error {
			if cmd := g.slowCmd(pool); cmd != "" {
				return &mover.PoolStopError{Pool: pool, Reason: "slow command", Err: fmt.Errorf("%s took more than %s", cmd, zfs.SlowCommand)}
			}
			return nil
		}
		if err := slowStop(); err != nil {
			return err
		}
		g.mu.Lock()
		failed := ps.failed
		g.mu.Unlock()
		if failed != nil {
			return failed
		}
		h, err := g.c.PoolHealth(ctx, pool)
		if ctx.Err() != nil {
			return nil // interrupted: the mover sees it itself
		}
		if err != nil {
			// Not a pool condition but a failure (zpool cannot run,
			// e.g. the ZFS packages were changed meanwhile): like at
			// the start (enter) the run fails, so it is no
			// *PoolStopError (those are warnings, exit 0).
			// The pool still gets no more work tonight.
			err = fmt.Errorf("cannot read pool health of %s: pool skipped tonight: %w", pool, err)
			g.mu.Lock()
			ps.failed = err
			g.mu.Unlock()
			g.stopped(pool, "pool health unknown")
			return err
		}
		if v := health.Gate(h, ps.start); v.Reason != "" {
			var detail error
			if len(v.Details) > 0 {
				detail = fmt.Errorf("%s", strings.Join(v.Details, ", "))
			}
			return &mover.PoolStopError{Pool: pool, Reason: v.Reason, Err: detail}
		}
		return slowStop()
	}
}
