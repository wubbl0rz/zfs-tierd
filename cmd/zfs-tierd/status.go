package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// statusInfo is what status shows. It is read without zdb and without
// walking a directory: zpool status -j, zfs get and the state files.
type statusInfo struct {
	now   time.Time
	pools []poolStatus
	// emergencyDays is the span of the emergency run counts.
	emergencyDays int
	// last is the last run in the history (nil: none).
	last *runlog.Run
	// days > 0: runs are those of the last days days.
	days int
	// verbose: list every path of the keep list.
	verbose bool
	runs    []runlog.Run
	// The daemon and the schedule.
	daemon                daemonState
	runPID                int
	runActive             bool
	schedule              string
	sched                 config.Schedule
	inWindow              bool
	windowEnd, nextWindow time.Time
	// firstNight is the start of the first nightly run still to come
	// (the current one inside the schedule).
	firstNight         time.Time
	datasets, disabled int
	// placed are the datasets in config order, the enabled ones with
	// their data from the last run that planned them.
	placed []datasetPlaced
	// problems are the warnings and errors of the last run (nil: none
	// recorded).
	problems                *runlog.Problems
	windows, markers, night []string
	// windowFix: the commands that close each open window.
	windowFix map[string][]string
	badNights []string
	// kept is the keep list of move --to ssd, unexpired entries, by
	// the time they go back to the HDDs; pinned the paths of the pins
	// (zfs-tierd pin).
	kept   []keptPath
	pinned []string
	// metrics is the metrics line ("": off); metricsListen
	// metrics.listen, metricsDown the daemon's marker while it cannot
	// listen there (nil: it can, or no daemon runs).
	metrics       string
	metricsListen string
	metricsDown   *metricsMark
	// metricsServed: the running daemon's marker says it listens on
	// metricsListen (not on the address of an older config).
	metricsServed bool
	// errs are the state files that could not be read (exit 1).
	errs []error
}

// poolStatus is the SSD and the HDDs of one pool.
type poolStatus struct {
	pool string
	sp   mover.Special
	// hddUsed and hddSize are those of the normal vdevs.
	hddUsed, hddSize uint64
	// state is the pool's state (ONLINE, SUSPENDED …; "": unknown).
	state     string
	err       error
	trend     emergency.Trend
	hasTrend  bool
	emergency []emergency.Run // within emergencyDays, oldest first
}

// datasetPlaced is an enabled dataset and where its data was after the
// last run that planned it (placed nil: no run did).
type datasetPlaced struct {
	name    string
	enabled bool
	placed  *runlog.Placed
	at      time.Time
}

// poolSpace is what status reads of a pool's vdevs, and its state.
type poolSpace struct {
	ssd              mover.Special
	hddUsed, hddSize uint64
	state            string
}

// keptPath is one entry of the keep list: the path moved to the SSD by
// hand and the first window after the entry expires.
type keptPath struct {
	path string
	back time.Time
}

// daemonState is what systemd and the daemon lock tell.
type daemonState struct {
	// unit: systemd knows zfs-tierd.service; active is its ActiveState,
	// text its StatusText. noUnit: there is no zfs-tierd.service (or no
	// systemd at all).
	unit, noUnit bool
	active, text string
	// pid of the process holding the daemon lock (running).
	pid     int
	running bool
	// invalid: the running daemon keeps a previous config, or runs
	// recover-only, because its config file is invalid (nil: not).
	invalid *configMark
	// changed: the config file differs from the one the running daemon
	// read.
	changed bool
}

// statusSources are the readers of status; tests replace them.
type statusSources struct {
	space   func(ctx context.Context, pool string) (poolSpace, error)
	windows func(ctx context.Context) ([]zfs.OpenWindow, error)
	// unclosed sorts out the windows recover leaves open (nil: none).
	unclosed func(ctx context.Context, s *zfs.Scope, ws []zfs.OpenWindow) []zfs.Unclosed
	markers  func(ctx context.Context, pool string) ([]zfs.Marked, error)
	systemd  func(ctx context.Context) (map[string]string, error)
	holder   func(path string) (int, bool)
	// mark reads the daemon's config marker (nil: none); sum is
	// fileSum.
	mark func(path string) (configMark, bool)
	sum  func(path string) string
	// metricsMark reads the daemon's metrics marker (nil: none).
	metricsMark func(path string) (metricsMark, bool)
	// places maps the dataset GUIDs of a pool's filesystems to where
	// they are now (nil: unknown).
	places   func(ctx context.Context, pool string) (map[uint64]mover.KeepPlace, error)
	lockPath string
}

// systemdTimeout bounds systemctl show.
const systemdTimeout = 5 * time.Second

// systemctlShow reads the state of zfs-tierd.service; an error without
// systemd.
func systemctlShow(ctx context.Context) (map[string]string, error) {
	path, err := exec.LookPath("systemctl")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, systemdTimeout)
	defer cancel()
	b, err := exec.CommandContext(ctx, path, "show", "zfs-tierd.service",
		"--property=LoadState,ActiveState,StatusText").Output()
	if err != nil {
		return nil, err
	}
	return parseShow(b), nil
}

// parseShow parses the KEY=VALUE lines of systemctl show.
func parseShow(b []byte) map[string]string {
	m := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), "="); ok {
			m[k] = v
		}
	}
	return m
}

// windowFix returns the commands that close the open windows ws, per
// dataset: recover for the ones it closes, else what recovery logs for
// them (zfs.Unclosed).
func windowFix(ctx context.Context, src statusSources, cfg *config.Config, ws []zfs.OpenWindow) map[string][]string {
	if len(ws) == 0 {
		return nil
	}
	m := map[string][]string{}
	for _, w := range ws {
		m[w.Dataset] = []string{"zfs-tierd recover"}
	}
	if src.unclosed != nil {
		for _, u := range src.unclosed(ctx, check.Scope(cfg), ws) {
			m[u.Dataset] = u.Fix()
		}
	}
	return m
}

// windowFixes are the commands of all open windows, each once.
func (si *statusInfo) windowFixes() []string {
	var fix []string
	for _, w := range si.windows {
		for _, f := range si.windowFix[w] {
			if !slices.Contains(fix, f) {
				fix = append(fix, f)
			}
		}
	}
	return fix
}

// cmdStatus shows the SSD fill and its forecast per pool, the last run,
// the daemon and the schedule; with days > 0 also the runs of the last
// days days. Exit 1 if a state file cannot be read.
func cmdStatus(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, lockPath string, days int, verbose bool) int {
	return statusWith(ctx, log, out, cfg, statusSourcesFor(log, c, lockPath), days, verbose, time.Now())
}

// statusSourcesFor are the readers of status on the system.
func statusSourcesFor(log *slog.Logger, c *zfs.Client, lockPath string) statusSources {
	return statusSources{
		space:   func(ctx context.Context, pool string) (poolSpace, error) { return readSpace(ctx, c, pool) },
		windows: c.OpenWindows,
		unclosed: func(ctx context.Context, s *zfs.Scope, ws []zfs.OpenWindow) []zfs.Unclosed {
			return c.Unclosed(ctx, s, ws, true)
		},
		markers:     c.Markers,
		systemd:     systemctlShow,
		holder:      func(p string) (int, bool) { return runActive(log, p) },
		mark:        readConfigMark,
		sum:         fileSum,
		metricsMark: readMetricsMark,
		places: func(ctx context.Context, pool string) (map[uint64]mover.KeepPlace, error) {
			return mover.KeepPlaces(ctx, c, pool)
		},
		lockPath: lockPath,
	}
}

// readSpace reads the state, the SSD and the HDDs of pool from one
// `zpool status -j`: it answers at once also for a SUSPENDED pool.
func readSpace(ctx context.Context, c *zfs.Client, pool string) (poolSpace, error) {
	js, err := c.R.Run(ctx, "zpool", "status", "-j", "--json-int", pool)
	if err != nil {
		return poolSpace{}, err
	}
	var sp poolSpace
	if h, err := zfs.ParsePoolHealth(js, pool); err == nil {
		sp.state = h.State
	}
	vs, err := zfs.ParseStatusJSON(js, pool)
	if err != nil {
		return sp, err
	}
	sp.ssd = mover.SpecialOf(vs, mover.ReservePct(moduleParam))
	sp.hddUsed, sp.hddSize = zfs.NormalSpace(vs)
	return sp, nil
}

// statusWith is status with the readers src at now.
func statusWith(ctx context.Context, log *slog.Logger, out *ui.Out, cfg *config.Config, src statusSources, days int, verbose bool, now time.Time) int {
	si := gatherStatus(ctx, log, cfg, src, days, now)
	si.verbose = verbose
	if out != nil {
		printStatus(out, si)
	} else {
		logStatus(log, si)
	}
	return statusExit(log, si)
}

// statusExit logs the state files that could not be read: exit 1, also
// for a pool whose datasets cannot be read (SUSPENDED …), like recover.
func statusExit(log *slog.Logger, si *statusInfo) int {
	for _, err := range si.errs {
		log.Error("cannot read the state", "err", err)
	}
	if len(si.errs) > 0 || si.unreachable() {
		return 1
	}
	return 0
}

// unreachable: a pool's datasets cannot be read.
func (si *statusInfo) unreachable() bool {
	return slices.ContainsFunc(si.pools, func(ps poolStatus) bool { return ps.unreachable() != nil })
}

// statusPools returns the pools of the datasets of cfg, in config order.
func statusPools(cfg *config.Config) []string {
	var out []string
	seen := map[string]bool{}
	for _, d := range cfg.Datasets {
		if !seen[d.Pool()] {
			seen[d.Pool()] = true
			out = append(out, d.Pool())
		}
	}
	return out
}

// gatherStatus reads everything status shows.
func gatherStatus(ctx context.Context, log *slog.Logger, cfg *config.Config, src statusSources, days int, now time.Time) *statusInfo {
	si := &statusInfo{now: now, days: days, emergencyDays: int(emergency.FrequentWindow.Hours() / 24)}
	if days > 0 {
		si.emergencyDays = days
	}
	st, err := emergency.Load(emergency.Path(cfg.StateDir))
	if err != nil {
		si.errs = append(si.errs, err)
	}
	for _, pool := range statusPools(cfg) {
		ps := poolStatus{pool: pool}
		var sp poolSpace
		sp, ps.err = src.space(ctx, pool)
		ps.sp, ps.hddUsed, ps.hddSize, ps.state = sp.ssd, sp.hddUsed, sp.hddSize, sp.state
		ps.trend, ps.hasTrend = st.Trend(pool)
		ps.emergency = st.Recent(pool, now, time.Duration(si.emergencyDays)*24*time.Hour)
		si.pools = append(si.pools, ps)
	}

	runs, err := runlog.Load(cfg.StateDir)
	if err != nil {
		si.errs = append(si.errs, err)
	}
	if len(runs) > 0 {
		si.last = &runs[len(runs)-1]
	}
	if days > 0 {
		si.runs = runlog.Since(runs, now.Add(-time.Duration(days)*24*time.Hour))
	}

	switch m, err := src.systemd(ctx); {
	case err == nil && m["LoadState"] == "loaded":
		si.daemon.unit, si.daemon.active, si.daemon.text = true, m["ActiveState"], m["StatusText"]
	case err == nil && m["LoadState"] == "not-found", errors.Is(err, exec.ErrNotFound):
		si.daemon.noUnit = true
	case err != nil:
		log.Debug("cannot ask systemd about zfs-tierd.service", "err", err)
	}
	si.daemon.pid, si.daemon.running = src.holder(filepath.Join(filepath.Dir(src.lockPath), daemonLockName))
	if si.daemon.running && src.mark != nil {
		if m, ok := src.mark(configMarkPath(src.lockPath)); ok {
			if m.invalid() {
				si.daemon.invalid = &m
			}
			si.daemon.changed = src.sum != nil && sameFile(m.Path, cfg.Path) && m.Sum != src.sum(cfg.Path)
		}
	}
	si.runPID, si.runActive = src.holder(src.lockPath)
	var mm metricsMark
	mok := false
	if l := cfg.Metrics.Listen; l != "" && si.daemon.running && src.metricsMark != nil {
		mm, mok = src.metricsMark(metricsMarkPath(src.lockPath))
		mok = mok && mm.Listen == l
	}
	si.metrics = metricsText(cfg.Metrics.Listen, mm, mok, now)
	si.metricsListen = cfg.Metrics.Listen
	if mok && mm.Err != "" {
		si.metricsDown = &mm
	}
	si.metricsServed = mok && mm.Err == "" && mm.Addr != ""

	si.schedule, si.sched = cfg.Schedule.String(), cfg.Schedule
	si.nextWindow = cfg.Schedule.NextStart(now)
	si.firstNight = si.nextWindow
	if start, end, inside := cfg.Schedule.Window(now); inside {
		si.inWindow, si.windowEnd = true, end
		// Tonight's run counts unless it is over.
		if si.last == nil || si.last.Kind != runlog.KindNight || si.last.Started.Before(start) {
			si.firstNight = start
		}
	}
	for _, d := range cfg.Datasets {
		si.datasets++
		dp := datasetPlaced{name: d.Name, enabled: d.IsEnabled()}
		if !dp.enabled {
			si.disabled++
		} else if p, r := runlog.PlacedOf(runs, d.Name); p != nil {
			dp.placed, dp.at = p, r.Started
		}
		si.placed = append(si.placed, dp)
	}
	if si.problems, err = runlog.LoadProblems(cfg.StateDir); err != nil {
		si.errs = append(si.errs, err)
	}

	ws, err := src.windows(ctx)
	if err != nil {
		log.Warn("cannot list open windows", "err", err)
	}
	for _, w := range ws {
		si.windows = append(si.windows, w.Dataset)
	}
	si.windowFix = windowFix(ctx, src, cfg, ws)
	for _, ps := range si.pools {
		if ps.unreachable() != nil {
			// zfs get fails on it or leaves it out; its line says so.
			continue
		}
		pool := ps.pool
		ms, err := src.markers(ctx, pool)
		if err != nil {
			log.Warn("cannot list correction markers", "pool", pool, "err", err)
			continue
		}
		for _, m := range ms {
			si.markers = append(si.markers, m.Dataset)
		}
	}
	// The keep list is only read: its paths are not looked at, so no size.
	keep, err := mover.LoadKeep(cfg.StateDir)
	if err != nil {
		log.Warn(mover.KeepUnreadableMsg, "err", err)
	}
	places := map[string]map[uint64]mover.KeepPlace{}
	for _, e := range keep {
		if e.Expired(now) {
			continue
		}
		if e.GUID != 0 && src.places != nil {
			pool, _, _ := strings.Cut(e.Member, "/")
			m, ok := places[pool]
			if !ok {
				if m, err = src.places(ctx, pool); err != nil {
					log.Debug("cannot read the filesystems of the keep list", "pool", pool, "err", err)
				}
				places[pool] = m
			}
			if m != nil {
				pl, ok := m[e.GUID]
				if !ok || !inConfigured(cfg, pl.Name) {
					// Destroyed or renamed out of every tree: keeps nothing.
					continue
				}
				e = e.At(pl)
			}
		}
		if e.Pinned {
			si.pinned = append(si.pinned, e.Path)
			continue
		}
		si.kept = append(si.kept, keptPath{path: e.Path, back: movesAt(cfg.Schedule, e.Until, now)})
	}
	slices.SortStableFunc(si.kept, func(a, b keptPath) int { return a.back.Compare(b.back) })
	slices.Sort(si.pinned)
	nights, bad, err := night.Store{Dir: cfg.StateDir}.All()
	if err != nil {
		si.errs = append(si.errs, err)
	}
	for _, n := range nights {
		si.night = append(si.night, n.Pool)
	}
	for p, err := range bad {
		si.badNights = append(si.badNights, p)
		si.errs = append(si.errs, err)
	}
	return si
}

// inConfigured reports whether the filesystem name is a configured
// dataset or below one.
func inConfigured(cfg *config.Config, name string) bool {
	return slices.ContainsFunc(cfg.Datasets, func(d config.Dataset) bool {
		return name == d.Name || strings.HasPrefix(name, d.Name+"/")
	})
}

// unreachable is the pool when its datasets cannot be read (SUSPENDED,
// FAULTED …: zfs get leaves it out, so its windows are unknown), nil
// otherwise. A pool that is not imported shows as unknown fill.
func (ps poolStatus) unreachable() *zfs.UnreachablePool {
	switch ps.state {
	case "", "ONLINE", "DEGRADED":
		return nil
	}
	return &zfs.UnreachablePool{Pool: ps.pool, State: ps.state}
}

// unreachableFix is the fix of an unreachable pool, as check and the
// health gate give it.
func unreachableFix(pool string) string { return "zpool status -v " + shell.Quote(pool) }

// fillText is "101M of 2.91G (3%)" of the data limit, "no SSD"
// without a special vdev.
func (ps poolStatus) fillText() string {
	switch {
	case ps.err != nil:
		return "unknown"
	case ps.noSSD():
		return "no SSD"
	}
	return ui.Fill(ps.sp.Alloc, ps.sp.DataLimit())
}

// noSSD: the pool has no special vdev.
func (ps poolStatus) noSSD() bool {
	return ps.err == nil && (ps.sp.Size == 0 || ps.sp.DataLimit() == 0)
}

// hddText is "800M of 7.75G (10%)" of the normal vdevs.
func (ps poolStatus) hddText() string {
	if ps.err != nil {
		return "unknown"
	}
	return ui.Fill(ps.hddUsed, ps.hddSize)
}

// writesText, roomText and fullText are the forecast cells: a value,
// or "-" while nightly runs are missing (forecastText).
func (ps poolStatus) writesText() string {
	if ps.writeNights() > 0 {
		return "-"
	}
	if ps.trend.PerDay <= 0 {
		return "none"
	}
	return ui.Bytes(uint64(ps.trend.PerDay))
}

// roomText is also "-" when nothing stays on the SSD by day: no days
// to count, and WRITES/DAY already says "none".
func (ps poolStatus) roomText() string {
	switch {
	case ps.writeNights() > 0:
		return "-"
	case ps.trend.Room <= 0:
		return "none"
	case ps.trend.PerDay <= 0:
		return "-"
	}
	return daysText(ps.trend.RoomDays)
}

func (ps poolStatus) fullText() string {
	switch {
	case ps.full():
		return "full"
	case ps.fullNights() > 0:
		return "-"
	case ps.trend.NightPerDay <= 0:
		return "not growing"
	}
	return "in ~" + daysText(ps.trend.FullDays)
}

// writeNights is how many nightly runs WRITES/DAY still needs: the
// writes are measured from the end of one run to the start of the next.
func (ps poolStatus) writeNights() int {
	switch {
	case !ps.hasTrend:
		return 2
	case ps.trend.WriteSpan < emergency.MinTrendSpan:
		return 1
	}
	return 0
}

// fullNights is how many nightly runs SSD FULL still needs, one a day.
func (ps poolStatus) fullNights() int {
	if !ps.hasTrend {
		return emergency.MinTrendNights
	}
	n := emergency.MinTrendNights - ps.trend.Nights
	if short := time.Duration(emergency.MinTrendDays)*24*time.Hour - ps.trend.Span; short > 0 {
		n = max(n, int((short+24*time.Hour-1)/(24*time.Hour)))
	}
	return max(n, 0)
}

// full: no room is left on the SSD after the last nightly run.
func (ps poolStatus) full() bool { return ps.hasTrend && ps.trend.Room <= 0 }

// forecastCols are the forecast columns, in table order.
var forecastCols = []string{"WRITES/DAY", "ROOM", "SSD FULL"}

// forecastText is the line below the pool table while a forecast cell
// is "-": the nightly run after which each column is known, columns
// known at the same time together; "" when all are known.
func (si *statusInfo) forecastText() string {
	need := make([]int, len(forecastCols))
	for _, ps := range si.pools {
		if ps.noSSD() {
			continue
		}
		w, f := ps.writeNights(), ps.fullNights()
		r := w
		if ps.full() {
			r, f = 0, 0
		}
		need[0], need[1], need[2] = max(need[0], w), max(need[1], r), max(need[2], f)
	}
	if slices.Max(need) == 0 {
		return ""
	}
	if !si.daemonUp() {
		return "needs nightly runs"
	}
	var parts []string
	at := si.firstNight
	for n := 1; n <= slices.Max(need); n++ {
		var cols []string
		for i, c := range forecastCols {
			if need[i] == n {
				cols = append(cols, c)
			}
		}
		if len(cols) > 0 {
			parts = append(parts, andList(cols)+" from "+ui.WhenAt(at, si.now))
		}
		at = si.sched.NextStart(at)
	}
	return strings.Join(parts, ", ")
}

// andList is "A", "A and B", "A, B and C".
func andList(s []string) string {
	if len(s) < 2 {
		return strings.Join(s, "")
	}
	return strings.Join(s[:len(s)-1], ", ") + " and " + s[len(s)-1]
}

// daemonUp: the daemon runs, so nightly runs will come.
func (si *statusInfo) daemonUp() bool {
	return si.daemon.running || si.daemon.unit && si.daemon.active == "active"
}

// daysText is "0.4 days", "12 days".
func daysText(d float64) string {
	if d < 10 {
		return strconv.FormatFloat(d, 'f', 1, 64) + " days"
	}
	return fmt.Sprintf("%.0f days", d)
}

// emergencyText is "none" or "2, last Mon 14 Dec 15:20 done".
func (ps poolStatus) emergencyText(now time.Time) string {
	if len(ps.emergency) == 0 {
		return "none"
	}
	l := ps.emergency[len(ps.emergency)-1]
	return fmt.Sprintf("%d, last %s %s", len(ps.emergency), ui.WhenAt(l.Started, now), l.Outcome)
}

// runText is the summary of a run on one line.
func runText(r runlog.Run, now time.Time) string {
	kind := r.Kind
	if p := runPools(r); p != "" {
		kind += " " + p
	}
	return fmt.Sprintf("%s, %s, %s: %s, moved %s (%s), %d skipped, %s",
		kind, ui.WhenAt(r.Started, now), ui.Duration(r.Duration()), r.Result,
		ui.Plural(r.Files, "file"), ui.Bytes(r.Bytes), r.Skipped, ui.Plural(r.Errors, "error"))
}

// configChangedState: the daemon runs with an older config file.
const configChangedState = "config changed since read"

// startFix starts the installed but stopped daemon.
const startFix = "systemctl enable --now zfs-tierd"

// logFix shows why the daemon failed.
const logFix = "journalctl -u zfs-tierd -n 50"

// noUnitText is the daemon of a binary installed without its unit.
const noUnitText = "not running, no zfs-tierd.service"

// daemonState describes the daemon: "active: idle, next run 02:00",
// "not running"; fix is the command that starts it, if it applies.
func (si *statusInfo) daemonState() (state, fix string) {
	d := si.daemon
	switch {
	case d.changed:
		return "running, " + configChangedState, reloadFix
	case d.invalid != nil:
		return d.invalid.state(si.now), d.invalid.Fix
	case d.unit && d.active == "active" && d.text != "":
		return "active: " + d.text, ""
	case d.unit && d.running:
		return fmt.Sprintf("%s, running outside systemd (pid %d)", d.active, d.pid), ""
	case d.unit && d.active == "inactive":
		return "not running", startFix
	case d.unit && d.active == "failed":
		// A restart rarely helps before the cause is known.
		return "failed", logFix
	case d.unit:
		return d.active, ""
	case d.running:
		return fmt.Sprintf("running (pid %d)", d.pid), ""
	}
	return "not running", ""
}

// daemonText is the daemon line and its fix ("" if none).
func (si *statusInfo) daemonText() (text, fix string) {
	state, fix := si.daemonState()
	if fix == "" && si.daemon.noUnit && !si.daemon.running {
		return noUnitText, ""
	}
	return state, fix
}

// fixKey marks a fix line among the lines of the status screen.
const fixKey = "\x00fix"

// keptText is "3 paths, until Fri 18 Dec 02:00", with " (first)"
// when the entries expire on different dates.
func (si *statusInfo) keptText() string {
	first := si.kept[0].back
	t := fmt.Sprintf("%s, until %s", ui.Plural(len(si.kept), "path"), ui.WhenAt(first, si.now))
	if !si.kept[len(si.kept)-1].back.Equal(first) {
		t += " (first)"
	}
	return t
}

// pinnedMsg names the pins on the status screen and in the log.
const pinnedMsg = "pinned on SSD"

// keptMsg names the keep list on the status screen and in the log.
const keptMsg = "kept on SSD"

// scheduleText is "02:00-06:00, next Wed 16 Dec 02:00" or
// "02:00-06:00, in the schedule until 06:00".
func (si *statusInfo) scheduleText() string {
	if si.inWindow {
		return fmt.Sprintf("%s, in the schedule until %s", si.schedule, si.windowEnd.Format("15:04"))
	}
	return fmt.Sprintf("%s, next %s", si.schedule, ui.WhenAt(si.nextWindow, si.now))
}

// problemsFix lists every problem of the last run with its fix.
const problemsFix = "zfs-tierd status -v"

// oneProblem: the last run had exactly one problem, with its message.
func (si *statusInfo) oneProblem() bool {
	p := si.problems
	return p.Warnings+p.Errors == 1 && len(p.List) == 1
}

// problemsText is the problems line, "1 warning, run of Thu 17 Dec
// 02:00"; with exactly one problem its message without the error. fixes
// are the lines below: that problem's own fixes, else problemsFix (none
// if no message was kept). text is "" if the last run had none.
func (si *statusInfo) problemsText() (text string, fixes []string) {
	p := si.problems
	if p == nil || p.None() {
		return "", nil
	}
	text = problemCounts(p)
	if len(p.List) > 0 {
		fixes = []string{problemsFix}
	}
	if si.oneProblem() {
		text = p.List[0].Message
		if len(p.List[0].Fixes) > 0 {
			fixes = p.List[0].Fixes
		}
	}
	run := "run"
	if p.Kind == runlog.KindDryRun {
		run = "dry run"
	}
	return fmt.Sprintf("%s, %s of %s", text, run, ui.WhenAt(p.Started, si.now)), fixes
}

// problemCounts is "1 error, 2 warnings".
func problemCounts(p *runlog.Problems) string {
	var c []string
	if p.Errors > 0 {
		c = append(c, ui.Plural(p.Errors, "error"))
	}
	if p.Warnings > 0 {
		c = append(c, ui.Plural(p.Warnings, "warning"))
	}
	return strings.Join(c, ", ")
}

// cells are the ON SSD and ON HDD cells of a dataset, "-" if no run
// planned it.
func (dp datasetPlaced) cells() (ssd, hdd string) {
	if !dp.enabled {
		return "disabled", "disabled"
	}
	if dp.placed == nil {
		return "-", "-"
	}
	return ui.Bytes(dp.placed.SSD), ui.Bytes(dp.placed.HDD)
}

// forecastMsg heads the line of the forecast still to come.
const forecastMsg = "forecast"

// noRunsMsg is the last run line of a fresh installation.
const noRunsMsg = "no run recorded yet"

// printStatus renders the status screen.
func printStatus(out *ui.Out, si *statusInfo) {
	if len(si.pools) > 0 {
		rows := make([][]string, len(si.pools))
		for i, ps := range si.pools {
			rows[i] = []string{ps.pool, ps.fillText(), ps.hddText(), ps.writesText(), ps.roomText(), ps.fullText(),
				ps.emergencyText(si.now)}
		}
		out.NewTable(ui.Col{Name: "POOL"}, ui.Col{Name: "SSD FILL"}, ui.Col{Name: "HDD FILL"},
			ui.Col{Name: "WRITES/DAY", Right: true}, ui.Col{Name: "ROOM", Right: true}, ui.Col{Name: "SSD FULL", Right: true},
			ui.Col{Name: fmt.Sprintf("EMERGENCY RUNS (%dD)", si.emergencyDays)}).Rows(rows)
		if f := si.forecastText(); f != "" {
			out.Printf("%s  %s\n", forecastMsg+":", f)
		}
		out.Println("")
	}
	if len(si.placed) > 0 {
		cols := []ui.Col{{Name: "DATASET"}, {Name: "ON SSD", Right: true}, {Name: "ON HDD", Right: true}}
		if si.verbose {
			cols = append(cols, ui.Col{Name: "STARTED"})
		}
		rows := make([][]string, len(si.placed))
		for i, dp := range si.placed {
			ssd, hdd := dp.cells()
			rows[i] = []string{dp.name, ssd, hdd}
			if si.verbose {
				at := "-"
				if dp.placed != nil {
					at = ui.WhenAt(dp.at, si.now)
				}
				rows[i] = append(rows[i], at)
			}
		}
		out.NewTable(cols...).Rows(rows)
		out.Println("")
	}
	last := noRunsMsg
	if si.last != nil {
		last = runText(*si.last, si.now)
	}
	run, fix := si.daemonText()
	if si.runActive {
		run += fmt.Sprintf(", run in progress (pid %d)", si.runPID)
	}
	var kv [][2]string
	for _, ps := range si.pools {
		if u := ps.unreachable(); u != nil {
			kv = append(kv, [2]string{"pool", strings.TrimPrefix(u.Msg(), "pool ")}, [2]string{fixKey, unreachableFix(ps.pool)})
		}
	}
	kv = append(kv, [2]string{"last run", last})
	if p, pfixes := si.problemsText(); p != "" {
		kv = append(kv, [2]string{"problems", p})
		switch l := si.problems.List; {
		case !si.verbose:
			for _, f := range pfixes {
				kv = append(kv, [2]string{fixKey, f})
			}
		case si.oneProblem() && l[0].Err == "":
			for _, f := range l[0].Fixes {
				kv = append(kv, [2]string{fixKey, f})
			}
		default:
			// Every message with its own fixes below it.
			for _, m := range l {
				kv = append(kv, [2]string{"", m.Text()})
				for _, f := range m.Fixes {
					kv = append(kv, [2]string{"", "  " + f})
				}
			}
		}
	}
	kv = append(kv, [2]string{"daemon", run})
	if fix != "" {
		kv = append(kv, [2]string{fixKey, fix})
	}
	kv = append(kv, [2]string{"schedule", si.scheduleText()})
	if si.metrics != "" {
		kv = append(kv, [2]string{"metrics", si.metrics})
	}
	for _, w := range si.windows {
		v := w
		if si.runActive {
			v += ", run in progress"
		}
		kv = append(kv, [2]string{"open window", v})
	}
	if len(si.windows) > 0 && !si.runActive {
		for _, f := range si.windowFixes() {
			kv = append(kv, [2]string{fixKey, f})
		}
	}
	for _, m := range si.markers {
		kv = append(kv, [2]string{"correction marker", m})
	}
	for _, p := range si.night {
		kv = append(kv, [2]string{"unfinished night", p + ": corrected at the next run"})
	}
	if len(si.pinned) > 0 {
		kv = append(kv, [2]string{pinnedMsg, ui.Plural(len(si.pinned), "path")})
		if si.verbose {
			for _, p := range si.pinned {
				kv = append(kv, [2]string{"", p})
			}
		}
	}
	if len(si.kept) > 0 {
		kv = append(kv, [2]string{keptMsg, si.keptText()})
		if si.verbose {
			dw := 0
			for _, k := range si.kept {
				dw = max(dw, len(ui.WhenAt(k.back, si.now)))
			}
			for _, k := range si.kept {
				kv = append(kv, [2]string{"", fmt.Sprintf("%-*s  %s", dw, ui.WhenAt(k.back, si.now), k.path)})
			}
		}
	}
	w := 0
	for _, l := range kv {
		if l[0] != fixKey {
			w = max(w, len(l[0])+1)
		}
	}
	for _, l := range kv {
		k := l[0]
		switch k {
		case fixKey:
			out.Printf("  %s\n", ui.Safe(l[1]))
			continue
		case "":
		default:
			k += ":"
		}
		out.Printf("%-*s  %s\n", w, k, ui.Safe(l[1]))
	}
	if si.days == 0 {
		return
	}
	out.Println("")
	if len(si.runs) == 0 {
		out.Println(fmt.Sprintf("no runs in the last %s", ui.Plural(si.days, "day")))
		return
	}
	rows := make([][]string, len(si.runs))
	for i, r := range si.runs {
		kind := r.Kind
		if p := runPools(r); p != "" {
			kind += " " + p
		}
		rows[i] = []string{ui.WhenAt(r.Started, si.now), kind, count(r.Files), size(r.Bytes), count(r.Skipped), count(r.Errors), r.Result}
	}
	out.NewTable(ui.Col{Name: "STARTED"}, ui.Col{Name: "KIND"}, ui.Col{Name: "FILES", Right: true},
		ui.Col{Name: "SIZE", Right: true}, ui.Col{Name: "SKIPPED", Right: true}, ui.Col{Name: "ERRORS", Right: true},
		ui.Col{Name: "STATUS"}).Rows(rows)
}

// logStatus logs the status as records (journald, --log-format).
func logStatus(log *slog.Logger, si *statusInfo) {
	for _, ps := range si.pools {
		attrs := []any{"pool", ps.pool, "fill", ps.fillText(), "hdd_fill", ps.hddText()}
		if ps.err != nil {
			attrs = append(attrs, "err", ps.err)
		}
		// The words of the screen, and the numbers when known.
		if w := ps.writesText(); w != "-" {
			attrs = append(attrs, "writes_per_day", w)
		}
		if r := ps.roomText(); r != "-" {
			attrs = append(attrs, "room", r)
		}
		if ps.trend.RoomDays > 0 && ps.writeNights() == 0 {
			attrs = append(attrs, "room_days", fmt.Sprintf("%.1f", ps.trend.RoomDays))
		}
		if f := ps.fullText(); f != "-" {
			attrs = append(attrs, "ssd_full", f)
		}
		if ps.trend.NightPerDay > 0 && ps.fullNights() == 0 {
			attrs = append(attrs, "full_in_days", fmt.Sprintf("%.0f", ps.trend.FullDays))
		}
		attrs = append(attrs, "emergency_runs", len(ps.emergency), "emergency_days", si.emergencyDays)
		if n := len(ps.emergency); n > 0 {
			attrs = append(attrs, "last_emergency", ps.emergency[n-1].Started.Format(logx.Minute),
				"last_emergency_outcome", ps.emergency[n-1].Outcome)
		}
		log.Info("SSD fill", attrs...)
		if u := ps.unreachable(); u != nil {
			log.Warn(u.Msg(), "pool", ps.pool, "state", ps.state, "fix", unreachableFix(ps.pool))
		}
	}
	if f := si.forecastText(); f != "" {
		log.Info(forecastMsg, "forecast", f)
	}
	for _, dp := range si.placed {
		attrs := []any{"dataset", dp.name, "enabled", ui.YesNo(dp.enabled)}
		if p := dp.placed; p != nil {
			attrs = append(attrs, "on_ssd", ui.Bytes(p.SSD), "on_hdd", ui.Bytes(p.HDD), "run_started", dp.at.Format(logx.Minute))
		}
		log.Info("dataset", attrs...)
	}
	if si.last == nil {
		log.Info(noRunsMsg)
	} else {
		log.Info("last run", runAttrs(*si.last)...)
	}
	if p := si.problems; p != nil && !p.None() {
		_, fixes := si.problemsText()
		attrs := []any{"kind", p.Kind, "started", p.Started.Format(logx.Minute), "warnings", p.Warnings, "errors", p.Errors}
		for _, f := range fixes {
			attrs = append(attrs, "fix", f)
		}
		log.Warn("problems in the last run", attrs...)
		if si.verbose {
			for _, m := range p.List {
				attrs := []any{"level", m.Level, "message", m.Text()}
				for _, f := range m.Fixes {
					attrs = append(attrs, "fix", f)
				}
				log.Warn("problem", attrs...)
			}
		}
	}
	if si.daemon.changed {
		log.Warn(configChangedMsg, "fix", reloadFix)
	}
	state, fix := si.daemonState()
	attrs := []any{"daemon", state}
	if fix != "" {
		attrs = append(attrs, "fix", fix)
	}
	if si.daemon.noUnit && !si.daemon.running {
		attrs = append(attrs, "unit", "none")
	}
	attrs = append(attrs, "schedule", si.schedule, "datasets", si.datasets, "disabled", si.disabled)
	if si.inWindow {
		attrs = append(attrs, "schedule_end", si.windowEnd.Format(logx.Minute))
	} else {
		attrs = append(attrs, "next_schedule", si.nextWindow.Format(logx.Minute))
	}
	if si.runActive {
		attrs = append(attrs, "run_pid", si.runPID)
	}
	if si.metrics != "" {
		attrs = append(attrs, "metrics", si.metrics)
	}
	log.Info("daemon", attrs...)
	for _, w := range si.windows {
		if si.runActive {
			log.Info("open window: run in progress", "dataset", w)
		} else {
			attrs := []any{"dataset", w}
			for _, f := range si.windowFix[w] {
				attrs = append(attrs, "fix", f)
			}
			log.Warn("open window", attrs...)
		}
	}
	for _, m := range si.markers {
		log.Warn("correction marker", "dataset", m)
	}
	for _, p := range si.night {
		log.Warn("unfinished night: corrected at the next run", "pool", p)
	}
	if n := len(si.pinned); n > 0 {
		log.Info(pinnedMsg, "paths", n)
		if si.verbose {
			for _, p := range si.pinned {
				log.Info(pinnedMsg, "path", p)
			}
		}
	}
	if n := len(si.kept); n > 0 {
		key := "until"
		if !si.kept[n-1].back.Equal(si.kept[0].back) {
			key = "first_until"
		}
		log.Info(keptMsg, "paths", n, key, si.kept[0].back.Format(logx.Minute))
		if si.verbose {
			for _, k := range si.kept {
				log.Info(keptMsg, "path", k.path, "until", k.back.Format(logx.Minute))
			}
		}
	}
	for _, r := range si.runs {
		log.Info("run", runAttrs(r)...)
	}
}

// runPools are the pools of an emergency run, "" for other runs: they
// cover every pool.
func runPools(r runlog.Run) string {
	if r.Kind != runlog.KindEmergency {
		return ""
	}
	return strings.Join(r.Pools, ",")
}

// runAttrs are the log attributes of a run.
func runAttrs(r runlog.Run) []any {
	attrs := []any{"kind", r.Kind}
	if p := runPools(r); p != "" {
		attrs = append(attrs, "pool", p)
	}
	return append(attrs, "started", r.Started.Format(logx.Second), "duration", r.Duration().Round(time.Second),
		"result", r.Result, "moved_files", r.Files, "moved", ui.Bytes(r.Bytes),
		"skipped", r.Skipped, "errors", r.Errors)
}
