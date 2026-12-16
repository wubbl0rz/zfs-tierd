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

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/runlog"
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
	daemon                  daemonState
	runPID                  int
	runActive               bool
	schedule                string
	inWindow                bool
	windowEnd, nextWindow   time.Time
	datasets, disabled      int
	windows, markers, night []string
	badNights               []string
	// kept is the keep list of move --to ssd, unexpired entries, by
	// the time they go back to the HDDs.
	kept []keptPath
	// errs are the state files that could not be read (exit 1).
	errs []error
}

// poolStatus is the SSD of one pool.
type poolStatus struct {
	pool      string
	sp        mover.Special
	err       error
	trend     emergency.Trend
	hasTrend  bool
	emergency []emergency.Run // within emergencyDays, oldest first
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
}

// statusSources are the readers of status; tests replace them.
type statusSources struct {
	special func(ctx context.Context, pool string) (mover.Special, error)
	windows func(ctx context.Context) ([]zfs.OpenWindow, error)
	markers func(ctx context.Context, pool string) ([]zfs.Marked, error)
	systemd func(ctx context.Context) (map[string]string, error)
	holder  func(path string) (int, bool)
	// mark reads the daemon's config marker (nil: none).
	mark     func(path string) (configMark, bool)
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

// cmdStatus shows the SSD fill and its forecast per pool, the last run,
// the daemon and the schedule; with days > 0 also the runs of the last
// days days. Exit 1 if a state file cannot be read.
func cmdStatus(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, lockPath string, days int, verbose bool) int {
	return statusWith(ctx, log, out, cfg, statusSourcesFor(log, c, lockPath), days, verbose, time.Now())
}

// statusSourcesFor are the readers of status on the system.
func statusSourcesFor(log *slog.Logger, c *zfs.Client, lockPath string) statusSources {
	return statusSources{
		special:  func(ctx context.Context, pool string) (mover.Special, error) { return readSpecial(ctx, c, pool) },
		windows:  c.OpenWindows,
		markers:  c.Markers,
		systemd:  systemctlShow,
		holder:   func(p string) (int, bool) { return runActive(log, p) },
		mark:     readConfigMark,
		lockPath: lockPath,
	}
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

// statusExit logs the state files that could not be read: exit 1.
func statusExit(log *slog.Logger, si *statusInfo) int {
	for _, err := range si.errs {
		log.Error("cannot read the state", "err", err)
	}
	if len(si.errs) > 0 {
		return 1
	}
	return 0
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
		ps.sp, ps.err = src.special(ctx, pool)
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
			si.daemon.invalid = &m
		}
	}
	si.runPID, si.runActive = src.holder(src.lockPath)

	si.schedule = cfg.Schedule.String()
	if _, end, inside := cfg.Schedule.Window(now); inside {
		si.inWindow, si.windowEnd = true, end
	}
	si.nextWindow = cfg.Schedule.NextStart(now)
	for _, d := range cfg.Datasets {
		si.datasets++
		if !d.IsEnabled() {
			si.disabled++
		}
	}

	ws, err := src.windows(ctx)
	if err != nil {
		log.Warn("cannot list open windows", "err", err)
	}
	for _, w := range ws {
		si.windows = append(si.windows, w.Dataset)
	}
	for _, pool := range statusPools(cfg) {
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
	for _, e := range keep {
		if !e.Until.Before(now) {
			si.kept = append(si.kept, keptPath{path: e.Path, back: movesAt(cfg.Schedule, e.Until, now)})
		}
	}
	slices.SortStableFunc(si.kept, func(a, b keptPath) int { return a.back.Compare(b.back) })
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

// fillText is "12% of 1.80G" (the data limit), "no SSD" without a
// special vdev.
func (ps poolStatus) fillText() string {
	switch {
	case ps.err != nil:
		return "unknown"
	case ps.sp.Size == 0 || ps.sp.DataLimit() == 0:
		return "no SSD"
	}
	return fmt.Sprintf("%.0f%% of %s", emergency.FillPct(ps.sp), ui.Bytes(ps.sp.DataLimit()))
}

// writesText, roomText and fullText are the forecast cells: a value,
// or how many nightly runs it still needs ("after 2 nights").
func (ps poolStatus) writesText() string {
	if n := ps.writeNights(); n > 0 {
		return nightsText(n)
	}
	if ps.trend.PerDay <= 0 {
		return "none"
	}
	return ui.Bytes(uint64(ps.trend.PerDay))
}

// roomText is "-" when nothing stays on the SSD by day: no days to
// count, and WRITES/DAY already says "none".
func (ps poolStatus) roomText() string {
	switch n := ps.writeNights(); {
	case n > 0:
		return nightsText(n)
	case ps.trend.Room <= 0:
		return "none"
	case ps.trend.PerDay <= 0:
		return "-"
	}
	return daysText(ps.trend.RoomDays)
}

func (ps poolStatus) fullText() string {
	switch n := ps.fullNights(); {
	case ps.hasTrend && ps.trend.Room <= 0:
		return "full"
	case n > 0:
		return nightsText(n)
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

// nightsText is "after 2 nights".
func nightsText(n int) string { return "after " + ui.Plural(n, "night") }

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

// datasetsText is "3" or "3 (1 disabled)".
func (si *statusInfo) datasetsText() string {
	if si.disabled == 0 {
		return strconv.Itoa(si.datasets)
	}
	return fmt.Sprintf("%d (%d disabled)", si.datasets, si.disabled)
}

// noRunsMsg is the last run line of a fresh installation.
const noRunsMsg = "no run recorded yet"

// printStatus renders the status screen.
func printStatus(out *ui.Out, si *statusInfo) {
	if len(si.pools) > 0 {
		rows := make([][]string, len(si.pools))
		for i, ps := range si.pools {
			rows[i] = []string{ps.pool, ps.fillText(), ps.writesText(), ps.roomText(), ps.fullText(), ps.emergencyText(si.now)}
		}
		out.NewTable(ui.Col{Name: "POOL"}, ui.Col{Name: "SSD FILL"}, ui.Col{Name: "WRITES/DAY", Right: true},
			ui.Col{Name: "ROOM", Right: true}, ui.Col{Name: "SSD FULL", Right: true},
			ui.Col{Name: fmt.Sprintf("EMERGENCY RUNS (%dD)", si.emergencyDays)}).Rows(rows)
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
	kv := [][2]string{{"last run", last}, {"daemon", run}}
	if fix != "" {
		kv = append(kv, [2]string{fixKey, fix})
	}
	kv = append(kv, [2]string{"schedule", si.scheduleText()}, [2]string{"datasets", si.datasetsText()})
	for _, w := range si.windows {
		v := w
		if si.runActive {
			v += ", run in progress"
		}
		kv = append(kv, [2]string{"open window", v})
	}
	if len(si.windows) > 0 && !si.runActive {
		kv = append(kv, [2]string{fixKey, "zfs-tierd recover"})
	}
	for _, m := range si.markers {
		kv = append(kv, [2]string{"correction marker", m})
	}
	for _, p := range si.night {
		kv = append(kv, [2]string{"unfinished night", p + ": corrected at the next run"})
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
		attrs := []any{"pool", ps.pool, "fill", ps.fillText()}
		if ps.err != nil {
			attrs = append(attrs, "err", ps.err)
		}
		// The words of the screen, and the numbers when known.
		attrs = append(attrs, "writes_per_day", ps.writesText())
		if r := ps.roomText(); r != "-" {
			attrs = append(attrs, "room", r)
		}
		if ps.trend.RoomDays > 0 && ps.writeNights() == 0 {
			attrs = append(attrs, "room_days", fmt.Sprintf("%.1f", ps.trend.RoomDays))
		}
		attrs = append(attrs, "ssd_full", ps.fullText())
		if ps.trend.NightPerDay > 0 && ps.fullNights() == 0 {
			attrs = append(attrs, "full_in_days", fmt.Sprintf("%.0f", ps.trend.FullDays))
		}
		attrs = append(attrs, "emergency_runs", len(ps.emergency), "emergency_days", si.emergencyDays)
		if n := len(ps.emergency); n > 0 {
			attrs = append(attrs, "last_emergency", ps.emergency[n-1].Started.Format(logx.Minute),
				"last_emergency_outcome", ps.emergency[n-1].Outcome)
		}
		log.Info("SSD fill", attrs...)
	}
	if si.last == nil {
		log.Info(noRunsMsg)
	} else {
		log.Info("last run", runAttrs(*si.last)...)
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
	log.Info("daemon", attrs...)
	for _, w := range si.windows {
		if si.runActive {
			log.Info("open window: run in progress", "dataset", w)
		} else {
			log.Warn("open window", "dataset", w, "fix", "zfs-tierd recover")
		}
	}
	for _, m := range si.markers {
		log.Warn("correction marker", "dataset", m)
	}
	for _, p := range si.night {
		log.Warn("unfinished night: corrected at the next run", "pool", p)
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
