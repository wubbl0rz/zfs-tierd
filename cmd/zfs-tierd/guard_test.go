package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/health"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

const statusCmd = "zpool status -j --json-int tiertest-scrub"

func guardFor(t *testing.T, f *zfstest.Fake, save bool) (*guard, *bytes.Buffer, string) {
	t.Helper()
	dir := t.TempDir()
	var logs bytes.Buffer
	g := newGuard(slog.New(slog.NewTextHandler(&logs, nil)), &zfs.Client{R: f}, &config.Config{StateDir: dir}, save)
	return g, &logs, health.Path(dir)
}

func TestGuardGate(t *testing.T) {
	ctx := context.Background()
	for file, want := range map[string]string{
		"zpool-status-scrub-running.json": "scrub running",
		"zpool-status-resilver.json":      "resilver running",
		"zpool-status-degraded.json":      "pool DEGRADED",
		"zpool-status-scrub-paused.json":  "",
	} {
		f := zfstest.New(t)
		f.On(statusCmd, testdata(t, file))
		g, logs, state := guardFor(t, f, true)
		skip, bad := g.enter(ctx, "tiertest-scrub")
		if skip != want || bad {
			t.Errorf("%s: skip %q bad %v", file, skip, bad)
		}
		_, err := os.Stat(state)
		if (want == "") != (err == nil) {
			t.Errorf("%s: baseline saved only when the pool passes: %v", file, err)
		}
		if want != "" && !strings.Contains(logs.String(), `level=WARN msg="pool skipped tonight" pool=tiertest-scrub reason="`+want+`"`) {
			t.Errorf("%s: log %s", file, logs.String())
		}
		// Asked again for the next dataset: no second zpool status.
		g.enter(ctx, "tiertest-scrub")
		if n := strings.Count(strings.Join(f.Calls, "\n"), statusCmd); n != 1 {
			t.Errorf("%s: %d status calls", file, n)
		}
	}
}

// First run: the counters become the baseline (also with errors). Errors
// that go up afterwards skip the pool until the counters drop again
// (zpool clear); dry run never writes the state.
func TestGuardBaseline(t *testing.T) {
	ctx := context.Background()
	f := zfstest.New(t)
	f.On(statusCmd, testdata(t, "zpool-status-cksum.json"))
	g, _, state := guardFor(t, f, true)
	if skip, _ := g.enter(ctx, "tiertest-scrub"); skip != "" {
		t.Fatalf("first run with errors must be the baseline, got %q", skip)
	}
	if b, _ := os.ReadFile(state); !strings.Contains(string(b), `"checksum": 1280`) {
		t.Fatalf("state:\n%s", b)
	}
	clean := testdata(t, "zpool-status-scrub-paused.json") // same pool, counters 0
	// Baseline 0, now 1280: skipped, the baseline stays.
	f = zfstest.New(t)
	f.On(statusCmd, clean)
	g, _, state = guardFor(t, f, true)
	g.enter(ctx, "tiertest-scrub")
	before, _ := os.ReadFile(state)
	f2 := zfstest.New(t)
	f2.On(statusCmd, testdata(t, "zpool-status-cksum.json"))
	g2 := newGuard(slog.New(slog.DiscardHandler), &zfs.Client{R: f2}, &config.Config{StateDir: filepath.Dir(state)}, true)
	if skip, _ := g2.enter(ctx, "tiertest-scrub"); skip != health.NewErrorsReason {
		t.Fatalf("got %q", skip)
	}
	if after, _ := os.ReadFile(state); !bytes.Equal(before, after) {
		t.Fatal("baseline changed by a skipped run")
	}
	// Dry-run reads the baseline but never writes.
	g3 := newGuard(slog.New(slog.DiscardHandler), &zfs.Client{R: f2}, &config.Config{StateDir: filepath.Dir(state)}, false)
	if skip, _ := g3.enter(ctx, "tiertest-scrub"); skip != health.NewErrorsReason {
		t.Fatalf("dry run got %q", skip)
	}
	// zpool clear: counters back at 0, the pool runs again.
	f4 := zfstest.New(t)
	f4.On(statusCmd, clean)
	g4 := newGuard(slog.New(slog.DiscardHandler), &zfs.Client{R: f4}, &config.Config{StateDir: filepath.Dir(state)}, true)
	if skip, _ := g4.enter(ctx, "tiertest-scrub"); skip != "" {
		t.Fatalf("after clear: %q", skip)
	}
}

// Between batches: a scrub that started, new errors and a slow command
// stop the pool.
func TestGuardCheck(t *testing.T) {
	ctx := context.Background()
	f := zfstest.New(t)
	f.On(statusCmd, testdata(t, "zpool-status-scrub-paused.json"))
	g, logs, _ := guardFor(t, f, false)
	g.enter(ctx, "tiertest-scrub")
	check := g.check("tiertest-scrub")
	if err := check(ctx); err != nil {
		t.Fatal(err)
	}
	var ps *mover.PoolStopError
	for file, want := range map[string]string{
		"zpool-status-scrub-running.json": "scrub running",
		"zpool-status-cksum.json":         "new pool errors",
		"zpool-status-degraded.json":      "pool DEGRADED",
	} {
		f.On(statusCmd, testdata(t, file))
		if err := check(ctx); !errors.As(err, &ps) || ps.Reason != want {
			t.Errorf("%s: %v", file, err)
		}
	}
	// A slow command: no new zpool status needed to stop.
	f.On(statusCmd, testdata(t, "zpool-status-scrub-paused.json"))
	f.On("zpool sync tiertest-scrub", "")
	tr := g.c.R.(*zfs.TimedRunner)
	clock := time.Now()
	tr.Now = func() time.Time { clock = clock.Add(40 * time.Second); return clock }
	if _, err := g.c.R.Run(ctx, "zpool", "sync", "tiertest-scrub"); err != nil {
		t.Fatal(err)
	}
	if err := check(ctx); !errors.As(err, &ps) || ps.Reason != "slow command" || !strings.Contains(err.Error(), "zpool sync tiertest-scrub took more than 30s") {
		t.Fatalf("slow: %v", err)
	}
	if skip, _ := g.enter(ctx, "tiertest-scrub"); skip != "slow command" {
		t.Fatalf("next dataset: %q", skip)
	}
	if !strings.Contains(logs.String(), "zpool sync tiertest-scrub took 40s (limit 30s): pool tiertest-scrub skipped tonight") {
		t.Fatalf("log %s", logs.String())
	}
}

// A health read that fails mid-run (zpool cannot run) is a
// failure, not a pool condition: no *PoolStopError (those are warnings,
// exit 0) but a plain error the run counts as failed (ERROR, exit 1),
// like at the start. The pool gets no more work: later checks return the
// same error without asking zpool, later datasets are skipped.
func TestGuardCheckHealthUnreadable(t *testing.T) {
	ctx := context.Background()
	f := zfstest.New(t)
	f.On(statusCmd, testdata(t, "zpool-status-scrub-paused.json"))
	g, _, _ := guardFor(t, f, false)
	if skip, bad := g.enter(ctx, "tiertest-scrub"); skip != "" || bad {
		t.Fatalf("enter: %q %v", skip, bad)
	}
	check := g.check("tiertest-scrub")
	f.Fail(statusCmd, "zpool: error while loading shared libraries: libzfs.so.7")
	err := check(ctx)
	var ps *mover.PoolStopError
	if err == nil || errors.As(err, &ps) || !strings.Contains(err.Error(), "cannot read pool health of tiertest-scrub") {
		t.Fatalf("got %v", err)
	}
	f.On(statusCmd, testdata(t, "zpool-status-scrub-paused.json"))
	n := len(f.Calls)
	if err2 := check(ctx); err2 == nil || err2.Error() != err.Error() || len(f.Calls) != n {
		t.Fatalf("second check: %v, calls %q", err2, f.Calls[n:])
	}
	if skip, bad := g.enter(ctx, "tiertest-scrub"); skip != "pool health unknown" || bad {
		t.Fatalf("next dataset: %q %v", skip, bad)
	}
}

// The correction of an unfinished night and the moves after it share
// the guard: a pool stopped during the correction (here a slow command,
// which no error counter shows) gets no windows from the same run.
func TestRunnerKeepsPendingStop(t *testing.T) {
	ctx := context.Background()
	old := leaseAccess
	leaseAccess = func() error { return nil }
	defer func() { leaseAccess = old }()
	f := zfstest.New(t)
	f.On(statusCmd, testdata(t, "zpool-status-scrub-paused.json"))
	f.On("zfs version", testdata(t, "zfs-version.txt"))
	f.OnReceived("")
	g, logs, _ := guardFor(t, f, true)
	if skip, _ := g.enter(ctx, "tiertest-scrub"); skip != "" {
		t.Fatalf("enter: %q", skip)
	}
	g.slow("zpool sync tiertest-scrub", 3*time.Minute) // during correctPending
	cfg := &config.Config{StateDir: t.TempDir()}
	r, ok := newRunner(ctx, slog.New(slog.NewTextHandler(logs, nil)), nil, &zfs.Client{R: f}, cfg, g,
		time.Now(), time.Now().Add(time.Hour), nil, nil, false)
	if !ok {
		t.Fatalf("newRunner failed:\n%s", logs)
	}
	if pd := r.plan(ctx, config.Dataset{Name: "tiertest-scrub/data"}); pd != nil {
		t.Fatalf("planned a dataset of the stopped pool:\n%s", logs)
	}
}

// A health read cut short by SIGTERM is no failure: no ERROR, the pool is
// left for this run without a failed row (otherwise
// every daemon stop would log "cannot read pool health; pool skipped").
func TestGuardInterrupted(t *testing.T) {
	f := zfstest.New(t)
	f.Fail(statusCmd, "signal: terminated")
	g, logs, _ := guardFor(t, f, true)
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(stopSignal{syscall.SIGTERM})
	if skip, bad := g.enter(ctx, "tiertest-scrub"); skip != "interrupted" || bad {
		t.Errorf("skip %q bad %v", skip, bad)
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("log:\n%s", logs.String())
	}
}

// peek, used before a run inventories its pools up front, answers the
// gate without deciding it: nothing logged, no baseline stored. enter
// then gates the pool as before.
func TestGuardPeek(t *testing.T) {
	ctx := context.Background()
	for file, want := range map[string]string{
		"zpool-status-scrub-running.json": "scrub running",
		"zpool-status-degraded.json":      "pool DEGRADED",
		"zpool-status-scrub-paused.json":  "",
	} {
		f := zfstest.New(t)
		f.On(statusCmd, testdata(t, file))
		g, logs, state := guardFor(t, f, true)
		if ok := g.peek(ctx, "tiertest-scrub"); ok != (want == "") {
			t.Errorf("%s: peek %v", file, ok)
		}
		if _, err := os.Stat(state); err == nil || logs.Len() > 0 {
			t.Errorf("%s: peek stored a baseline (%v) or logged:\n%s", file, err, logs)
		}
		if skip, bad := g.enter(ctx, "tiertest-scrub"); skip != want || bad {
			t.Errorf("%s: enter after peek: skip %q bad %v", file, skip, bad)
		}
		if want != "" && !strings.Contains(logs.String(), `level=WARN msg="pool skipped tonight" pool=tiertest-scrub reason="`+want+`"`) {
			t.Errorf("%s: log %s", file, logs.String())
		}
	}
	// A health read that fails is still a failure of enter (the dataset
	// fails, exit 1), not a skip decided by peek.
	f := zfstest.New(t)
	f.Fail(statusCmd, "boom")
	g, logs, _ := guardFor(t, f, true)
	if g.peek(ctx, "tiertest-scrub") || logs.Len() > 0 {
		t.Errorf("failing read: peek passed or logged:\n%s", logs)
	}
	if skip, bad := g.enter(ctx, "tiertest-scrub"); skip != "pool health unknown" || !bad {
		t.Errorf("failing read: enter %q %v", skip, bad)
	}
	// A slow command after a peek counts for the peeked pool.
	g.setCurrent("other")
	g.peek(ctx, "tiertest-scrub")
	g.slow("zpool sync tiertest-scrub", time.Minute)
	if g.slowCmd("tiertest-scrub") == "" || g.slowCmd("other") != "" {
		t.Errorf("slow command not on the peeked pool")
	}
}

// The up-front inventory leaves a pool the gate would skip, or whose
// rewrite flags cannot be read, alone (no zdb, nothing logged, nothing
// shown): runner.plan handles it as before.
func TestPrefetchLeavesPoolAlone(t *testing.T) {
	ctx := context.Background()
	for file, featureFails := range map[string]bool{
		"zpool-status-scrub-running.json": false,
		"zpool-status-scrub-paused.json":  true,
	} {
		f := zfstest.New(t)
		f.On(statusCmd, testdata(t, file))
		feature := "zpool get -H -o value feature@physical_rewrite tiertest-scrub"
		if featureFails {
			f.Fail(feature, "boom")
		}
		g, logs, _ := guardFor(t, f, true)
		var shown bytes.Buffer
		cfg := &config.Config{Datasets: []config.Dataset{{Name: "tiertest-scrub/data"}, {Name: "tiertest-scrub/media"}}}
		cfg.RewriteFlags.Physical = "auto"
		r := &runner{log: g.log, out: ui.New(&shown, &shown, true, false, false), cfg: cfg, g: g, c: g.c,
			env: mover.NewEnv(g.c, g.log), status: func(string) {}, deadline: time.Now().Add(time.Hour),
			caps: rewrite.Capabilities{Physical: true}}
		r.env.Datasets = cfg.Datasets
		r.total = newRunTotal(cfg.Names())
		g.setCurrent("before")
		r.prefetch(ctx, cfg.Datasets)
		for _, c := range f.Calls {
			if c != statusCmd && c != feature {
				t.Errorf("%s: unexpected call %s", file, c)
			}
		}
		if logs.Len() > 0 || shown.Len() > 0 {
			t.Errorf("%s: logged or shown:\n%s\n%q", file, logs, shown.String())
		}
		if g.current() != "before" {
			t.Errorf("%s: current pool %q after prefetch", file, g.current())
		}
		if p := r.total.pos("tiertest-scrub/data", 0, time.Now()); p.Total != 0 || p.Approx {
			t.Errorf("%s: total %+v", file, *p)
		}
	}
}

// move and pin plan without the lock (--dry-run, the overview before
// the question): an open window while a run holds the lock is that
// run's, not one left by a crash: no recover fix, exit 1 like the move
// itself (chaos 2026-12-19). Without a run it stays "window still open".
func TestPlanRunWindow(t *testing.T) {
	ctx := context.Background()
	lockPath := filepath.Join(t.TempDir(), "lock")
	for _, held := range []bool{true, false} {
		f := zfstest.New(t)
		f.On(statusCmd, testdata(t, "zpool-status-scrub-paused.json"))
		f.On("zfs get -j -p type,special_small_blocks,mountpoint,"+zfs.PropWindow+" tiertest-scrub/data",
			zfstest.DatasetJSON("tiertest-scrub/data", "type\tfilesystem\t-\nspecial_small_blocks\t0\tlocal\n"+
				"mountpoint\t/tiertest-scrub/data\tdefault\n"+zfs.PropWindow+"\t/var/lib/zfs-tierd/w.json\tlocal\n"))
		g, logs, _ := guardFor(t, f, false)
		r := &runner{log: slog.New(slog.NewTextHandler(logs, nil)), c: &zfs.Client{R: f}, cfg: &config.Config{}, g: g,
			env: mover.NewEnv(&zfs.Client{R: f}, slog.New(slog.NewTextHandler(logs, nil))), dry: true, lockPath: lockPath,
			flagsByPool: map[string]rewrite.Flags{"tiertest-scrub": {}}, status: func(string) {}, target: &mover.Target{}}
		var l interface{ Unlock() error }
		if held {
			lk, err := lock.TryLock(lockPath)
			if err != nil {
				t.Fatal(err)
			}
			l = lk
		}
		if pd := r.plan(ctx, config.Dataset{Name: "tiertest-scrub/data"}); pd != nil || r.failed != 1 {
			t.Fatalf("held %v: planned %v, failed %d\n%s", held, pd != nil, r.failed, logs)
		}
		s := logs.String()
		if held && (!strings.Contains(s, `level=ERROR msg="`+runBusyPlanMsg+`" dataset=tiertest-scrub/data`) ||
			strings.Contains(s, "recover") || len(r.held) != 1 || r.held[0].Status != "skipped: run in progress" || r.busy != 1) {
			t.Errorf("window of a run in progress: %+v\n%s", r.held, s)
		}
		if busyOnly(r, nil) != held {
			t.Errorf("held %v: overview left out %v", held, !held)
		}
		if !held && !strings.Contains(s, `msg="window still open"`) {
			t.Errorf("window left open, no run:\n%s", s)
		}
		if l != nil {
			l.Unlock()
		}
	}
}
