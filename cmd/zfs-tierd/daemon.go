package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/metrics"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/sdnotify"
	"zfs-tierd/internal/zfs"
)

const (
	// DefaultRecoverInterval: how often the daemon closes windows left
	// open by a crashed manual run. An open window sends all
	// writes to the HDDs, so it should not stay open long; one check
	// costs a single `zfs get`.
	DefaultRecoverInterval = 5 * time.Minute
	// daemonLockName is the single-instance lock, next to the mover lock.
	daemonLockName = "zfs-tierd-daemon.lock"
	// recoverTimeout bounds one recover pass of the loop.
	recoverTimeout = 2 * time.Minute
	// stopTimeout bounds the wait for a cancelled mover (closing its
	// window takes at most the mover's zpool sync of 30 s plus its
	// closeTimeout of 2 min) and must stay below TimeoutStopSec= of
	// zfs-tierd.service (5 min).
	stopTimeout = 3 * time.Minute
	// lockRetry: while another process (a manual run-once) holds the
	// mover lock at the start of a schedule window, the daemon tries
	// again this often until the window ends. A TryLock is one flock call.
	lockRetry = 10 * time.Second
)

// runSkipped is the result of a window without a run because another
// process held the mover lock until the window ended.
const runSkipped = -1

// daemonClock is time for the daemon; tests use a fake one.
type daemonClock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// daemon is the long-running scheduler: it runs the mover once
// per schedule window and closes windows left open by crashed manual runs.
// All decisions happen in loop; the mover and the recover passes run in
// goroutines, so signals are handled even while one of them hangs.
type daemon struct {
	log    *slog.Logger
	clock  daemonClock
	notify *sdnotify.Notifier
	// load reads the config.
	load func() (*config.Config, error)
	// tryLock takes the mover lock without blocking (lock.ErrLocked if
	// another process holds it); the run releases it when done.
	tryLock func() (unlock func(), err error)
	// move runs the mover until deadline (recover, moveAll) while the
	// loop holds the mover lock. It returns the exit code of run-once.
	move func(ctx context.Context, cfg *config.Config, deadline time.Time, status func(string)) int
	// recover closes open windows on pools (nil: all pools) unless a
	// mover holds the lock.
	recover func(ctx context.Context, scope *zfs.Scope)
	// pending reports an unfinished night (nil: never); correct runs its
	// correction (correctPending) while the loop holds the mover lock.
	// The daemon does this right after its start, outside the schedule
	// window too: a crash or reboot must not leave the window blocks of
	// that night on the HDDs until the next night.
	pending         func(cfg *config.Config) bool
	correct         func(ctx context.Context, cfg *config.Config) int
	recoverInterval time.Duration
	stopTimeout     time.Duration
	// emergency checks the special class fill of the config's pools
	// and runs an emergency run where it is due, while the
	// loop holds the mover lock, outside the schedule window; deadline
	// is the start of the next window. nil: never. It returns the exit
	// code of the runs (0 if none ran).
	emergency         func(ctx context.Context, cfg *config.Config, deadline time.Time, status func(string)) int
	emergencyInterval time.Duration
	// zone reads the local time zone (loadZone), nil: the clock's times
	// are taken as they are. setLocal makes a new zone the process's
	// (time.Local), for the mover and the log; nil: not.
	zone     func() (zone, error)
	setLocal func(*time.Location)
	// cur is the zone in use; zoneWait the key of a changed zone waiting
	// for the end of the window, zoneErr the last error of zone.
	cur      zone
	zoneWait string
	zoneErr  string
	// zfsCheck is the precheck (waitZFS); nil: none.
	zfsCheck func(ctx context.Context) (zfs.Versions, error)
	// configFile returns the config's path and fileSum (nil: none).
	configFile func() (path, sum string)
	// mark is the config file read last; markPath tells status and
	// the commands about it ("": nowhere).
	mark     configMark
	markPath string
	// metrics serves /metrics of the config in use (nil: never).
	metrics metricsServing
}

// metricsServing is the daemon's metrics endpoint (metricsServer).
type metricsServing interface {
	// apply serves the metrics of cfg (nil: off) at its metrics.listen.
	apply(cfg *config.Config)
	close()
}

// cmdDaemon runs the daemon until SIGTERM/SIGINT.
func cmdDaemon(log *slog.Logger, c *zfs.Client, cfgPath, stateDir, lockPath string, interval time.Duration) int {
	// Before the lock: a command that sees it held may send SIGHUP.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)

	dl := filepath.Join(filepath.Dir(lockPath), daemonLockName)
	l, err := lock.TryLock(dl)
	if errors.Is(err, lock.ErrLocked) {
		log.Error("another zfs-tierd daemon is running: not starting", "lock", dl)
		return 1
	}
	if err != nil {
		log.Error("cannot take daemon lock", "err", err)
		return 1
	}
	defer l.Unlock()

	n, err := sdnotify.FromEnv()
	if err != nil {
		log.Warn("systemd notification disabled", "err", err)
	}
	defer n.Close()

	watch := &poolWatch{}
	mark := metricsMarkPath(lockPath)
	d := &daemon{
		log: log, clock: realClock{}, notify: n,
		recoverInterval: interval, stopTimeout: stopTimeout,
		load: func() (*config.Config, error) {
			warnBinary(log)
			return readConfig(cfgPath, stateDir)
		},
		tryLock: func() (func(), error) {
			l, err := lock.TryLock(lockPath)
			if err != nil {
				return nil, err
			}
			return func() { l.Unlock() }, nil
		},
		move: func(ctx context.Context, cfg *config.Config, deadline time.Time, status func(string)) int {
			return daemonRun(ctx, log, c, cfg, lockPath, deadline, status)
		},
		recover: func(ctx context.Context, scope *zfs.Scope) { daemonRecover(ctx, log, c, lockPath, scope, watch) },
		pending: hasPending,
		correct: func(ctx context.Context, cfg *config.Config) int {
			return daemonCorrect(ctx, log, c, cfg)
		},
		emergency: func(ctx context.Context, cfg *config.Config, deadline time.Time, status func(string)) int {
			return emergencyCheck(ctx, log, c, cfg, deadline, status)
		},
		emergencyInterval: emergencyInterval(),
		zone:              loadZone,
		setLocal:          func(l *time.Location) { time.Local = l },
		configFile:        func() (string, string) { return configFileSum(cfgPath) },
		markPath:          configMarkPath(lockPath),
		zfsCheck:          func(ctx context.Context) (zfs.Versions, error) { return c.Check(ctx, zfsProbe) },
		metrics: newMetricsServer(log, mark, func(ctx context.Context, cfg *config.Config) []byte {
			return metrics.Format(gatherMetrics(ctx, log, c, cfg, time.Now()))
		}),
	}
	return d.run(sigs)
}

// daemonRun is one scheduled mover run: like run-once, but the window,
// the config and the mover lock come from the daemon.
func daemonRun(ctx context.Context, log *slog.Logger, c *zfs.Client, cfg *config.Config, lockPath string,
	deadline time.Time, status func(string)) (code int) {
	s, ctx, log := newRunSum(ctx, log, runlog.KindNight, "daemon")
	s.begin(ctx, cfg, nil)
	defer func() { s.end(ctx, code) }()
	logMetricsFindings(ctx, log, cfg, lockPath, slog.LevelError)
	logConfigFindings(ctx, log, cfg, lockPath)
	if n, err := c.Recover(ctx, log, check.Scope(cfg), nil); err != nil {
		log.Error("recover failed: not moving anything", "closed", n, "err", err)
		return 1
	}
	if !selfTest(log) {
		return 1
	}
	g := newGuard(log, c, cfg, true)
	if hasPending(cfg) {
		status("correcting unfinished nights")
		code = correctPending(ctx, log, nil, c, cfg, g)
	}
	code = max(code, correctMarked(ctx, log, nil, c, cfg, g))
	return max(code, moveAll(ctx, log, nil, c, cfg, g, code, time.Now(), deadline, status))
}

// daemonCorrect corrects an unfinished night at the daemon's start:
// the rest of that night's run, so its lines are run=night. What it
// brings back counts in the metrics.
func daemonCorrect(ctx context.Context, log *slog.Logger, c *zfs.Client, cfg *config.Config) int {
	log = runLog(log, runlog.KindNight)
	if !selfTest(log) {
		return 1
	}
	s := &runSum{log: log}
	defer s.saveCorrected(cfg.StateDir)
	return correctPending(context.WithValue(ctx, sumKey{}, s), log, nil, c, cfg, nil)
}

// daemonRecover is one pass of the recover loop: close the
// open windows of scope (nil: all) if no mover holds the lock. Closed
// windows are logged as warnings, windows it does not close once.
func daemonRecover(ctx context.Context, log *slog.Logger, c *zfs.Client, lockPath string, scope *zfs.Scope, watch *poolWatch) {
	l, err := lock.TryLock(lockPath)
	if errors.Is(err, lock.ErrLocked) {
		log.Debug(recoverBusyMsg)
		return
	}
	if err != nil {
		log.Error("cannot take the mover lock", "err", err)
		return
	}
	defer l.Unlock()
	watch.check(ctx, log, c, scope.Pools())
	if n, err := c.Recover(ctx, log, scope, &watch.reported); err != nil {
		log.Error("recover failed", "closed", n, "err", err)
	}
}

// poolWatch remembers the pools the recover passes cannot look into (not
// imported, SUSPENDED), so the loop logs a change once
// instead of a warning every interval.
type poolWatch struct {
	mu      sync.Mutex
	last    map[string]string // pool → state
	lastErr string
	// reported: the windows recover leaves open (not configured,
	// invalid journal), logged once.
	reported zfs.Reported
}

// check runs zfs.UnreachablePools and logs what changed since the last
// pass: a new or changed pool as a warning, a pool that is back as info
// (this pass recovers its windows), a failing check once per message.
func (w *poolWatch) check(ctx context.Context, log *slog.Logger, c *zfs.Client, pools map[string]bool) {
	unreach, err := c.UnreachablePools(ctx, pools)
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		if err.Error() != w.lastErr {
			log.Warn("cannot check whether the pools are imported and readable", "err", err)
			w.lastErr = err.Error()
		}
		return
	}
	w.lastErr = ""
	now := map[string]string{}
	for _, u := range unreach {
		now[u.Pool] = u.State
		if w.last[u.Pool] != u.State {
			log.Warn(u.Msg(), "pool", u.Pool, "state", u.State)
		}
	}
	for p := range w.last {
		if _, still := now[p]; !still {
			log.Info("pool is back, recovering its windows", "pool", p)
		}
	}
	w.last = now
}

// due reports whether a run must start at now: now lies inside a schedule
// window and no run started in that window yet (lastRun before its start).
// deadline is the end of the window.
func due(s config.Schedule, lastRun, now time.Time) (deadline time.Time, ok bool) {
	start, end, inside := s.Window(now)
	if !inside || !lastRun.Before(start) {
		return time.Time{}, false
	}
	return end, true
}

// lastNight is the start and exit code of the last night run in the
// history that was not stopped: a daemon restarted in the schedule does
// not run that night again, one stopped during its run goes on. A start
// in the future (the clock went back) does not count.
func lastNight(log *slog.Logger, cfg *config.Config, now time.Time) (time.Time, int) {
	if cfg == nil {
		return time.Time{}, 0
	}
	runs, err := runlog.Load(cfg.StateDir)
	if err != nil {
		log.Debug("cannot read the run history", "err", err)
	}
	for i := len(runs) - 1; i >= 0; i-- {
		r := runs[i]
		if r.Kind == runlog.KindNight && r.Result != runlog.ResultStopped && !r.Started.After(now) {
			return r.Started, r.ExitCode
		}
	}
	return time.Time{}, 0
}

// inWindow reports whether now lies inside a window of s.
func inWindow(s config.Schedule, now time.Time) bool {
	_, _, inside := s.Window(now)
	return inside
}

// run starts the daemon: load the config, recover, signal readiness,
// then loop until SIGTERM/SIGINT. It returns the exit code.
func (d *daemon) run(sigs <-chan os.Signal) int {
	defer d.removeMark()
	d.cur = zone{name: "Local"}
	if d.zone != nil {
		// The time package read the same at the start (time.Local).
		if z, err := d.zone(); err == nil {
			d.cur = z
		} else {
			d.log.Debug("cannot read the local time zone", "err", err)
		}
	}
	if code, stop := d.waitZFS(sigs); stop {
		return code
	}
	cfg, err := d.loadConfig(nil)
	if err != nil {
		// Crash safety must not depend on a valid config.
		d.log.Error(err.Error()+": recover-only until it is fixed", fixAttrs(err)...)
		d.log.Warn("config unreadable: recovering windows on all pools")
		cfg = nil
	}
	if d.metrics != nil {
		d.metrics.apply(cfg)
		defer d.metrics.close()
	}
	// Recovery before readiness: smbd, nfs and guests wait for it.
	d.notify.Status("recovering open windows")
	ctx, cancel := context.WithTimeout(context.Background(), recoverTimeout)
	d.recover(ctx, scope(cfg))
	cancel()
	switch {
	case cfg == nil:
	case cfg.Off():
		d.log.Info("daemon started", "version", version, "datasets", 0, "recover_interval", d.recoverInterval)
		d.logOff()
	default:
		d.log.Info("daemon started", "version", version, "schedule", cfg.Schedule.String(), "time_zone", d.cur.describe(d.now()),
			"datasets", len(cfg.Datasets), "recover_interval", d.recoverInterval)
	}
	d.notify.Ready()
	return d.loop(cfg, sigs)
}

// logOff is logged by the daemon at its start and at every reload
// while no dataset is configured, a warning like check's.
func (d *daemon) logOff() { d.log.Warn(config.OffMsg, "fix", config.OffFix) }

// scope returns what recover may close: the windows of the datasets of
// cfg, all (nil) without a config or without datasets (a window left
// open by a crash must not stay open because its dataset was removed).
func scope(cfg *config.Config) *zfs.Scope {
	if cfg == nil || cfg.Off() {
		return nil
	}
	return check.Scope(cfg)
}

// active reports whether cfg lets the daemon move anything: a valid
// config with datasets.
func active(cfg *config.Config) bool { return cfg != nil && !cfg.Off() }

func (d *daemon) loop(cfg *config.Config, sigs <-chan os.Signal) int {
	var (
		running, recovering bool
		runCancel           context.CancelFunc
		runDone             = make(chan int, 1)
		recDone             = make(chan struct{}, 1)
		lastRun             time.Time // start of the last run (or skip)
		lastCode            int
		nextRecover         = d.now().Add(d.recoverInterval)
		loggedNext          time.Time
		// lockWait: the current window is due, but another process holds
		// the mover lock; retry at retryAt.
		lockWait bool
		retryAt  time.Time
		// startPending: correct an unfinished night first.
		startPending = active(cfg) && d.pending != nil && d.pending(cfg)
		// emergencyJob: the running job is an emergency check,
		// not a scheduled run: its exit code is not the last
		// run's. nextEmergency is the time of the next check.
		emergencyJob  bool
		nextEmergency = d.now().Add(d.emergencyInterval)
		// hup: a SIGHUP arrived, reload at the top of the loop.
		hup bool
	)
	lastRun, lastCode = lastNight(d.log, cfg, d.now())
	if now := d.now(); active(cfg) && !lastRun.IsZero() {
		if _, ok := due(cfg.Schedule, lastRun, now); !ok && inWindow(cfg.Schedule, now) {
			d.log.Info("this night had its run before the restart: next run in tomorrow's schedule",
				"last_run", lastRun.Format(logx.Minute))
		}
	}
	for {
		reloaded := false
		prev := cfg
		if hup {
			hup = false
			var correct bool
			if cfg, correct, reloaded = d.reload(cfg); correct {
				startPending = true
			}
		}
		now, switched := d.checkZone(cfg, d.now(), running || recovering || lockWait)
		if reloaded {
			d.logReloaded(prev, cfg, now)
			if d.metrics != nil {
				d.metrics.apply(cfg)
			}
		}
		if switched && active(cfg) {
			// In the new zone now may lie in a window again whose night
			// already had its run (a run that started less than a day
			// minus the window length ago).
			if start, end, inside := cfg.Schedule.Window(now); inside && !lastRun.IsZero() && now.Sub(lastRun) < 24*time.Hour-end.Sub(start) {
				lastRun = now
				d.log.Info("this night had its run before the time zone change: next run in tomorrow's schedule")
			}
		}
		// A wall clock that jumped back (RTC ahead at boot, then NTP)
		// leaves lastRun in the future; it would suppress every run until
		// the clock passes it. Round(0) compares wall clocks, not
		// the monotonic readings.
		if lastRun.Round(0).After(now.Round(0)) {
			d.log.Warn("the clock went back since the last run: treating the last run as now",
				"last_run", lastRun.Format(logx.Second), "now", now.Format(logx.Second))
			lastRun = now
		}
		if !now.Before(nextRecover) {
			nextRecover = now.Add(d.recoverInterval)
			switch {
			case running:
				// The daemon's own mover holds the lock; its windows
				// are legitimate.
				d.log.Debug("mover running: recover skipped")
			case !recovering:
				recovering = true
				ps := scope(cfg)
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), recoverTimeout)
					defer cancel()
					d.recover(ctx, ps)
					recDone <- struct{}{}
				}()
			}
		}
		// An unfinished night (crash, reboot) is corrected right after
		// the start, before any scheduled run.
		if active(cfg) && startPending && !running && !recovering {
			startPending = false
			unlock, err := d.tryLock()
			switch {
			case errors.Is(err, lock.ErrLocked):
				d.log.Info("another zfs-tierd run is in progress: it corrects the unfinished night")
			case err != nil:
				d.log.Error("cannot take the mover lock: unfinished night corrected at the next run", "err", err)
			default:
				running = true
				var ctx context.Context
				ctx, runCancel = context.WithCancel(context.Background())
				c := cfg
				d.notify.Status("correcting an unfinished night")
				go func() {
					code := d.correct(ctx, c)
					unlock()
					runDone <- code
				}()
			}
		}
		// A recover pass holds the mover lock briefly: start the run
		// after it, so the run does not see its own daemon as a holder.
		if active(cfg) && !running && !recovering && !now.Before(retryAt) {
			deadline, ok := due(cfg.Schedule, lastRun, now)
			var unlock func()
			var err error
			if ok {
				unlock, err = d.tryLock()
			}
			switch {
			case !ok && lockWait:
				lockWait = false
				lastRun, lastCode = now, runSkipped
				d.log.Warn("schedule ended, another zfs-tierd run still in progress: no run tonight")
			case !ok:
			case errors.Is(err, lock.ErrLocked):
				if !lockWait {
					lockWait = true
					d.log.Warn("another zfs-tierd run is in progress: retrying until the schedule ends",
						"every", lockRetry, "until", deadline.Format(logx.Minute))
				}
				retryAt = now.Add(lockRetry)
			case err != nil:
				lockWait = false
				lastRun, lastCode = now, 1
				d.log.Error("cannot take the mover lock: no run tonight", "err", err)
			default:
				if lockWait {
					lockWait = false
					d.log.Info("mover lock is free now, starting the run")
				}
				running, lastRun = true, now
				var ctx context.Context
				ctx, runCancel = context.WithCancel(context.Background())
				c := cfg
				d.notify.Status("run started")
				go func() {
					code := d.move(ctx, c, deadline, func(s string) { d.notify.Status(s) })
					unlock()
					runDone <- code
				}()
			}
		}

		// Emergency check: outside the schedule window, when
		// nothing else runs; a lock held by another process (run-once,
		// move) skips it until the next check.
		if active(cfg) && d.emergency != nil && cfg.Emergency.IsEnabled() && !running && !recovering && !lockWait &&
			!now.Before(nextEmergency) {
			nextEmergency = now.Add(d.emergencyInterval)
			_, _, inside := cfg.Schedule.Window(now)
			var unlock func()
			var err error
			if !inside {
				unlock, err = d.tryLock()
			}
			switch {
			case inside:
			case errors.Is(err, lock.ErrLocked):
				d.log.Debug("mover lock held: emergency check skipped")
			case err != nil:
				d.log.Error("cannot take the mover lock: emergency check skipped", "err", err)
			default:
				running, emergencyJob = true, true
				var ctx context.Context
				ctx, runCancel = context.WithCancel(context.Background())
				c := cfg
				deadline := cfg.Schedule.NextStart(now)
				go func() {
					code := d.emergency(ctx, c, deadline, func(s string) { d.notify.Status(s) })
					unlock()
					runDone <- code
				}()
			}
		}

		wake := nextRecover
		// (A running job or recover pass, or the wait for the lock, wakes
		// the loop when it ends; the check follows then.)
		if active(cfg) && d.emergency != nil && cfg.Emergency.IsEnabled() && !running && !recovering && !lockWait &&
			nextEmergency.Before(wake) {
			wake = nextEmergency
		}
		switch {
		case cfg == nil:
			d.notify.Status("recover-only: config error")
		case cfg.Off():
			d.notify.Status("off: no datasets configured (zfs-tierd dataset add DATASET)" + d.invalidStatus())
		case lockWait:
			if retryAt.Before(wake) {
				wake = retryAt
			}
			d.notify.Status("waiting for the mover lock (run-once active?)")
		case !running:
			next := cfg.Schedule.NextStart(now)
			if next.Before(wake) {
				wake = next
			}
			if !recovering {
				d.notify.Status(idleStatus(next, lastCode, !lastRun.IsZero()) + d.invalidStatus())
				if !next.Equal(loggedNext) {
					loggedNext = next
					d.log.Info("waiting for the schedule", "next_run", next.Format(logx.Minute))
				}
			}
		}
		timer := d.clock.After(wake.Sub(now))

		select {
		case <-timer:
		case code := <-runDone:
			running = false
			if emergencyJob {
				emergencyJob = false
			} else {
				lastCode = code
			}
			runCancel()
			// Close what a failed run may have left open (ErrCloseWindow)
			// right away, not only at the next tick.
			nextRecover = d.now()
		case <-recDone:
			recovering = false
		case s := <-sigs:
			if s == syscall.SIGHUP {
				hup = true
				continue
			}
			return d.stop(s, running, recovering, runCancel, runDone, recDone)
		}
	}
}

// stop cancels a running mover and waits until it closed its window, and
// for a running recover pass.
func (d *daemon) stop(s os.Signal, running, recovering bool, runCancel context.CancelFunc, runDone <-chan int, recDone <-chan struct{}) int {
	d.log.Info("stopping", "signal", s.String())
	d.notify.Stopping()
	d.notify.Status("stopping")
	if running {
		runCancel()
	}
	timeout := d.clock.After(d.stopTimeout)
	for running || recovering {
		select {
		case <-runDone:
			running = false
		case <-recDone:
			recovering = false
		case <-timeout:
			d.log.Error("mover did not stop in time: exiting anyway",
				"mover_running", running, "recover_running", recovering)
			return 1
		}
	}
	d.log.Info("stopped")
	return 0
}

// invalidStatus is the part of the STATUS line that says the daemon
// keeps a previous config because the file is invalid.
func (d *daemon) invalidStatus() string {
	if !d.mark.invalid() {
		return ""
	}
	return "; config invalid: previous config in use"
}

// idleStatus is the STATUS line between runs, e.g. "idle, next run 02:00".
func idleStatus(next time.Time, lastCode int, ran bool) string {
	s := "idle, next run " + next.Format("15:04")
	switch {
	case !ran:
	case lastCode == runSkipped:
		s += "; last night skipped (lock held)"
	case lastCode != 0:
		s += "; last run failed"
	}
	return s
}

// zone is the local time zone as the system sets it.
type zone struct {
	name string // Europe/Berlin, the value of TZ, /etc/localtime or UTC
	loc  *time.Location
	key  string // what it was read from: differs when the zone changed
}

// describe names the zone with its abbreviation and offset at now, e.g.
// "Europe/Berlin (CET, +01:00)".
func (z zone) describe(now time.Time) string {
	if z.loc != nil {
		now = now.In(z.loc)
	}
	return z.name + " (" + now.Format("MST, -07:00") + ")"
}

// zoneFile is the system's local time zone.
var zoneFile = "/etc/localtime"

// loadZone reads the local time zone as the time package does at the
// start: TZ if set (fixed for the life of the process), else zoneFile
// (UTC without one). timedatectl set-timezone replaces zoneFile.
func loadZone() (zone, error) {
	if tz, ok := os.LookupEnv("TZ"); ok {
		return zone{name: cmp.Or(tz, "UTC"), loc: time.Local, key: "TZ=" + tz}, nil
	}
	data, err := os.ReadFile(zoneFile)
	if errors.Is(err, fs.ErrNotExist) {
		return zone{name: "UTC", loc: time.UTC, key: "UTC"}, nil
	}
	if err != nil {
		return zone{}, err
	}
	name := zoneFile
	if l, err := os.Readlink(zoneFile); err == nil {
		name = l
		if _, after, ok := strings.Cut(l, "zoneinfo/"); ok {
			name = after
		}
	}
	loc, err := time.LoadLocationFromTZData(name, data)
	if err != nil {
		return zone{}, fmt.Errorf("%s: %w", zoneFile, err)
	}
	sum := sha256.Sum256(data)
	return zone{name: name, loc: loc, key: name + " " + hex.EncodeToString(sum[:])}, nil
}

// now is the clock's time in the zone in use.
func (d *daemon) now() time.Time {
	t := d.clock.Now()
	if d.cur.loc != nil {
		t = t.In(d.cur.loc)
	}
	return t
}

// checkZone reads the local time zone again (at every wake-up and
// reload) and returns now in the zone to use and whether it switched. A changed zone is taken
// once nothing runs (busy) and now lies outside the schedule window: a
// night ends in the zone it started in, and the window it already had
// its run in must not look like a new one.
func (d *daemon) checkZone(cfg *config.Config, now time.Time, busy bool) (time.Time, bool) {
	if d.zone == nil {
		return now, false
	}
	z, err := d.zone()
	if err != nil {
		if err.Error() != d.zoneErr {
			d.zoneErr = err.Error()
			d.log.Debug("cannot read the local time zone: keeping the one in use", "err", err)
		}
		return now, false
	}
	d.zoneErr = ""
	if z.key == d.cur.key {
		d.zoneWait = ""
		return now, false
	}
	inside := false
	if active(cfg) {
		_, _, inside = cfg.Schedule.Window(now)
	}
	if busy || inside {
		if d.zoneWait != z.key {
			d.zoneWait = z.key
			d.log.Info("time zone changed: the schedule switches to it after tonight's schedule",
				"old", d.cur.describe(now), "new", z.describe(now))
		}
		return now, false
	}
	d.log.Info("time zone changed: the schedule uses the new one from now on", "old", d.cur.describe(now), "new", z.describe(now))
	d.cur, d.zoneWait = z, ""
	if d.setLocal != nil {
		d.setLocal(z.loc)
	}
	return now.In(z.loc), true
}
