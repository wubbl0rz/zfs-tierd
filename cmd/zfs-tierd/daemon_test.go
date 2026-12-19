package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/sdnotify"

	"zfs-tierd/internal/zfs"
)

// at returns 2026-12-04 hh:mm local time plus days.
func at(days, hh, mm int) time.Time {
	return time.Date(2026, 12, 4+days, hh, mm, 0, 0, time.Local)
}

func sched(t *testing.T, s string) config.Schedule {
	t.Helper()
	v, err := config.ParseSchedule(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestDue(t *testing.T) {
	night := sched(t, "02:00-06:00")
	cross := sched(t, "22:00-02:00")
	for _, tc := range []struct {
		name     string
		s        config.Schedule
		lastRun  time.Time
		now      time.Time
		deadline time.Time // zero: not due
	}{
		{"before window", night, time.Time{}, at(0, 1, 59), time.Time{}},
		{"at window start", night, time.Time{}, at(0, 2, 0), at(0, 6, 0)},
		{"started inside window", night, time.Time{}, at(0, 4, 30), at(0, 6, 0)},
		{"after window", night, time.Time{}, at(0, 6, 0), time.Time{}},
		{"already ran in this window", night, at(0, 2, 0), at(0, 3, 0), time.Time{}},
		{"ran yesterday", night, at(-1, 2, 0), at(0, 2, 0), at(0, 6, 0)},
		{"midnight crossing, evening", cross, time.Time{}, at(0, 23, 0), at(1, 2, 0)},
		{"midnight crossing, after midnight", cross, time.Time{}, at(1, 1, 0), at(1, 2, 0)},
		{"midnight crossing, ran before midnight", cross, at(0, 22, 0), at(1, 1, 0), time.Time{}},
		{"midnight crossing, after end", cross, time.Time{}, at(1, 2, 0), time.Time{}},
	} {
		got, ok := due(tc.s, tc.lastRun, tc.now)
		if ok != !tc.deadline.IsZero() || !got.Equal(tc.deadline) {
			t.Errorf("%s: due %v %v, want %v", tc.name, got, ok, tc.deadline)
		}
	}
	if n := night.NextStart(at(0, 2, 0)); !n.Equal(at(1, 2, 0)) {
		t.Errorf("NextStart at start: %v", n)
	}
	if n := night.NextStart(at(0, 1, 0)); !n.Equal(at(0, 2, 0)) {
		t.Errorf("NextStart before start: %v", n)
	}
	if n := cross.NextStart(at(1, 1, 0)); !n.Equal(at(1, 22, 0)) {
		t.Errorf("NextStart crossing: %v", n)
	}
}

func TestIdleStatus(t *testing.T) {
	for _, tc := range []struct {
		code int
		ran  bool
		want string
	}{
		{0, false, "idle, next run 02:00"},
		{0, true, "idle, next run 02:00"},
		{1, true, "idle, next run 02:00; last run failed"},
		{runSkipped, true, "idle, next run 02:00; last night skipped (lock held)"},
	} {
		if got := idleStatus(at(1, 2, 0), tc.code, tc.ran); got != tc.want {
			t.Errorf("%+v: %q", tc, got)
		}
	}
}

// fakeClock fires timers only when the test advances it. Every After call
// is reported on armed, so a test knows when the loop waits again.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []waiter
	armed   chan struct{}
}

type waiter struct {
	at time.Time
	ch chan time.Time
}

func newFakeClock(now time.Time) *fakeClock {
	return &fakeClock{now: now, armed: make(chan struct{}, 1000)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
	} else {
		c.waiters = append(c.waiters, waiter{c.now.Add(d), ch})
	}
	c.armed <- struct{}{}
	return ch
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
	var keep []waiter
	for _, w := range c.waiters {
		if !w.at.After(t) {
			w.ch <- t
		} else {
			keep = append(keep, w)
		}
	}
	c.waiters = keep
}

// harness runs a daemon with fakes.
type harness struct {
	t       *testing.T
	clock   *fakeClock
	sigs    chan os.Signal
	exit    chan int
	runs    chan time.Time  // deadline of every started run
	release chan int        // ends the running fake mover with a code
	recs    chan *zfs.Scope // scope of every recover pass
	mu      sync.Mutex
	cfg     *config.Config
	cfgErr  error
	logs    *logBuf
	// hang: the fake mover ignores cancellation.
	hang bool
	// lockHeld: another process holds the mover lock; locked: the daemon
	// holds it.
	lockHeld, locked bool
	// pending: an unfinished night at the start; corrections receives
	// whether the lock was held during each correction-only pass.
	pending     bool
	corrections chan bool
	// emergency: the daemon checks for emergency runs;
	// emergencies receives the deadline of every check and whether the
	// lock was held, emergencyRelease ends it.
	emergency        bool
	emergencies      chan emergencyCall
	emergencyRelease chan int
	// zone: the daemon reads the local time zone from it (nil: none).
	zone func() (zone, error)
	// markPath is the daemon's config marker, sum the fileSum of its
	// config.
	markPath string
	sum      string
	// zfsCheck: the daemon's precheck (nil: none).
	zfsCheck func(context.Context) (zfs.Versions, error)
	// metrics: the daemon's metrics endpoint (nil: none).
	metrics metricsServing
}

type emergencyCall struct {
	deadline time.Time
	locked   bool
}

func (h *harness) setLockHeld(v bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lockHeld = v
}

type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newHarness(t *testing.T, now time.Time, schedule string) *harness {
	h := &harness{t: t, clock: newFakeClock(now), sigs: make(chan os.Signal, 4), exit: make(chan int, 1),
		runs: make(chan time.Time, 10), release: make(chan int), recs: make(chan *zfs.Scope, 100), logs: &logBuf{},
		corrections: make(chan bool, 10), emergencies: make(chan emergencyCall, 10), emergencyRelease: make(chan int)}
	if schedule != "" {
		h.cfg = &config.Config{Schedule: sched(t, schedule), Datasets: []config.Dataset{{Name: "tank/a"}}}
	} else {
		h.cfgErr = &config.NotFoundError{Path: "/etc/zfs-tierd/config.yaml"}
	}
	return h
}

func (h *harness) setConfig(schedule string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cfgErr = err
	if err == nil {
		h.cfg = &config.Config{Schedule: sched(h.t, schedule), Datasets: []config.Dataset{{Name: "tank/a"}}}
	}
}

func (h *harness) start(n *sdnotify.Notifier) {
	d := &daemon{
		log:   slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		clock: h.clock, notify: n, recoverInterval: 5 * time.Minute, stopTimeout: 3 * time.Minute,
		load: func() (*config.Config, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.cfg, h.cfgErr
		},
		move: func(ctx context.Context, cfg *config.Config, deadline time.Time, status func(string)) int {
			h.runs <- deadline
			status("moving tiertest/data 412M / 1.50G")
			if h.hang {
				select {} // unkillable: ignores ctx
			}
			select {
			case code := <-h.release:
				return code
			case <-ctx.Done():
				return 0
			}
		},
		recover: func(_ context.Context, scope *zfs.Scope) { h.recs <- scope },
		pending: func(*config.Config) bool { return h.pending },
		correct: func(context.Context, *config.Config) int {
			h.mu.Lock()
			held := h.locked
			h.mu.Unlock()
			h.corrections <- held
			return 0
		},
		tryLock: func() (func(), error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.lockHeld || h.locked {
				return nil, lock.ErrLocked
			}
			h.locked = true
			return func() {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.locked = false
			}, nil
		},
	}
	d.zone = h.zone
	d.markPath = h.markPath
	d.configFile = func() (string, string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return "/c.yaml", h.sum
	}
	d.zfsCheck = h.zfsCheck
	if h.metrics != nil {
		d.metrics = h.metrics
	}
	if h.emergency {
		d.emergencyInterval = 5 * time.Minute
		d.emergency = func(ctx context.Context, _ *config.Config, deadline time.Time, status func(string)) int {
			h.mu.Lock()
			held := h.locked
			h.mu.Unlock()
			h.emergencies <- emergencyCall{deadline, held}
			select {
			case code := <-h.emergencyRelease:
				return code
			case <-ctx.Done():
				return 0
			}
		}
	}
	go func() { h.exit <- d.run(h.sigs) }()
	h.idle()
}

// idle waits until the loop armed its timer again.
func (h *harness) idle() {
	h.t.Helper()
	select {
	case <-h.clock.armed:
	case <-time.After(2 * time.Second):
		h.t.Fatalf("daemon loop did not wait again; log:\n%s", h.logs)
	}
	// Drain further arms of the same burst.
	for {
		select {
		case <-h.clock.armed:
		case <-time.After(20 * time.Millisecond):
			return
		}
	}
}

func (h *harness) advance(t time.Time) {
	h.clock.set(t)
	h.idle()
}

func (h *harness) signal(s os.Signal) {
	h.sigs <- s
}

func (h *harness) expectRun(deadline time.Time) {
	h.t.Helper()
	select {
	case d := <-h.runs:
		if !d.Equal(deadline) {
			h.t.Fatalf("run with deadline %v, want %v", d, deadline)
		}
	case <-time.After(2 * time.Second):
		h.t.Fatalf("no run started; log:\n%s", h.logs)
	}
}

func (h *harness) expectNoRun() {
	h.t.Helper()
	select {
	case d := <-h.runs:
		h.t.Fatalf("unexpected run (deadline %v); log:\n%s", d, h.logs)
	case <-time.After(50 * time.Millisecond):
	}
}

func (h *harness) recovers() int {
	n := 0
	for {
		select {
		case <-h.recs:
			n++
		default:
			return n
		}
	}
}

func (h *harness) expectExit(code int) {
	h.t.Helper()
	select {
	case c := <-h.exit:
		if c != code {
			h.t.Fatalf("exit %d, want %d; log:\n%s", c, code, h.logs)
		}
	case <-time.After(2 * time.Second):
		h.t.Fatalf("daemon did not exit; log:\n%s", h.logs)
	}
}

// One run per window: at the start of the window, not again in the same
// window, again the next night.
func TestDaemonSchedule(t *testing.T) {
	h := newHarness(t, at(0, 1, 0), "02:00-06:00")
	h.start(nil)
	select {
	case ps := <-h.recs:
		if ps == nil || len(ps.Datasets) != 1 || len(ps.Pools()) != 1 || !ps.Pools()["tank"] {
			t.Fatalf("initial recover scope: %v", ps)
		}
	default:
		t.Fatal("no initial recover")
	}
	h.expectNoRun()
	h.advance(at(0, 1, 59))
	h.expectNoRun()
	h.advance(at(0, 2, 0))
	h.expectRun(at(0, 6, 0))
	h.release <- 0
	h.idle()
	h.advance(at(0, 3, 0))
	h.expectNoRun()
	h.advance(at(1, 2, 0))
	h.expectRun(at(1, 6, 0))
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// A daemon restarted in the schedule after its night finished does not
// run that night again (the run history tells, chaos 2026-12-19); after
// a night stopped by the restart, or one of another night, it runs.
func TestDaemonRestartAfterNight(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  runlog.Run
		runs bool
	}{
		{"finished tonight", runlog.Run{Kind: runlog.KindNight, Started: at(0, 2, 0), Result: runlog.ResultOK}, false},
		{"failed tonight", runlog.Run{Kind: runlog.KindNight, Started: at(0, 2, 0), Result: runlog.ResultFailed, ExitCode: 1}, false},
		{"stopped tonight", runlog.Run{Kind: runlog.KindNight, Started: at(0, 2, 0), Result: runlog.ResultStopped}, true},
		{"last night", runlog.Run{Kind: runlog.KindNight, Started: at(-1, 2, 0), Result: runlog.ResultOK}, true},
		{"run-once tonight", runlog.Run{Kind: runlog.KindManual, Started: at(0, 2, 0), Result: runlog.ResultOK}, true},
		{"in the future", runlog.Run{Kind: runlog.KindNight, Started: at(0, 4, 0), Result: runlog.ResultOK}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, at(0, 3, 0), "02:00-06:00")
			h.cfg.StateDir = t.TempDir()
			tc.run.Ended = tc.run.Started.Add(time.Minute)
			if err := runlog.Append(h.cfg.StateDir, tc.run, at(0, 3, 0)); err != nil {
				t.Fatal(err)
			}
			h.start(nil)
			if tc.runs {
				h.expectRun(at(0, 6, 0))
				h.release <- 0
				h.idle()
			} else {
				h.expectNoRun()
				if !strings.Contains(h.logs.String(), "this night had its run before the restart") {
					t.Errorf("no note; log:\n%s", h.logs)
				}
				h.advance(at(1, 2, 0))
				h.expectRun(at(1, 6, 0))
				h.release <- 0
				h.idle()
			}
			h.signal(syscall.SIGTERM)
			h.expectExit(0)
		})
	}
}

// The mover lock is held (manual run-once) when the window starts: the
// daemon retries every 10 s inside the window, logs the wait once and
// runs as soon as the lock is free.
func TestDaemonLockRetry(t *testing.T) {
	h := newHarness(t, at(0, 1, 0), "02:00-06:00")
	h.setLockHeld(true)
	h.start(nil)
	h.advance(at(0, 2, 0))
	h.expectNoRun()
	for i := 1; i <= 3; i++ {
		h.advance(at(0, 2, 0).Add(time.Duration(i) * lockRetry))
		h.expectNoRun()
	}
	h.setLockHeld(false)
	h.advance(at(0, 2, 0).Add(4 * lockRetry))
	h.expectRun(at(0, 6, 0))
	logs := h.logs.String()
	if n := strings.Count(logs, "retrying until the schedule ends"); n != 1 {
		t.Errorf("wait logged %d times, want 1:\n%s", n, logs)
	}
	if !strings.Contains(logs, "mover lock is free now") {
		t.Errorf("start after the wait not logged:\n%s", logs)
	}
	h.release <- 0
	h.idle()
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// Held until the window ends: no run, logged, the next window runs.
func TestDaemonLockHeldAllWindow(t *testing.T) {
	h := newHarness(t, at(0, 5, 59), "02:00-06:00")
	h.setLockHeld(true)
	h.start(nil)
	h.expectNoRun()
	h.advance(at(0, 5, 59).Add(lockRetry))
	h.advance(at(0, 6, 0))
	h.expectNoRun()
	if !strings.Contains(h.logs.String(), "schedule ended, another zfs-tierd run still in progress") {
		t.Errorf("end of the wait not logged:\n%s", h.logs)
	}
	h.setLockHeld(false)
	h.advance(at(1, 2, 0))
	h.expectRun(at(1, 6, 0))
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// Started inside the window: run at once; started after it: wait.
func TestDaemonStartInsideWindow(t *testing.T) {
	h := newHarness(t, at(0, 4, 0), "02:00-06:00")
	h.start(nil)
	h.expectRun(at(0, 6, 0))
	h.signal(syscall.SIGTERM)
	h.expectExit(0)

	h = newHarness(t, at(0, 7, 0), "02:00-06:00")
	h.start(nil)
	h.expectNoRun()
	h.signal(syscall.SIGINT)
	h.expectExit(0)
}

func TestDaemonMidnightCrossing(t *testing.T) {
	h := newHarness(t, at(0, 21, 0), "22:00-02:00")
	h.start(nil)
	h.expectNoRun()
	h.advance(at(0, 22, 0))
	h.expectRun(at(1, 2, 0))
	h.release <- 0
	h.idle()
	h.advance(at(1, 1, 0)) // same window after midnight
	h.expectNoRun()
	h.advance(at(1, 22, 0))
	h.expectRun(at(2, 2, 0))
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// A reload into a window without a run starts one; a broken config keeps
// the old one.
func TestDaemonReload(t *testing.T) {
	h := newHarness(t, at(0, 7, 0), "02:00-06:00")
	h.start(nil)
	h.expectNoRun()
	h.setConfig("", errors.New("bad yaml"))
	h.signal(syscall.SIGHUP)
	h.idle()
	if !strings.Contains(h.logs.String(), "config reload failed: keeping the previous config") {
		t.Fatalf("no reload error:\n%s", h.logs)
	}
	h.expectNoRun()
	h.setConfig("06:30-09:00", nil)
	h.signal(syscall.SIGHUP)
	h.expectRun(at(0, 9, 0))
	// Reload during the run: no second run in this window.
	h.signal(syscall.SIGHUP)
	h.idle()
	h.release <- 0
	h.idle()
	h.expectNoRun()
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// Every failed reload names its fix, if the cause has one.
func TestDaemonReloadFix(t *testing.T) {
	h := newHarness(t, at(0, 7, 0), "02:00-06:00")
	h.start(nil)
	h.expectNoRun()
	for _, tc := range []struct {
		err error
		fix string
	}{
		{&config.InvalidError{Path: "/c.yaml", Err: errors.New("bad yaml")}, InvalidConfigFix},
		{&config.NotFoundError{Path: "/c.yaml"}, NoConfigFix},
		{&fsx.UnsafeError{What: "config file", Target: "/c.yaml", Path: "/c.yaml", Problem: "writable by others"}, UnsafeFlagHint},
		{errors.New("read /c.yaml: is a directory"), ""},
	} {
		h.setConfig("", tc.err)
		h.signal(syscall.SIGHUP)
		h.idle()
		want := fmt.Sprintf("msg=\"config reload failed: keeping the previous config\" err=%q", tc.err.Error())
		if tc.fix != "" {
			want += fmt.Sprintf(" fix=%q", tc.fix)
		}
		want += "\n"
		if !strings.Contains(h.logs.String(), want) {
			t.Errorf("want %s in\n%s", want, h.logs)
		}
	}
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// Recover passes run every interval, but not while the daemon's mover
// runs; right after a run one pass follows.
func TestDaemonRecoverLoop(t *testing.T) {
	h := newHarness(t, at(0, 1, 0), "02:00-06:00")
	h.start(nil)
	h.recovers()
	h.advance(at(0, 1, 5))
	if n := h.recovers(); n != 1 {
		t.Fatalf("recover passes after 5m: %d", n)
	}
	h.advance(at(0, 2, 0))
	h.expectRun(at(0, 6, 0))
	h.recovers() // the pass due before the run
	h.advance(at(0, 2, 30))
	if n := h.recovers(); n != 0 {
		t.Fatalf("recover ran while the mover runs: %d", n)
	}
	if !strings.Contains(h.logs.String(), "mover running: recover skipped") {
		t.Errorf("skip not logged:\n%s", h.logs)
	}
	h.release <- 1
	h.idle()
	if n := h.recovers(); n != 1 {
		t.Fatalf("recover passes after the run: %d", n)
	}
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// Without a valid config the daemon stays up, recovers, and starts
// moving after a reload with a valid config.
func TestDaemonRecoverOnly(t *testing.T) {
	h := newHarness(t, at(0, 3, 0), "")
	h.start(nil)
	if !strings.Contains(h.logs.String(), `msg="no config yet: /etc/zfs-tierd/config.yaml: recover-only until it is fixed" fix="zfs-tierd dataset"`) ||
		!strings.Contains(h.logs.String(), "config unreadable: recovering windows on all pools") {
		t.Fatalf("no recover-only error:\n%s", h.logs)
	}
	if ps := <-h.recs; ps != nil {
		t.Fatalf("recover-only scope: %v, want all (nil)", ps)
	}
	h.advance(at(0, 3, 5))
	if n := h.recovers(); n != 1 {
		t.Fatalf("recover passes in recover-only mode: %d", n)
	}
	h.expectNoRun()
	h.setConfig("02:00-06:00", nil)
	h.signal(syscall.SIGHUP)
	h.expectRun(at(0, 6, 0))
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// A mover that ignores cancellation (zfs rewrite hung in the kernel):
// the loop stays responsive, SIGTERM exits after stopTimeout with 1.
func TestDaemonHungMover(t *testing.T) {
	h := newHarness(t, at(0, 2, 0), "02:00-06:00")
	h.hang = true
	h.start(nil)
	h.expectRun(at(0, 6, 0))
	h.signal(syscall.SIGHUP) // still handled
	h.idle()
	if !strings.Contains(h.logs.String(), "config reloaded") {
		t.Fatalf("reload not handled:\n%s", h.logs)
	}
	h.advance(at(0, 2, 10)) // recover ticks are skipped, not blocked
	h.signal(syscall.SIGTERM)
	h.idle() // stop arms its timeout
	h.clock.set(at(0, 2, 14))
	h.expectExit(1)
	if !strings.Contains(h.logs.String(), "mover did not stop in time") {
		t.Errorf("no timeout error:\n%s", h.logs)
	}
}

// sd_notify: READY after the initial recover, STATUS lines, STOPPING.
func TestDaemonNotify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	n, err := sdnotify.Dial(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

	h := newHarness(t, at(0, 1, 0), "02:00-06:00")
	h.start(n)
	h.advance(at(0, 2, 0))
	h.expectRun(at(0, 6, 0))
	h.signal(syscall.SIGTERM)
	h.expectExit(0)

	var got []string
	buf := make([]byte, 4096)
	for {
		conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		k, err := conn.Read(buf)
		if err != nil {
			break
		}
		got = append(got, string(buf[:k]))
	}
	want := []string{"STATUS=recovering open windows", "READY=1", "STATUS=idle, next run 02:00",
		"STATUS=run started", "STATUS=moving tiertest/data 412M / 1.50G", "STOPPING=1", "STATUS=stopping"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("notifications:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A second daemon refuses to start; the lock sits next to the mover lock.
func TestDaemonSingleInstance(t *testing.T) {
	dir := t.TempDir()
	l, err := lock.TryLock(filepath.Join(dir, daemonLockName))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Unlock()
	var buf logBuf
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if code := cmdDaemon(log, nil, "", "", filepath.Join(dir, "lock"), time.Minute); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(buf.String(), "another zfs-tierd daemon is running") {
		t.Fatalf("log:\n%s", buf.String())
	}
}

var _ = io.Discard

// An unfinished night (crash, reboot) is corrected right after the
// start, outside the schedule window and under the mover lock; the
// scheduled run follows at its time.
func TestDaemonCorrectsUnfinishedNight(t *testing.T) {
	h := newHarness(t, at(0, 12, 0), "02:00-06:00")
	h.pending = true
	h.start(nil)
	select {
	case held := <-h.corrections:
		if !held {
			t.Error("correction ran without the mover lock")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no correction pass; log:\n%s", h.logs)
	}
	h.expectNoRun()
	h.advance(at(1, 2, 0))
	h.expectRun(at(1, 6, 0))
	if len(h.corrections) != 0 {
		t.Error("second correction pass")
	}
	h.release <- 0
	h.signal(syscall.SIGTERM)
	if code := <-h.exit; code != 0 {
		t.Errorf("exit %d", code)
	}
}

// A config broken at the start and fixed by a reload: the unfinished
// night is corrected right after the reload, not only at the next
// scheduled run. A later reload does not repeat it.
func TestDaemonCorrectsUnfinishedNightAfterReload(t *testing.T) {
	h := newHarness(t, at(0, 12, 0), "")
	h.pending = true
	h.start(nil)
	if len(h.corrections) != 0 {
		t.Fatal("correction without a config")
	}
	h.setConfig("02:00-06:00", nil)
	h.signal(syscall.SIGHUP)
	select {
	case held := <-h.corrections:
		if !held {
			t.Error("correction ran without the mover lock")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no correction pass after the reload; log:\n%s", h.logs)
	}
	h.idle()
	h.signal(syscall.SIGHUP)
	h.idle()
	if len(h.corrections) != 0 {
		t.Error("second correction pass after another reload")
	}
	h.expectNoRun()
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// No datasets (the package's default config): the daemon recovers on all
// pools, logs once that tiering is off (again at a reload that leaves it
// off) and never runs the mover, an emergency run or a correction, also
// inside the schedule window; a reload with datasets corrects the
// unfinished night and runs at once.
func TestDaemonOff(t *testing.T) {
	h := newHarness(t, at(0, 2, 0), "")
	h.cfg, h.cfgErr = &config.Config{}, nil
	h.pending, h.emergency = true, true
	h.start(nil)
	select {
	case ps := <-h.recs:
		if ps != nil {
			t.Fatalf("initial recover scope %v, want all pools", ps)
		}
	default:
		t.Fatal("no initial recover")
	}
	for i := 1; i <= 2; i++ {
		h.advance(at(0, 2, 5*i))
		h.expectNoRun()
	}
	if n := h.recovers(); n == 0 {
		t.Error("no recover passes while off")
	}
	if len(h.emergencies) > 0 || len(h.corrections) > 0 {
		t.Fatalf("emergency checks %d, corrections %d while off", len(h.emergencies), len(h.corrections))
	}
	offLog := `level=WARN msg="` + config.OffMsg + `" fix="` + config.OffFix + `"`
	if n := strings.Count(h.logs.String(), offLog); n != 1 {
		t.Errorf("off logged %d times, want 1:\n%s", n, h.logs)
	}
	h.signal(syscall.SIGHUP)
	h.idle()
	h.expectNoRun()
	if n := strings.Count(h.logs.String(), offLog); n != 2 {
		t.Errorf("off logged %d times after a reload, want 2:\n%s", n, h.logs)
	}
	h.setConfig("02:00-06:00", nil)
	h.signal(syscall.SIGHUP)
	h.idle()
	select {
	case <-h.corrections:
	case <-time.After(2 * time.Second):
		t.Fatalf("no correction of the unfinished night after the reload; log:\n%s", h.logs)
	}
	h.expectRun(at(0, 6, 0))
	h.release <- 0
	h.idle()
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}
