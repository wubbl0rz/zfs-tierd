package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// DefaultEmergencyInterval: how often the daemon reads the special class
// fill of its pools outside the schedule window. One
// `zpool status -j` per pool.
const DefaultEmergencyInterval = 5 * time.Minute

// moduleParam reads zfs module parameters (the metadata reserve of the
// special class); tests replace it.
var moduleParam = mover.SysModuleParam

// readSpecial reads the special class of pool now.
func readSpecial(ctx context.Context, c *zfs.Client, pool string) (mover.Special, error) {
	vs, err := c.PoolVdevs(ctx, pool)
	if err != nil {
		return mover.Special{}, err
	}
	return mover.SpecialOf(vs, mover.ReservePct(moduleParam)), nil
}

// emergencyPools returns the pools of cfg with an enabled dataset, in
// config order.
func emergencyPools(cfg *config.Config) []string {
	var out []string
	seen := map[string]bool{}
	for _, d := range cfg.Datasets {
		if d.IsEnabled() && !seen[d.Pool()] {
			seen[d.Pool()] = true
			out = append(out, d.Pool())
		}
	}
	return out
}

// emergencyConfig is cfg for an emergency run on pool: only the datasets
// of pool, with min_age lowered to minAge where the dataset's own value is
// longer (a shorter rules.min_age, e.g. 0, is kept: the user chose to
// move that data sooner, an emergency must not hold it back longer);
// force (run-once [--dry-run] --emergency --min-age) sets minAge for every
// dataset. A copy: the daemon's config stays as it is.
func emergencyConfig(cfg *config.Config, pool string, minAge config.Duration, force bool) *config.Config {
	ec := *cfg
	ec.Datasets = nil
	for _, d := range cfg.Datasets {
		if d.Pool() != pool {
			continue
		}
		if force || minAge < d.Rules.MinAge {
			d.Rules.MinAge = minAge
		}
		d.Rules.Pinned = append([]string(nil), d.Rules.Pinned...)
		ec.Datasets = append(ec.Datasets, d)
	}
	return &ec
}

// fillAttrs are the log attributes of a fill decision.
func fillAttrs(e config.Emergency, pool string, sp mover.Special) []any {
	return append([]any{"pool", pool, "fill", fmt.Sprintf("%.0f%%", emergency.FillPct(sp)),
		"start_at", e.StartAt.String(), "stop_at", e.StopAt.String()}, sp.Attrs()...)
}

// emergencyCheck is one check of the daemon, called with the
// mover lock held outside the schedule window: per pool of cfg the fill
// of the special class; an emergency run where it reached start_at and
// the cooldown is over. deadline is the start of the next schedule
// window. It returns the exit code of the runs (0 if none ran).
func emergencyCheck(ctx context.Context, log *slog.Logger, c *zfs.Client, cfg *config.Config, deadline time.Time,
	status func(string)) int {
	st, err := emergency.Load(emergency.Path(cfg.StateDir))
	if err != nil {
		log.Debug("emergency state unreadable, starting a new history", "err", err)
	}
	now := time.Now()
	var due []string
	fills := map[string]mover.Special{}
	for _, pool := range emergencyPools(cfg) {
		sp, err := readSpecial(ctx, c, pool)
		if err != nil {
			log.Debug("cannot read the SSD fill", "pool", pool, "err", err)
			continue
		}
		d := emergency.Decide(cfg.Emergency, sp, st.LastStart(pool), now)
		if !d.Start {
			if d.Why == "cooldown" {
				log.Debug("SSD above emergency.start_at: cooldown, no emergency run",
					append(fillAttrs(cfg.Emergency, pool, sp), "until", d.Until.Format(logx.Minute))...)
			}
			continue
		}
		due = append(due, pool)
		fills[pool] = sp
	}
	if len(due) == 0 {
		return 0
	}
	return emergencyRuns(ctx, log, nil, c, cfg, due, fills, nil, deadline, status, "daemon")
}

// emergencyRuns runs the emergency runs of pools with the
// mover lock held: recover open windows, correct unfinished nights and
// members back since a night (pending markers), then per pool one run. fills are the special classes the decision saw;
// minAge replaces emergency.min_age (run-once --emergency --min-age).
// command (daemon, run-once) is the hooks' ZFS_TIERD_COMMAND.
func emergencyRuns(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, pools []string,
	fills map[string]mover.Special, minAge *config.Duration, deadline time.Time, status func(string), command string) (code int) {
	if status == nil { // run-once --emergency
		status = func(string) {}
	}
	s, ctx, log := newRunSum(ctx, log, runlog.KindEmergency, command)
	s.begin(ctx, cfg, pools)
	defer func() { s.end(ctx, code) }()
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
		code = correctPending(ctx, log, out, c, cfg, g)
	}
	// Members back since a night are corrected before anything is
	// moved; the plans leave those still pending alone.
	code = max(code, correctMarked(ctx, log, out, c, cfg, g))
	for _, pool := range pools {
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			s.markCut()
			break
		}
		code = max(code, emergencyRun(ctx, log, out, c, cfg, g, pool, fills[pool], minAge, deadline, status))
	}
	return code
}

// emergencyRun is one emergency run on pool: the run of
// run-once on the datasets of the pool, with emergency.min_age, the
// oldest files first up to the budget, stopping after the batch that
// brings the fill below stop_at or when moving does not lower it.
func emergencyRun(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, g *guard,
	pool string, sp mover.Special, minAge *config.Duration, deadline time.Time, status func(string)) int {
	e := cfg.Emergency
	age := emergency.MinAgeOf(e)
	if minAge != nil {
		age = *minAge
	}
	budget := emergency.Budget(e, sp)
	start := time.Now()
	log.Warn("emergency run started: the SSD is filling up", append(fillAttrs(e, pool, sp),
		"min_age", age.String(), "budget", ui.Bytes(budget), "until", deadline.Format(logx.Minute))...)
	if out != nil {
		out.Println(emergencyStartLine(pool, emergency.FillPct(sp), e.StopAt))
	}
	path := emergency.Path(cfg.StateDir)
	rec := emergency.Run{Pool: pool, Started: start, FillBefore: emergency.FillPct(sp), Outcome: emergency.OutcomeStopped}
	summaryOf(ctx).emergencyOn(pool)
	// Recorded at once: a crash during the run still counts for the
	// cooldown.
	if err := emergency.Update(path, start, func(s *emergency.State) { s.Runs = append(s.Runs, rec) }); err != nil {
		log.Warn("cannot save the emergency run state", "err", err)
	}

	ecfg := emergencyConfig(cfg, pool, age, minAge != nil)
	if status == nil {
		status = func(string) {}
	}
	r, ok := newRunner(ctx, log, out, c, ecfg, g, start, deadline, func(s string) { status("emergency run: " + s) }, nil, false)
	if !ok {
		finishEmergency(log, path, rec, sp, 0, emergency.OutcomeFailed)
		return 1
	}
	r.env.Emergency = &mover.Emergency{Budget: budget}
	r.emergency = true
	tr := emergency.NewTracker(e, sp, func(ctx context.Context) (mover.Special, error) { return readSpecial(ctx, r.c, pool) })
	r.enough = func(ctx context.Context, p mover.Progress) string { return tr.Check(ctx, p.Done) }
	code := 0
	for _, d := range ecfg.Datasets {
		if !d.IsEnabled() {
			continue
		}
		if tr.Why != "" || ctx.Err() != nil || !time.Now().Before(deadline) {
			break
		}
		pd := r.plan(ctx, d)
		if pd == nil {
			continue
		}
		if r.move(ctx, pd) {
			code = 1
			break
		}
		tr.NextDataset(r.lastMoved)
		if tr.Why == "" {
			// The next dataset needs it only if the fill is still high.
			if now, err := readSpecial(ctx, r.c, pool); err == nil && now.Size > 0 {
				tr.Last = now
				if tr.Reached() {
					tr.Why = emergency.ReasonReached
				}
			}
		}
	}
	if code == 0 {
		code = r.finish(ctx, 0, "")
	}
	after := tr.Last
	if now, err := readSpecial(ctx, c, pool); err == nil && now.Size > 0 {
		after = now
		tr.Last = now
	}
	outcome := emergency.OutcomeShort
	switch {
	case code != 0:
		outcome = emergency.OutcomeFailed
	case tr.Why == emergency.ReasonNoProgress:
		outcome = emergency.OutcomeNoProgress
	case tr.Reached():
		outcome = emergency.OutcomeDone
	case ctx.Err() != nil || !time.Now().Before(deadline):
		outcome = emergency.OutcomeStopped
	}
	if outcome == emergency.OutcomeNoProgress {
		logNoProgress(ctx, r.c, log, ecfg, pool, tr)
	}
	finishEmergency(log, path, rec, after, tr.Moved, outcome)
	if outcome == emergency.OutcomeStopped {
		summaryOf(ctx).markCut()
	}
	if out != nil {
		out.Println(emergencyEndLine(pool, outcome, tr.Moved, rec.FillBefore, emergency.FillPct(after)))
	}
	logFrequent(log, cfg, pool)
	return code
}

// The terminal lines of an emergency run, fills in percent of the data
// limit: "emergency run on tank: SSD 92% → 75%" at the start,
// "emergency run on tank: done, moved 12G, SSD 92% → 74%" at the
// end, "emergency run on tank: SSD 92% → 75%, files older than 1h, up to
// 12G" for a dry run.
func emergencyStartLine(pool string, fill float64, stopAt config.Percent) string {
	return fmt.Sprintf("emergency run on %s: SSD %.0f%% → %s", pool, fill, stopAt)
}

func emergencyEndLine(pool, outcome string, moved uint64, before, after float64) string {
	return fmt.Sprintf("emergency run on %s: %s, moved %s, SSD %.0f%% → %.0f%%", pool, outcome, ui.Bytes(moved), before, after)
}

func emergencyDryLine(pool string, fill float64, stopAt config.Percent, age config.Duration, budget uint64) string {
	return fmt.Sprintf("%s, files older than %s, up to %s", emergencyStartLine(pool, fill, stopAt), age, ui.Bytes(budget))
}

// finishEmergency logs the end of an emergency run and stores it.
func finishEmergency(log *slog.Logger, path string, rec emergency.Run, after mover.Special, moved uint64, outcome string) {
	rec.Ended, rec.Moved, rec.Outcome = time.Now(), moved, outcome
	if after.Size > 0 {
		rec.FillAfter = emergency.FillPct(after)
	}
	log.Info(finishedMsg("emergency run finished", outcome, 0, moved, rec.Ended.Sub(rec.Started)),
		"pool", rec.Pool, "outcome", outcome, "moved", ui.Bytes(moved),
		"fill_before", fmt.Sprintf("%.0f%%", rec.FillBefore), "fill", fmt.Sprintf("%.0f%%", rec.FillAfter))
	err := emergency.Update(path, rec.Ended, func(s *emergency.State) {
		for i := len(s.Runs) - 1; i >= 0; i-- {
			if s.Runs[i].Pool == rec.Pool && s.Runs[i].Started.Equal(rec.Started) {
				s.Runs[i] = rec
				return
			}
		}
		s.Runs = append(s.Runs, rec)
	})
	if err != nil {
		log.Warn("cannot save the emergency run state", "err", err)
	}
}

// logNoProgress warns that moving did not lower the fill, with what
// holds the blocks: the space of the snapshots of every tree and the
// snapshot_shared setting.
func logNoProgress(ctx context.Context, c *zfs.Client, log *slog.Logger, cfg *config.Config, pool string, tr *emergency.Tracker) {
	var snaps, shared []string
	var fix []string
	for _, d := range cfg.Datasets {
		if !d.IsEnabled() {
			continue
		}
		shared = append(shared, d.Name+": "+d.Rules.SnapshotShared)
		fix = append(fix, emergency.NoProgressFix(d.Name))
		names, props, err := c.RecursiveProps(ctx, d.Name, "filesystem", "usedbysnapshots")
		if err != nil {
			continue
		}
		var sum uint64
		for _, n := range names {
			v, _ := strconv.ParseUint(props[n]["usedbysnapshots"].Value, 10, 64)
			sum += v
		}
		snaps = append(snaps, d.Name+": "+ui.Bytes(sum))
	}
	attrs := []any{"pool", pool, "moved", ui.Bytes(tr.Moved), "freed", ui.Bytes(tr.Freed()),
		"usedbysnapshots", strings.Join(snaps, ", "), "snapshot_shared", strings.Join(shared, ", ")}
	for _, f := range fix {
		attrs = append(attrs, "fix", f)
	}
	log.Warn(NoProgressRunMsg, attrs...)
}

// NoProgressRunMsg ends an emergency run whose moves do not lower the
// fill.
const NoProgressRunMsg = "emergency run stopped: the SSD fill does not drop"

// logFrequent logs the frequency hint of pool after an emergency run
// as check reports it.
func logFrequent(log *slog.Logger, cfg *config.Config, pool string) {
	st, err := emergency.Load(emergency.Path(cfg.StateDir))
	if err != nil {
		return
	}
	for _, n := range st.Notes(pool, nil, time.Now()) {
		if n.Msg != emergency.FrequentMsg {
			continue
		}
		attrs := n.Attrs
		for _, f := range n.Fix {
			attrs = append(attrs, "fix", f)
		}
		log.Log(context.Background(), n.Level, n.Msg, attrs...)
	}
}

// recordFill stores the special class fill of every pool of cfg as a
// sample (before or after the moves of a nightly run) for the fill trend
// of check, and returns the fills it read (nil without a state
// directory).
func recordFill(ctx context.Context, log *slog.Logger, c *zfs.Client, cfg *config.Config, when string) map[string]mover.Special {
	path := emergency.Path(cfg.StateDir)
	if path == "" {
		return nil
	}
	now := time.Now()
	samples := map[string]emergency.Sample{}
	fills := map[string]mover.Special{}
	for _, pool := range emergencyPools(cfg) {
		sp, err := readSpecial(ctx, c, pool)
		if err != nil || sp.Size == 0 {
			continue
		}
		samples[pool] = emergency.SampleOf(sp, when, now)
		fills[pool] = sp
	}
	if len(samples) == 0 {
		return fills
	}
	if err := emergency.Update(path, now, func(s *emergency.State) {
		for p, x := range samples {
			s.AddSample(p, x)
		}
	}); err != nil {
		log.Warn("cannot save the SSD fill sample", "err", err)
	}
	return fills
}

// emergencyDeadline is when a manual emergency run stops: the end of the
// schedule window if inside it, else the start of the next one.
func emergencyDeadline(s config.Schedule, now time.Time) time.Time {
	if _, end, inside := s.Window(now); inside {
		return end
	}
	return s.NextStart(now)
}

// manualPools returns the pools of cfg whose fill is above stop_at, with
// their special class; the others are reported.
func manualPools(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config) ([]string, map[string]mover.Special, bool) {
	var pools []string
	fills := map[string]mover.Special{}
	ok := true
	for _, pool := range emergencyPools(cfg) {
		sp, err := readSpecial(ctx, c, pool)
		if err != nil {
			log.Error("cannot read the SSD fill", "pool", pool, "err", err)
			ok = false
			continue
		}
		if emergency.Budget(cfg.Emergency, sp) == 0 {
			msg := "SSD fill below emergency.stop_at: nothing to do"
			if sp.Size == 0 {
				msg = "no special vdev: no emergency run"
			}
			if out != nil {
				out.Println(fmt.Sprintf("%s: %s (%.0f%%, stop_at %s)", pool, msg, emergency.FillPct(sp), cfg.Emergency.StopAt))
			} else {
				log.Info(msg, fillAttrs(cfg.Emergency, pool, sp)...)
			}
			continue
		}
		pools = append(pools, pool)
		fills[pool] = sp
	}
	return pools, fills, ok
}

// cmdRunOnceEmergency is run-once --emergency: one emergency run on every
// pool whose fill is above stop_at, now.
func cmdRunOnceEmergency(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, configPath, stateDir, lockPath string,
	minAge *config.Duration) int {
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
	// emergencyRuns marks its own lines.
	rlog := runLog(log, runlog.KindEmergency)
	warnBinary(rlog)
	cfg, err := readConfig(configPath, stateDir)
	if err != nil {
		logConfigErr(rlog, err)
		return 1
	}
	if tieringOff(rlog, cfg) {
		return 0
	}
	pools, fills, ok := manualPools(ctx, rlog, out, c, cfg)
	code := 0
	if !ok {
		code = 1
	}
	if len(pools) == 0 {
		return code
	}
	return max(code, emergencyRuns(ctx, log, out, c, cfg, pools, fills, minAge, emergencyDeadline(cfg.Schedule, time.Now()), nil, "run-once"))
}

// cmdDryRunEmergency is run-once --dry-run --emergency: what run-once --emergency
// would move (the plans with the emergency budget; the run itself stops
// earlier once the fill is below stop_at).
func cmdDryRunEmergency(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, minAge *config.Duration, lockPath string) int {
	if tieringOff(log, cfg) {
		return 0
	}
	pools, fills, ok := manualPools(ctx, log, out, c, cfg)
	code := 0
	if !ok {
		code = 1
	}
	for _, pool := range pools {
		sp := fills[pool]
		age := emergency.MinAgeOf(cfg.Emergency)
		if minAge != nil {
			age = *minAge
		}
		budget := emergency.Budget(cfg.Emergency, sp)
		if out != nil {
			out.Println(emergencyDryLine(pool, emergency.FillPct(sp), cfg.Emergency.StopAt, age, budget))
		} else {
			log.Info("emergency run preview", append(fillAttrs(cfg.Emergency, pool, sp), "min_age", age.String(),
				"budget", ui.Bytes(budget))...)
		}
		ecfg := emergencyConfig(cfg, pool, age, minAge != nil)
		code = max(code, dryRunWith(ctx, log, out, c, ecfg, &mover.Emergency{Budget: budget}, lockPath, nil))
	}
	return code
}

// adviceEnv is the environment of the special vdev advisor and the
// preflight in the runs; tests replace it.
var adviceEnv = func() check.Env {
	return check.Env{Disks: check.SystemEnv().Disks, ModuleParam: moduleParam, StateWrite: fsx.WriteTest}
}

// logAdvice logs what check reports and the run does not log itself,
// once per run: most users never run check after setup, the log of the
// nightly run is what they see. The special vdev advice (redundancy, SSD
// wear, power-loss protection, fill trend, emergency runs) is logged at
// most as a warning: it is no failure of the run. The rest
// (check.Preflight) keeps the level of check.
func logAdvice(ctx context.Context, log *slog.Logger, c *zfs.Client, cfg *config.Config) {
	env := adviceEnv()
	for _, pool := range emergencyPools(cfg) {
		vs, err := c.PoolVdevs(ctx, pool)
		if err != nil {
			continue // the run reports the pool
		}
		if !zfs.HasSpecial(vs) {
			continue
		}
		for _, f := range check.SpecialAdvice(ctx, c, pool, vs, env, cfg) {
			logFinding(ctx, log, f, min(f.Level, slog.LevelWarn))
		}
	}
	for _, f := range check.Preflight(ctx, c, cfg, env) {
		logFinding(ctx, log, f, f.Level)
	}
}

// logFinding logs a finding of check at level, with its scope as pool or
// dataset and its fix.
func logFinding(ctx context.Context, log *slog.Logger, f check.Finding, level slog.Level) {
	attrs := f.Attrs
	if key := scopeKey(f.Scope); key != "" && !slices.Contains(attrs, any(key)) {
		attrs = append([]any{key, f.Scope}, attrs...)
	}
	for _, fx := range f.Fix {
		attrs = append(attrs, "fix", fx)
	}
	log.Log(ctx, level, f.Msg, attrs...)
}

// scopeKey is the log attribute of a finding's scope: "pool",
// "dataset" or "" (global).
func scopeKey(scope string) string {
	switch {
	case scope == "":
		return ""
	case zfs.PoolOf(scope) == scope:
		return "pool"
	}
	return "dataset"
}
