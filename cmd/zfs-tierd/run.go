package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// cmdDryRun plans every enabled dataset and reports the result (a table
// with out, slog records without). It takes no lock and changes nothing
// (zpool sync aside; the pool health state is only read). While a run
// holds the lock at lockPath, its windows and night state are reported
// as in use and its datasets with an open window are left out.
func cmdDryRun(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, lockPath string) int {
	return dryRunTo(ctx, log, out, c, cfg, lockPath, nil)
}

// dryRunTo is cmdDryRun; js, if set, collects the document of --json.
func dryRunTo(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, lockPath string, js *dryDoc) int {
	if tieringOff(log, cfg) {
		if js != nil {
			js.planned = true
		}
		return 0
	}
	if !selfTest(log) {
		return 1
	}
	logAdvice(ctx, log, c, cfg)
	return dryRunWith(ctx, log, out, c, cfg, nil, lockPath, js)
}

// dryRunWith is run-once --dry-run with em (with --emergency, nil
// otherwise); js, if set, collects the document of --json.
func dryRunWith(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, em *mover.Emergency, lockPath string, js *dryDoc) int {
	if !selfTest(log) {
		return 1
	}
	vs, err := c.Usable(ctx)
	if err != nil {
		logUnusable(log, err)
		return 1
	}
	g := newGuard(log, c, cfg, false)
	env := mover.NewEnv(g.c, log)
	env.Safety = mover.Safety{Kmod: vs.Kmod, Physical: cfg.RewriteFlags.Physical}
	env.Datasets = cfg.Datasets // one inventory per pool
	env.StateDir = cfg.StateDir // read only
	env.SkipCloned = rewrite.CapabilitiesFor(vs.Kmod).SkipCloned && cfg.RewriteFlags.SkipCloned != "off"
	env.Emergency = em
	reportReceived(ctx, log, c, cfg.Pools())
	reportUnclosed(ctx, log, c, check.Scope(cfg), em == nil)
	reportMarkers(ctx, log, c, cfg)
	var rep *report
	if out != nil {
		env.RecordFiles = out.Verbose()
		rep = newReport(out, cfg, false)
	}
	if js != nil {
		env.RecordFiles, js.planned = js.verbose, true
	}
	add := func(row dsRow) {
		rep.add(row)
		js.add(row, nil, "")
	}
	busy := runWindows(ctx, log, c, lockPath)
	for _, n := range mover.UnfinishedNights(cfg.StateDir) {
		if busy != nil {
			log.Info(check.RunningNightMsg, n.Attrs...)
			continue
		}
		log.Warn(n.Msg, n.Attrs...)
	}
	failed := 0
	for _, d := range cfg.Datasets {
		if !d.IsEnabled() {
			log.Info("dataset disabled", "dataset", d.Name)
			add(dsRow{Name: d.Name, Status: "disabled"})
			continue
		}
		if j, ok := busy[d.Name]; ok {
			log.Info(check.RunningWindowMsg, "dataset", d.Name, "journal", j)
			add(dsRow{Name: d.Name, Status: "skipped: run in progress"})
			continue
		}
		if skip, bad := g.enter(ctx, d.Pool()); skip != "" {
			st := "skipped: " + skip
			if bad {
				st = "failed"
				failed++
			}
			add(dsRow{Name: d.Name, Status: st})
			continue
		}
		showProgress(out, d.Name+"  planning")
		p, err := env.MakePlan(ctx, d, cfg.Names())
		if mover.IsSkip(err) {
			if out == nil {
				log.Warn("dataset skipped", mover.SkipAttrs(d.Name, err)...)
			}
			row := dsRow{Name: d.Name, Status: mover.SkipStatus(err)}
			rep.add(row)
			js.add(row, nil, skipReason(err))
			continue
		}
		if stoppedBy(ctx, err) {
			showProgress(out, "")
			logStopped(log, d.Name, err)
			add(dsRow{Name: d.Name, Status: "stopped"})
			continue
		}
		if err != nil {
			showProgress(out, "")
			logPlanError(log, "dataset cannot be planned", d.Name, err)
			add(dsRow{Name: d.Name, Status: "failed"})
			failed++
			continue
		}
		env.LogPlan(ctx, p)
		s := &p.Selection
		status := "ok"
		if len(s.Move)+len(s.Correct) > 0 {
			status = "ready"
		}
		row := dsRow{Name: d.Name, Status: status, Numbers: true,
			Files: len(s.Move), Bytes: mover.Bytes(s.Move), ToSSD: len(s.Correct),
			Skipped: s.SkippedCount(), Skips: s.SkippedWords(),
			Filesystems: len(p.Members), SkippedMembers: p.SkippedMembers,
			Outcomes: outcomes(env, p.Outcomes)}
		rep.add(row)
		js.add(row, s, "")
	}
	rep.finish(0)
	if failed > 0 {
		return 1
	}
	return 0
}

// runWindows returns, while a run holds the mover lock at lockPath, the
// open windows (dataset → journal): they belong to that run, a dry run
// leaves their datasets out instead of failing them as left open by a
// crash. nil if no run is active.
func runWindows(ctx context.Context, log *slog.Logger, c *zfs.Client, lockPath string) map[string]string {
	pid, ok := runActive(log, lockPath)
	if !ok {
		return nil
	}
	log.Info(check.RunningMsg, "pid", pid)
	busy := map[string]string{}
	ws, err := c.OpenWindows(ctx)
	if err != nil {
		log.Warn("cannot list open windows", "err", err)
	}
	for _, w := range ws {
		busy[w.Dataset] = w.Raw
	}
	return busy
}

// outcomes returns the file list for the verbose table, nil otherwise.
func outcomes(env *mover.Env, f func() []mover.FileOutcome) []mover.FileOutcome {
	if !env.RecordFiles {
		return nil
	}
	return f()
}

// cmdRunOnce is a manual run: lock, recover, then plan and
// move each dataset until the schedule window ends.
func cmdRunOnce(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, configPath, stateDir, lockPath string, now bool, minAge *config.Duration) (code int) {
	l, err := lock.TryLock(lockPath)
	if errors.Is(err, lock.ErrLocked) {
		if out != nil {
			out.Println("another zfs-tierd run is in progress: not starting")
		} else {
			log.Warn("another zfs-tierd run is in progress: not starting")
		}
		return 0
	}
	if err != nil {
		log.Error("cannot take the mover lock", "err", err)
		return 1
	}
	defer l.Unlock()

	s, ctx, log := newRunSum(ctx, log, runlog.KindManual, "run-once")
	s.inSchedule = !now
	defer func() { s.end(ctx, code) }()
	return runOnceLocked(ctx, log, out, c, s, configPath, stateDir, lockPath, now, minAge)
}

// runOnceLocked is run-once with the mover lock held.
func runOnceLocked(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, s *runSum,
	configPath, stateDir, lockPath string, now bool, minAge *config.Duration) int {
	cfg, g, pendingCode, ok := startRun(ctx, log, out, c, s, configPath, stateDir, minAge)
	if !ok {
		return 1
	}
	if tieringOff(log, cfg) {
		return pendingCode
	}
	logMetricsFindings(ctx, log, cfg, lockPath, slog.LevelWarn)
	logConfigFindings(ctx, log, cfg, lockPath)
	start := time.Now()
	deadline, inside := cfg.Schedule.EndAfter(start)
	if !inside {
		if !now {
			noteOutsideWindow(log, out, cfg.Schedule.String())
			return pendingCode
		}
		length := cfg.Schedule.End - cfg.Schedule.Start
		if length <= 0 {
			length += 24 * time.Hour
		}
		deadline = start.Add(length)
	}
	// Idle at its start, the schedule may have begun since.
	s.begin(ctx, cfg, nil)
	return max(pendingCode, moveAll(ctx, log, out, c, cfg, g, pendingCode, start, deadline, nil))
}

// startRun is what run-once and move do after they hold the lock:
// recover open windows (on the pools of the config, on all pools
// if it cannot be read – then the run stops), then correct an unfinished
// night and the tree members back since a night (pending markers) first,
// also outside the schedule window: no window is opened.
// ok is false if the run must stop (exit 1); pendingCode is
// the exit code of the correction of an unfinished night. minAge
// (run-once --min-age, nil for move) replaces every dataset's min_age
// before that correction, so it and the run use the same one.
//
// g is the guard of the run, shared by the correction and the moves. s
// (run-once; nil for move) begins the run once the config is read,
// unless it is idle.
func startRun(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, s *runSum, configPath, stateDir string, minAge *config.Duration) (cfg *config.Config, g *guard, pendingCode int, ok bool) {
	// The human output reports closed windows in one line instead of a
	// warning per window.
	warnBinary(log)
	cfg, cfgErr := readConfig(configPath, stateDir)
	var sc *zfs.Scope
	if cfgErr == nil {
		sc = scope(cfg)
		if !s.idle(cfg, time.Now()) {
			s.begin(ctx, cfg, nil)
		}
	} else {
		log.Warn("config unreadable: recovering windows on all pools")
	}
	recLog := log
	if out != nil {
		recLog = slog.New(minLevel{log.Handler(), slog.LevelError})
	}
	// Pools recover cannot look into (not imported, SUSPENDED): a
	// warning; the run skips a
	// suspended pool for its health and fails on a missing one anyway.
	if unreach, err := c.UnreachablePools(ctx, sc.Pools()); err != nil {
		log.Warn("cannot check whether the pools are imported and readable", "err", err)
	} else {
		for _, u := range unreach {
			log.Warn(u.Msg(), "pool", u.Pool, "state", u.State)
		}
	}
	res, err := c.RecoverWindows(ctx, recLog, sc)
	if out == nil {
		zfs.LogClosed(log, res.Closed)
	}
	// Windows left open: the full log, also on a terminal.
	zfs.LogUnclosed(log, res.Unclosed, nil)
	n := len(res.Closed)
	if n > 0 && out != nil {
		out.Println(fmt.Sprintf("closed %s left open by a crash", ui.Plural(n, "window")))
	}
	if stoppedBy(ctx, err) {
		log.Info("stopped before moving anything: run interrupted", "closed", n, "err", err)
		return nil, nil, 0, false
	}
	if err != nil {
		log.Error("recover failed: not moving anything", "closed", n, "err", err)
		return nil, nil, 0, false
	}
	if cfgErr != nil {
		logConfigErr(log, cfgErr)
		return nil, nil, 0, false
	}
	overrideMinAge(log, out, cfg, minAge)
	// The corrections rewrite files too: not without what the moves need.
	if !cfg.Off() && !selfTest(log) {
		return nil, nil, 0, false
	}
	g = newGuard(log, c, cfg, true)
	code := correctPending(ctx, log, out, c, cfg, g)
	return cfg, g, max(code, correctMarked(ctx, log, out, c, cfg, g)), true
}

// tieringOff logs that no dataset is configured (config.Off): the runs
// have nothing to do then and exit 0.
func tieringOff(log *slog.Logger, cfg *config.Config) bool {
	if !cfg.Off() {
		return false
	}
	log.Warn(config.OffMsg, "fix", config.OffFix)
	return true
}

// overrideMinAge sets rules.min_age of every dataset of cfg to minAge
// (run-once --min-age, with or without --dry-run; nil: nothing changes). The config in
// memory is the only place the rules are read from, so the selection,
// the correction run (young files written during the windows go back to
// the SSD, keepReason), a correction of an unfinished night and the
// future-age handling all use the override; pinned, the keep
// list (its expiry is stored when move writes it) and the size rules stay.
// It logs one INFO per enabled dataset and prints one line (one per
// dataset if their configured min_age differs).
func overrideMinAge(log *slog.Logger, out *ui.Out, cfg *config.Config, minAge *config.Duration) {
	if minAge == nil {
		return
	}
	var enabled []config.Dataset
	for i := range cfg.Datasets {
		d := &cfg.Datasets[i]
		if d.IsEnabled() {
			enabled = append(enabled, *d)
		}
		d.Rules.MinAge = *minAge
	}
	same := true
	for _, d := range enabled {
		log.Info("min_age overridden for this run", "dataset", d.Name, "min_age", minAge.String(), "config_min_age", d.Rules.MinAge.String())
		same = same && d.Rules.MinAge == enabled[0].Rules.MinAge
	}
	if out == nil || len(enabled) == 0 {
		return
	}
	if same {
		out.Println(fmt.Sprintf("min_age overridden: %s (config: %s)", minAge, enabled[0].Rules.MinAge))
		return
	}
	for _, d := range enabled {
		out.Println(fmt.Sprintf("min_age overridden for %s: %s (config: %s)", d.Name, minAge, d.Rules.MinAge))
	}
}

// moveAll is the mover run shared by run-once and the daemon, after the
// lock is held and open windows are recovered: check the OpenZFS version,
// inventory every pool up front (prefetch), then plan and move every
// enabled dataset of cfg until deadline. It logs
// "run started" and "run finished" and returns the exit code of run-once
// (runExit). status, if set, receives a short progress text ("[1/2] moving
// tiertest/data 412M / 1.50G, total …") for the daemon's STATUS line. g
// is the guard of the correction of unfinished nights before (nil: a new
// one). The run's summary (runSum) comes with ctx.
func moveAll(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, g *guard,
	prior int, start, deadline time.Time, status func(string)) int {
	log.Info("run started", "until", deadline.Format(logx.Minute))
	r, ok := newRunner(ctx, log, out, c, cfg, g, start, deadline, status, nil, false)
	if !ok {
		return 1
	}
	// What check reports about the special vdevs, once per run (most
	// users never run check after setup), and the fill before and after
	// the moves for its fill trend and the closing line.
	logAdvice(ctx, log, c, cfg)
	before := recordFill(ctx, log, c, cfg, emergency.SampleBefore)
	recorded := false
	after := func() map[string]mover.Special {
		recorded = true
		return recordFill(context.WithoutCancel(ctx), log, c, cfg, emergency.SampleAfter)
	}
	defer func() {
		if !recorded {
			after()
		}
	}()
	var enabled []config.Dataset
	var names []string
	for _, d := range cfg.Datasets {
		if d.IsEnabled() {
			enabled = append(enabled, d)
			names = append(names, d.Name)
		}
	}
	r.total = newRunTotal(names)
	r.prefetch(ctx, enabled)
	stopped := false
	for _, d := range cfg.Datasets {
		if !d.IsEnabled() {
			r.rep.add(dsRow{Name: d.Name, Status: "disabled"})
			continue
		}
		if !stopped && (ctx.Err() != nil || !time.Now().Before(deadline)) {
			log.Info("stopping before dataset", "dataset", d.Name, "reason", stopReason(ctx))
			stopped = true
			summaryOf(ctx).markCut()
		}
		if stopped {
			r.total.end(d.Name, 0)
			r.rep.add(dsRow{Name: d.Name, Status: "stopped"})
			continue
		}
		pd := r.plan(ctx, d)
		if pd == nil {
			r.total.end(d.Name, 0)
			continue
		}
		if r.move(ctx, pd) {
			return 1
		}
	}
	return r.finish(ctx, prior, fillText(emergencyPools(cfg), before, after()))
}

// runner is one mover run: run-once, a daemon run, or a move (the
// same run with a target filter). Datasets are planned (plan) and
// moved (move) one after the other; a move plans all its datasets first,
// shows the overview and asks, then moves them.
type runner struct {
	log         *slog.Logger
	out         *ui.Out
	c           *zfs.Client // through the guard's timed runner
	cfg         *config.Config
	g           *guard
	env         *mover.Env
	rep         *report
	caps        rewrite.Capabilities
	flagsByPool map[string]rewrite.Flags
	start       time.Time
	deadline    time.Time
	status      func(string)
	target      *mover.Target
	dry         bool // move --dry-run: plan only, change nothing
	// lockPath is the mover lock a plan without it looks at: an open
	// window there may be that of a run in progress (busy counts those
	// datasets).
	lockPath string
	busy     int
	// failed counts the datasets that failed, rewriteFailed the files
	// whose rewrite failed.
	failed, rewriteFailed int
	// held are the rows of datasets a move could not plan: printed with
	// the rows of the moves, after the overview.
	held []dsRow
	// enough is mover.Options.Enough of every dataset (the emergency
	// run); nil for other runs.
	enough func(ctx context.Context, p mover.Progress) string
	// lastMoved is what the last dataset moved (bytes).
	lastMoved uint64
	// lastFull: the last dataset of a move --to ssd moved nothing, the
	// SSD was above its data limit.
	lastFull bool
	// total is the progress of the whole run (nil: none shown).
	total *runTotal
	// emergency: an emergency run, which closes with its own line.
	emergency bool
}

// planned is a dataset planned by runner.plan.
type planned struct {
	d     config.Dataset
	p     *mover.Plan
	fl    rewrite.Flags
	start time.Time
}

// newRunner checks the OpenZFS version (a dry run only warns) and sets up
// the guard, the mover environment and the report. ok is false if the
// run must stop (exit 1).
func newRunner(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, g *guard,
	start, deadline time.Time, status func(string), target *mover.Target, dry bool) (*runner, bool) {
	if status == nil {
		status = func(string) {}
	}
	r := &runner{log: log, out: out, cfg: cfg, start: start, deadline: deadline, status: status, target: target, dry: dry,
		flagsByPool: map[string]rewrite.Flags{}}
	vs, err := c.Usable(ctx)
	switch {
	case stoppedBy(ctx, err):
		log.Info("stopped before planning: run interrupted")
		return nil, false
	case err != nil:
		logUnusable(log, err)
		return nil, false
	}
	// With a guard the caller (startRun, daemonRun, emergencyRuns) ran
	// the self-tests before its corrections.
	if g == nil && !selfTest(log) {
		return nil, false
	}
	r.caps = rewrite.CapabilitiesFor(vs.Kmod)
	reportReceived(ctx, log, c, cfg.Pools())
	r.g = g
	if r.g == nil {
		r.g = newGuard(log, c, cfg, !dry)
	}
	r.c = r.g.c
	r.env = mover.NewEnv(r.c, log)
	r.env.Safety = mover.Safety{Kmod: vs.Kmod, Physical: cfg.RewriteFlags.Physical}
	r.env.Datasets = cfg.Datasets // one inventory per pool
	r.env.StateDir, r.env.SaveOpen = cfg.StateDir, !dry && target == nil
	r.env.PruneKeep = r.env.SaveOpen
	r.env.Target = target
	if target != nil {
		r.env.Datasets = target.Datasets(cfg.Datasets)
	}
	if out != nil {
		r.env.RecordFiles = out.Verbose()
		if target == nil {
			r.rep = newReport(out, cfg, true)
		}
	}
	return r, true
}

// addRow adds the row of a dataset to the report; a move keeps the rows
// of its plans until the overview is shown (held).
func (r *runner) addRow(row dsRow) {
	if r.target != nil && r.rep == nil {
		r.held = append(r.held, row)
		return
	}
	r.rep.add(row)
}

// plan plans dataset d: the pool's health gate,
// the rewrite flags of its pool, the plan, its log. nil if the dataset
// is not moved (its row is added).
func (r *runner) plan(ctx context.Context, d config.Dataset) *planned {
	log, out := r.log, r.out
	dsStart := time.Now()
	if skip, bad := r.g.enter(ctx, d.Pool()); skip != "" {
		st := "skipped: " + skip
		if bad {
			st = "failed"
			r.failed++
		}
		r.addRow(dsRow{Name: d.Name, Status: st})
		return nil
	}
	fl, known := r.flagsByPool[d.Pool()]
	if !known {
		var err error
		fl, err = resolveFlags(ctx, r.c, r.cfg.RewriteFlags, r.caps, d.Pool())
		if stoppedBy(ctx, err) {
			logStopped(log, d.Name, err)
			r.addRow(dsRow{Name: d.Name, Status: "stopped"})
			return nil
		}
		if err != nil {
			log.Error("cannot use pool", "pool", d.Pool(), "err", err)
			r.addRow(dsRow{Name: d.Name, Status: "failed"})
			r.failed++
			return nil
		}
		r.flagsByPool[d.Pool()] = fl
		if !r.dry {
			log.Info("rewrite mode", "pool", d.Pool(), "physical_P", fl.Physical, "skip_cloned_C", fl.SkipCloned)
		}
	}
	showProgress(out, r.total.prefix(d.Name)+d.Name+"  planning")
	r.status(r.total.prefix(d.Name) + "planning " + d.Name)
	r.env.SkipCloned = fl.SkipCloned
	p, err := r.env.MakePlan(ctx, d, r.cfg.Names())
	if mover.IsSkip(err) {
		if out == nil {
			log.Warn("dataset skipped", mover.SkipAttrs(d.Name, err)...)
		}
		r.addRow(dsRow{Name: d.Name, Status: mover.SkipStatus(err)})
		return nil
	}
	if stoppedBy(ctx, err) {
		// SIGTERM while zdb or a zfs command ran: not a failure of the
		// dataset.
		showProgress(out, "")
		logStopped(log, d.Name, err)
		r.addRow(dsRow{Name: d.Name, Status: "stopped"})
		return nil
	}
	if err != nil {
		showProgress(out, "")
		if r.runWindow(err) {
			log.Error(runBusyPlanMsg, "dataset", d.Name)
			r.addRow(dsRow{Name: d.Name, Status: "skipped: run in progress"})
			r.failed++
			r.busy++
			return nil
		}
		logPlanError(log, "dataset skipped", d.Name, err)
		r.addRow(dsRow{Name: d.Name, Status: "failed"})
		r.failed++
		return nil
	}
	showProgress(out, "")
	r.env.LogPlan(ctx, p)
	r.env.RefreshKeep(ctx, p)
	return &planned{d: d, p: p, fl: fl, start: dsStart}
}

// runBusyPlanMsg: a plan without the lock met the window of the run
// that holds it (move and pin --dry-run, the overview before the
// question); the move itself would not start either.
const runBusyPlanMsg = "another zfs-tierd run is in progress: not planned"

// runWindow reports whether err is an open window while a run holds
// the mover lock: that run's window, not one left by a crash.
func (r *runner) runWindow(err error) bool {
	if w := (*mover.WindowOpenError)(nil); !errors.As(err, &w) || r.lockPath == "" {
		return false
	}
	_, held := runActive(r.log, r.lockPath)
	return held
}

// move moves the files of a plan and adds its row.
// abort: a window could not be closed, the run ends (exit 1).
func (r *runner) move(ctx context.Context, pd *planned) (abort bool) {
	log, out := r.log, r.out
	d, p := pd.d, pd.p
	if r.target != nil {
		// A move planned every dataset first: the pool may have been
		// stopped by an earlier dataset, and the guard must know the
		// pool now worked on (slow commands).
		if skip, _ := r.g.enter(ctx, d.Pool()); skip != "" {
			r.total.end(d.Name, 0)
			r.rep.add(dsRow{Name: d.Name, Status: "skipped: " + skip})
			return false
		}
	}
	toSSD := r.target != nil && r.target.To == mover.ToSSD
	opt := mover.Options{Batch: r.cfg.Batch, Flags: pd.fl, Deadline: r.deadline, Health: r.g.check(d.Pool()),
		Night: night.Store{Dir: r.cfg.StateDir}, ToSSD: toSSD, Enough: r.enough}
	total := planBytes(r.target, pd)
	name := d.Name
	moveStart := time.Now()
	r.total.begin(name, total, moveStart)
	show := func(pr mover.Progress) {
		pos := r.total.pos(name, pr.Done, time.Now())
		r.status(statusLine(name, pr, pos))
		if out == nil {
			return
		}
		if pr.Total == 0 {
			out.Progress(r.total.prefix(name) + name + "  checking")
			return
		}
		out.Progress(progressLine(name, pr, time.Since(moveStart), pos, out.Width()))
	}
	opt.Progress = show
	show(mover.Progress{Total: total})
	res, err := r.env.Move(ctx, p, opt)
	if stoppedBy(ctx, err) {
		// A zfs command of the run (zpool sync, the night state …) cut
		// short by the stop: the dataset stopped, it did not fail.
		logStopped(log, d.Name, err)
		err = nil
		if res.Stopped == "" {
			res.Stopped = "interrupted"
		}
	}
	r.rewriteFailed += res.FailedFiles()
	r.lastMoved = res.Moved.Bytes
	r.lastFull = toSSD && res.CorrectionSkipped && res.Corrected.Files == 0
	if toSSD {
		r.total.end(name, res.Corrected.Bytes)
	} else {
		r.total.end(name, res.Moved.Bytes)
	}
	row := dsRow{Name: d.Name, Status: "done", Numbers: true,
		Files: res.Moved.Files, Bytes: res.Moved.Bytes,
		ToSSD: res.Corrected.Files, Skipped: res.Skipped,
		Skips:   res.SkippedBy,
		Windows: len(res.Windows), Duration: time.Since(pd.start), Outcomes: res.Files,
		Filesystems: len(p.Members), SkippedMembers: p.SkippedMembers}
	if toSSD {
		row.Files, row.Bytes, row.ToSSD = res.Corrected.Files, res.Corrected.Bytes, 0
	}
	var ps *mover.PoolStopError
	switch {
	case errors.As(err, &ps):
		row.Status = "stopped: " + ps.Reason
	case err != nil || res.Failed > 0 || res.FailedFiles() > 0 || res.Blind > 0 || res.ChildFailed > 0 || res.NightFailed:
		row.Status = "failed"
	case res.Stopped != "":
		row.Status = "stopped"
	case res.CorrectionSkipped && toSSD:
		row.Status = "skipped: SSD full"
	case res.CorrectionCut > 0 && toSSD:
		row.Status = "stopped: SSD full"
	}
	summaryOf(ctx).add(row)
	summaryOf(ctx).tally(d.Pool(), res.Moved, res.Corrected, res.SkippedBy)
	if r.target == nil {
		ssd, hdd := placedAfter(p.Selection.SSDBytes, p.Selection.HDDBytes, res.Moved.Bytes, res.Corrected.Bytes)
		summaryOf(ctx).place(d.Name, ssd, hdd)
	}
	if errors.Is(err, mover.ErrCloseWindow) {
		showProgress(out, "")
		log.Error(abortMsg(err), "dataset", d.Name, "err", err)
		r.rep.add(row)
		r.rep.finish(time.Since(r.start))
		return true
	}
	switch {
	case ps != nil:
		// Health stops are warnings (exit 0); an I/O error also
		// failed a rewrite, which makes the exit code 1.
		showProgress(out, "")
		r.g.stopped(d.Pool(), ps.Reason)
		log.Warn("pool skipped tonight", "pool", d.Pool(), "dataset", d.Name, "reason", ps.Reason, "err", err)
	case err != nil:
		showProgress(out, "")
		log.Error("mover stopped for dataset", "dataset", d.Name, "err", err)
		r.failed++
	case res.Blind > 0 || res.ChildFailed > 0 || res.NightFailed:
		// The ERROR was logged; files left out for blind detection, a
		// rewrite child that died on its own, and a night state that
		// could not be saved fail the run.
		r.failed++
	}
	r.rep.add(row)
	return false
}

// placedAfter is where the data of a dataset is after a run: the
// plan's bytes on the SSD and the HDDs with moved bytes gone to the
// HDDs and back bytes to the SSD.
func placedAfter(ssd, hdd, moved, back uint64) (uint64, uint64) {
	moved = min(moved, ssd)
	ssd, hdd = ssd-moved, hdd+moved
	back = min(back, hdd)
	return ssd + back, hdd - back
}

// finish logs "run finished" with the run's result and totals (from the
// summary ctx carries; prior is the exit code of what ran before, the
// correction of unfinished nights), prints the closing line and returns
// the exit code (runExit). fill is the SSD fill before and after ("" if
// unknown). An emergency run closes with its own line.
func (r *runner) finish(ctx context.Context, prior int, fill string) int {
	code := runExit(r.log, r.failed, r.rewriteFailed)
	if !r.emergency {
		elapsed := time.Since(r.start)
		run := summaryOf(ctx).finish(ctx, max(prior, code), time.Now())
		attrs := []any{"skipped", run.Skipped, "errors", run.Errors, "failed_datasets", r.failed}
		if fill != "" {
			attrs = append(attrs, "ssd_fill", fill)
		}
		r.log.Info(finishedMsg("run finished", run.Result, run.Files, run.Bytes, elapsed), attrs...)
	}
	r.rep.finish(time.Since(r.start))
	return code
}

// finishedMsg is the closing line of a run, e.g.
// "run finished: ok, moved 1203 files, 42.1G in 1h12m".
func finishedMsg(head, result string, files int, bytes uint64, elapsed time.Duration) string {
	s := head + ": " + strings.ReplaceAll(result, "_", " ")
	if files > 0 {
		return s + fmt.Sprintf(", moved %s, %s in %s", ui.Plural(files, "file"), ui.Bytes(bytes), ui.Duration(elapsed))
	}
	if bytes > 0 {
		return s + fmt.Sprintf(", moved %s in %s", ui.Bytes(bytes), ui.Duration(elapsed))
	}
	return s + ", nothing moved in " + ui.Duration(elapsed)
}

// fillText is the SSD fill of pools before and after a run in percent of
// the data limit, e.g. "tank 82% → 41%"; pools without both are left out.
func fillText(pools []string, before, after map[string]mover.Special) string {
	var parts []string
	for _, p := range pools {
		b, okB := before[p]
		a, okA := after[p]
		if okB && okA {
			parts = append(parts, fmt.Sprintf("%s %.0f%% → %.0f%%", p, emergency.FillPct(b), emergency.FillPct(a)))
		}
	}
	return strings.Join(parts, ", ")
}

// planBytes is what the plan of pd moves: to the SSD for move --to
// ssd (target t), to the HDDs otherwise.
func planBytes(t *mover.Target, pd *planned) uint64 {
	if t != nil && t.To == mover.ToSSD {
		return mover.Bytes(pd.p.Selection.Correct)
	}
	return mover.Bytes(pd.p.Selection.Move)
}

// statusLine is the daemon's STATUS while a dataset is moved, e.g.
// "moving tiertest/data 412M / 1.50G", with the run's position
// (pos, nil without) "[2/5] moving tank/data 1.20G / 5G, total 3.40G / ~12G".
func statusLine(name string, p mover.Progress, pos *runPos) string {
	head := ""
	if pos != nil {
		head = fmt.Sprintf("[%d/%d] ", pos.I, pos.N)
	}
	if p.Total == 0 {
		return head + "checking " + name
	}
	s := head + "moving " + name + " " + pair(p.Done, p.Total, false)
	if pos != nil {
		s += ", total " + pair(pos.Done, pos.Total, pos.Approx)
	}
	return s
}

// prefetch scans and inventories every pool of ds (the enabled datasets
// of the run) before the first move, so the run's total is known up
// front: an estimate, as the selection runs again right before each
// dataset moves (mover.Env.Prefetch, Estimate). A pool the health gate
// would skip now, or whose rewrite flags cannot be read, is left to
// runner.plan, which plans it as before; so is every pool after a stop
// or the end of the window. The gate and the flags log nothing here
// (runner.plan does, as before); the inventory's own warnings come now.
func (r *runner) prefetch(ctx context.Context, ds []config.Dataset) {
	var pools []string
	count := map[string]int{}
	for _, d := range ds {
		if count[d.Pool()] == 0 {
			pools = append(pools, d.Pool())
		}
		count[d.Pool()]++
	}
	defer r.g.setCurrent(r.g.current())
	for _, pool := range pools {
		if ctx.Err() != nil || !time.Now().Before(r.deadline) {
			break
		}
		if !r.g.peek(ctx, pool) {
			continue
		}
		fl, err := resolveFlags(ctx, r.c, r.cfg.RewriteFlags, r.caps, pool)
		if err != nil {
			continue
		}
		msg := fmt.Sprintf("planning pool %s (%s)", pool, ui.Plural(count[pool], "dataset"))
		showProgress(r.out, msg)
		r.status(msg)
		r.env.Prefetch(ctx, pool, r.cfg.Names())
		for _, d := range ds {
			if d.Pool() != pool {
				continue
			}
			if b, ok := r.env.Estimate(d.Name, fl.SkipCloned); ok {
				r.total.set(d.Name, b, true)
			}
		}
	}
	showProgress(r.out, "")
}

// runExit returns the exit code of run-once: 1 if a dataset failed or a
// zfs rewrite failed (so systemd marks the run failed), 0 otherwise –
// also when the run stopped at the end of the schedule window.
func runExit(log *slog.Logger, failedDatasets, rewriteFailed int) int {
	if rewriteFailed > 0 {
		log.Error(fmt.Sprintf("zfs rewrite failed for %s", ui.Plural(rewriteFailed, "file")), "files", rewriteFailed)
	}
	if failedDatasets > 0 || rewriteFailed > 0 {
		return 1
	}
	return 0
}

// resolveFlags decides the rewrite flags of a pool. -P fails
// with "Operation not supported" while the pool feature physical_rewrite
// is disabled (measured 2026-12-04), so it is used only with the feature
// on. -C needs a ZFS 2.4.5 kernel module (rewrite.CapabilitiesFor); -S is
// never used (the block selection leaves shared blocks out).
// Encrypted members drop -P later (mover.Safety).
func resolveFlags(ctx context.Context, c *zfs.Client, rf config.Rewrite, caps rewrite.Capabilities, pool string) (rewrite.Flags, error) {
	var fl rewrite.Flags
	var err error
	fl.Physical, err = resolvePhysical(ctx, c, rf.Physical, caps, pool)
	if err != nil {
		return fl, err
	}
	switch rf.SkipCloned {
	case "auto":
		fl.SkipCloned = caps.SkipCloned
	case "on":
		if !caps.SkipCloned {
			return fl, fmt.Errorf("rewrite_flags.skip_cloned is on, but zfs rewrite -C needs ZFS %s (kernel module)", zfs.SkipFlagsRelease)
		}
		fl.SkipCloned = true
	}
	return fl, nil
}

// resolvePhysical decides whether to pass -P (see resolveFlags).
func resolvePhysical(ctx context.Context, c *zfs.Client, mode string, caps rewrite.Capabilities, pool string) (bool, error) {
	if mode == "off" {
		return false, nil
	}
	state, known, err := c.PoolFeature(ctx, pool, "physical_rewrite")
	if err != nil {
		return false, err
	}
	usable := caps.Physical && known && (state == "enabled" || state == "active")
	if mode == "on" && !usable {
		return false, fmt.Errorf("rewrite_flags.physical is on, but -P is unusable (supported=%v, feature=%q)", caps.Physical, state)
	}
	return usable, nil
}

func stopReason(ctx context.Context) string {
	if ctx.Err() != nil {
		return "interrupted"
	}
	return "end of the schedule"
}

// stoppedBy reports whether err is only a consequence of a stop (SIGTERM,
// SIGINT, the daemon's stop): a command killed by the cancellation, not
// a failure. A window that could not be
// closed is never one, nor a pool stop (an I/O error), nor a tool
// SIGKILLed from outside (systemd's OOMPolicy=stop sends SIGTERM right
// after an OOM kill).
func stoppedBy(ctx context.Context, err error) bool {
	var ke *zfs.KilledError
	var ps *mover.PoolStopError
	return err != nil && mover.Interrupted(ctx) && !errors.Is(err, mover.ErrCloseWindow) && !errors.As(err, &ke) && !errors.As(err, &ps)
}

// logStopped logs a dataset whose work a stop cut short (stoppedBy).
func logStopped(log *slog.Logger, dataset string, err error) {
	log.Info("dataset stopped: run interrupted", "dataset", dataset, "err", err)
}

// abortMsg is the ERROR of a run aborted by mover.ErrCloseWindow: if
// only the journal could not be removed, special_small_blocks is
// restored and new writes go to the SSD again (recover removes the
// journal).
func abortMsg(err error) string {
	if errors.Is(err, zfs.ErrJournalNotRemoved) {
		return "run aborted: window closed, but its journal could not be removed"
	}
	return "run aborted: a window could not be closed"
}

// logPlanError logs a failed plan: as out of memory with the sizing
// hint and the MemoryMax fix if zdb or another tool was SIGKILLed from
// outside, else msg with the error.
func logPlanError(log *slog.Logger, msg, dataset string, err error) {
	if kmsg, attrs, ok := zfs.Killed(err); ok {
		log.Error(kmsg, append([]any{"dataset", dataset}, attrs...)...)
		return
	}
	if w := (*mover.WindowOpenError)(nil); errors.As(err, &w) {
		log.Error(mover.WindowOpenMsg, "dataset", dataset, "fix", mover.WindowOpenFix)
		return
	}
	log.Error(msg, "dataset", dataset, "err", err)
}

// leaseAccess, openat2Access, sendAccess, capsAccess and fownerAccess
// are the self-tests run before any plan; tests replace them.
var (
	leaseAccess   = func() error { return scan.LeaseAccess("/proc") }
	openat2Access = scan.Openat2Access
	sendAccess    = func() bool { return scan.SendAccess("/proc") }
	capsAccess    = func() error { return scan.CapsAccess("/proc") }
	fownerAccess  = func() bool { return scan.FownerAccess("/proc") }
)

// selfTest runs the self-tests before any plan: without CAP_SYS_ADMIN
// no window opens, without CAP_DAC_OVERRIDE files of other users are
// never moved; without file leases, files cannot be probed for other
// openers (their writers would be invisible and their files moved while
// written); without openat2 no file can be opened. It logs an ERROR per failed test and returns false:
// nothing is planned or moved.
func selfTest(log *slog.Logger) bool {
	ok := true
	if err := capsAccess(); err != nil {
		cause := err.Error()
		var c *scan.CapsError
		if errors.As(err, &c) {
			cause = c.Cause
		}
		log.Error(scan.CapsMsg, "cause", cause, "fix", scan.CapsFix)
		ok = false
	}
	if err := leaseAccess(); err != nil {
		cause := err.Error()
		var b *scan.BlindError
		if errors.As(err, &b) {
			cause = b.Cause
		}
		log.Error(scan.BlindMsg, "cause", cause, "fix", scan.BlindFix)
		ok = false
	}
	if err := openat2Access(); err != nil {
		cause := err.Error()
		var o *scan.Openat2Error
		if errors.As(err, &o) {
			cause = o.Cause
		}
		log.Error(scan.Openat2Msg, "cause", cause, "fix", scan.Openat2Fix)
		ok = false
	}
	// Not fatal: the mover waits for every send it cannot tell apart.
	if !sendAccess() {
		log.Warn(scan.SendBlindMsg, "fix", scan.SendBlindFix)
	}
	if !fownerAccess() {
		log.Warn(scan.FownerMsg, "fix", scan.FownerFix)
	}
	return ok
}

// OutsideWindowFix starts run-once outside the schedule window.
const OutsideWindowFix = "zfs-tierd run-once --now"

// noteOutsideWindow says that run-once has nothing to do outside the
// schedule window sched, in the same words in the table and the log.
func noteOutsideWindow(log *slog.Logger, out *ui.Out, sched string) {
	msg := "outside the schedule " + sched + ": nothing to do"
	if out != nil {
		out.Println(msg + "\n  " + OutsideWindowFix)
		return
	}
	log.Info(msg, "fix", OutsideWindowFix)
}
