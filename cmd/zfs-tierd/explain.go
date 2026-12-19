package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// cmdExplain says for each path why its data is where it is: a file
// with its verdict, a directory as a summary (-v: every file). It plans
// like a night with the mover's own code, takes no lock and changes
// nothing (zpool sync aside). Exit 0 when every path was explained, 1 if
// a plan failed or a path cannot be explained (does not exist, leads
// through a symlink, ...). With jsonOut, write one JSON document there
// instead of printing (out is nil then).
func cmdExplain(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, configPath, stateDir, lockPath string, verbose bool,
	paths []string, jsonOut io.Writer) int {
	cfg, ok := loadConfig(log, configPath, stateDir)
	if !ok {
		return 1
	}
	vs, err := c.Usable(ctx)
	if err != nil {
		logUnusable(log, err)
		return 1
	}
	x := &explainer{log: log, out: out, c: c, cfg: cfg, kmod: vs.Kmod, now: time.Now(), verbose: verbose,
		busy: runWindows(ctx, log, c, lockPath), g: newGuard(log, c, cfg, false), mountinfo: scan.MountInfo}
	x.res = &mover.Resolver{ZFS: c, MountInfo: x.mountinfo, Datasets: cfg.Datasets, Mountpoints: true,
		Warn: func(msg string, attrs ...any) { log.Info(msg, dropAttr(attrs, "fix")...) }}
	return x.all(ctx, paths, jsonOut)
}

// all explains every path; with jsonOut, as one document there.
func (x *explainer) all(ctx context.Context, paths []string, jsonOut io.Writer) int {
	if jsonOut != nil {
		x.js = newExplainDoc(x.now)
	}
	code := 0
	for i, p := range paths {
		if ctx.Err() != nil {
			return 1 // run turns it into the code of the signal
		}
		if x.out != nil && i > 0 {
			x.out.Println("")
		}
		n := x.js.len()
		code = max(code, x.explain(ctx, p))
		if x.js.len() == n {
			x.js.add(explainErrorDoc{Path: p, Kind: "error"})
		}
	}
	if ctx.Err() != nil {
		return 1
	}
	if x.js != nil {
		if err := writeJSON(jsonOut, x.js); err != nil {
			x.log.Error("cannot write the JSON document", "err", err)
			return 1
		}
	}
	return code
}

// explainer holds what every path of one explain call shares.
type explainer struct {
	log  *slog.Logger
	out  *ui.Out
	c    *zfs.Client
	cfg  *config.Config
	kmod zfs.Version
	now  time.Time
	busy map[string]string // datasets with the window of a running run
	g    *guard
	res  *mover.Resolver
	// verbose: list every file of a directory.
	verbose bool
	// mountinfo is the mount table (scan.MountInfo).
	mountinfo string
	// js collects the document of --json (nil: none).
	js *explainDoc
}

// outsideReason says why the mover never looks at a path: key is the
// stable reason of --json, why its words, ds the dataset that holds it
// ("" if none) and fix the one command that changes it ("" if none),
// then the commands to run after it.
// notNow: the reason passes (a run in progress, a skipped pool);
// journal is the window journal of a run in progress.
type outsideReason struct {
	key, why, ds, fix string
	then              []string
	notNow            bool
	journal           string
}

// Keys of outsideReason.
const (
	outsideDisabled       = "disabled"
	outsideNotInTree      = "not_in_tree"
	outsideMemberSkipped  = "member_skipped"
	outsideRunInProgress  = "run_in_progress"
	outsidePoolSkipped    = "pool_skipped"
	outsideDatasetSkipped = "dataset_skipped"
	outsideLocked         = "locked"
	outsideNotMounted     = "not_mounted"
	outsideNotOnZFS       = "not_on_zfs"
	outsideNotConfigured  = "not_configured"
	outsideNotAddable     = "not_addable"
)

// explain explains one path and returns its exit code.
func (x *explainer) explain(ctx context.Context, arg string) int {
	it, err := x.res.Path(ctx, arg)
	var te *mover.TargetError
	switch {
	case errors.As(err, &te) && te.Outside:
		r := outsideReason{key: outsideMemberSkipped, why: te.Msg, fix: te.Fix}
		switch d := x.disabledOf(ctx, arg); {
		case d != "":
			r = outsideReason{key: outsideDisabled, why: "disabled in the config", ds: d, fix: "zfs-tierd config set " + shell.Quote(d) + " enabled yes"}
		case te.Msg == mover.NotInTreeMsg:
			r = x.whyOutside(ctx, arg)
		}
		x.outside(arg, r)
		return 0
	case errors.As(err, &te):
		logTargetError(x.log, te)
		return 1
	case err != nil:
		x.log.Error("cannot read the dataset trees", "err", err)
		return 1
	}
	var d config.Dataset
	for _, cd := range x.cfg.Datasets {
		if cd.Name == it.Dataset {
			d = cd
		}
	}
	if j, ok := x.busy[d.Name]; ok {
		x.outside(arg, outsideReason{key: outsideRunInProgress, why: "a run is moving its files now", ds: d.Name, notNow: true, journal: j})
		return 0
	}
	if skip, bad := x.g.enter(ctx, d.Pool()); skip != "" {
		x.outside(arg, outsideReason{key: outsidePoolSkipped, why: "pool " + d.Pool() + ": " + skip + ", nothing moves", ds: d.Name,
			fix: "zfs-tierd check", notNow: true})
		if bad {
			return 1
		}
		return 0
	}
	env := mover.NewEnv(x.g.c, x.log)
	env.Safety = mover.Safety{Kmod: x.kmod, Physical: x.cfg.RewriteFlags.Physical}
	env.StateDir = x.cfg.StateDir // read only
	fl, err := resolveFlags(ctx, x.c, x.cfg.RewriteFlags, rewrite.CapabilitiesFor(x.kmod), d.Pool())
	if err != nil {
		x.log.Error("cannot use pool", "pool", d.Pool(), "err", err)
		return 1
	}
	env.SkipCloned = fl.SkipCloned
	nw := x.newWrites(ctx, it.Member)

	if !it.IsDir && !it.Whole {
		e, _, err := env.ExplainFile(ctx, d, x.cfg.Names(), it)
		if err == nil {
			x.showFile(arg, d, e, nw)
			return 0
		}
		if !errors.Is(err, mover.ErrLinks) {
			return x.planFailed(ctx, arg, d, err)
		}
		// Hard links: the scan of the filesystem finds the other paths.
	}
	showProgress(x.out, d.Name+"  planning (scan and zdb of the pool)")
	sum := &dirSum{verbose: x.verbose}
	var one *mover.Explained
	_, err = env.Explain(ctx, d, x.cfg.Names(), &mover.Target{Items: []mover.TargetItem{it}}, func(e mover.Explained) {
		if !it.IsDir && !it.Whole {
			one = &e
			return
		}
		sum.add(x.verdict(d, e))
	})
	showProgress(x.out, "")
	if err != nil {
		return x.planFailed(ctx, arg, d, err)
	}
	if !it.IsDir && !it.Whole {
		if one == nil {
			x.log.Error("file not found in the plan", "path", arg, "dataset", d.Name)
			return 1
		}
		x.showFile(arg, d, *one, nw)
		return 0
	}
	x.showDir(arg, it, d, sum, nw)
	return 0
}

// planFailed reports a plan that failed (a skipped dataset is an
// answer).
func (x *explainer) planFailed(ctx context.Context, arg string, d config.Dataset, err error) int {
	showProgress(x.out, "")
	if mover.IsSkip(err) {
		x.outside(arg, outsideReason{key: outsideDatasetSkipped, why: "skipped: " + strings.TrimPrefix(err.Error(), "skipped: "), ds: d.Name, fix: "zfs-tierd check"})
		return 0
	}
	if stoppedBy(ctx, err) {
		return 1
	}
	logPlanError(x.log, "dataset cannot be planned", d.Name, err)
	return 1
}

// disabledOf returns the disabled configured dataset whose mountpoint
// holds arg, "" if none.
func (x *explainer) disabledOf(ctx context.Context, arg string) string {
	abs, err := filepath.Abs(arg)
	if err != nil {
		return ""
	}
	for _, d := range x.cfg.Datasets {
		if d.IsEnabled() {
			continue
		}
		props, err := x.c.DatasetProps(ctx, d.Name, "mountpoint")
		if err != nil {
			continue
		}
		mp := filepath.Clean(props["mountpoint"].Value)
		if filepath.IsAbs(mp) && (abs == mp || strings.HasPrefix(abs, strings.TrimSuffix(mp, "/")+"/")) {
			return d.Name
		}
	}
	return ""
}

// outside shows a path the mover never looks at and why.
func (x *explainer) outside(arg string, r outsideReason) {
	why, ds := r.why, r.ds
	fixes := slices.DeleteFunc(append([]string{r.fix}, r.then...), func(f string) bool { return f == "" })
	label, kind := "never moved", "never_moved"
	if r.notNow {
		label, kind = "not now", "not_now"
	}
	if x.js != nil {
		x.js.add(explainOutsideDoc{Path: arg, Kind: kind, Reason: r.key, Detail: why, Dataset: optString(ds), Fix: optString(strings.Join(fixes, " && "))})
		return
	}
	if x.out == nil {
		attrs := []any{"path", arg, "reason", why}
		if ds != "" {
			attrs = append(attrs, "dataset", ds)
		}
		if r.journal != "" {
			attrs = append(attrs, "journal", r.journal)
		}
		for _, f := range fixes {
			attrs = append(attrs, "fix", f)
		}
		x.log.Info(label, attrs...)
		return
	}
	x.out.Println(x.out.Bold(ui.Safe(arg)))
	lines := [][2]string{{label, why}}
	if ds != "" {
		lines = append(lines, [2]string{"dataset", ds})
	}
	if r.journal != "" {
		lines = append(lines, [2]string{"journal", r.journal})
	}
	for i, f := range fixes {
		k := "fix"
		if i > 0 {
			k = ""
		}
		lines = append(lines, [2]string{k, f})
	}
	printPairs(x.out, lines)
}

// whyOutside says why the mover never looks at arg, which lies in no
// enabled configured tree: not on ZFS, on a filesystem that is not
// mounted or locked, or on a dataset dataset add refuses or would add
// (with the words of dataset add).
func (x *explainer) whyOutside(ctx context.Context, arg string) outsideReason {
	abs, err := filepath.Abs(arg)
	if err != nil {
		return outsideReason{key: outsideNotInTree, why: mover.NotInTreeMsg}
	}
	point, src, fstype, ok, err := scan.MountUnder(x.mountinfo, abs)
	if err != nil || !ok {
		x.log.Debug("cannot read the mount table", "err", err)
		return outsideReason{key: outsideNotInTree, why: mover.NotInTreeMsg}
	}
	if name, locked, ok := x.unmountedAt(ctx, abs, point); ok {
		if locked {
			return outsideReason{key: outsideLocked, why: "locked", ds: name, fix: "zfs mount -l " + shell.Quote(name)}
		}
		return outsideReason{key: outsideNotMounted, why: "not mounted", ds: name, fix: "zfs mount " + shell.Quote(name)}
	}
	if fstype != "zfs" {
		return outsideReason{key: outsideNotOnZFS, why: fmt.Sprintf("not on ZFS (%s at %s)", fstype, point)}
	}
	sc, err := scanCandidates(ctx, x.log, x.c, check.SystemEnv(), poolsOf(src))
	if err != nil {
		x.log.Debug("cannot list datasets", "err", err)
		return outsideReason{key: outsideNotInTree, why: mover.NotInTreeMsg, ds: src}
	}
	if d := sc.find(src); d != nil && d.state == stateReady {
		return outsideReason{key: outsideNotConfigured, why: "not configured", ds: src, fix: "zfs-tierd dataset add " + shell.Quote(src)}
	}
	r := outsideReason{key: outsideNotAddable, ds: src}
	var fixes []string
	r.why, fixes = sc.whyNotAdd(src, x.cfg.Names())
	if len(fixes) > 0 {
		r.fix, r.then = fixes[0], fixes[1:]
	}
	return r
}

// unmountedAt returns the filesystem whose mountpoint holds abs, more
// deeply than point (where abs is mounted now), if it is not mounted;
// locked: its key is not loaded.
func (x *explainer) unmountedAt(ctx context.Context, abs, point string) (name string, locked, ok bool) {
	pools, err := x.c.Pools(ctx)
	if err != nil {
		return "", false, false
	}
	best := point
	var props map[string]zfs.Prop
	for _, pool := range pools {
		names, m, err := x.c.FilesystemProps(ctx, pool, "mountpoint", "mounted", "canmount", "keystatus")
		if err != nil {
			continue
		}
		for _, n := range names {
			mp := filepath.Clean(m[n]["mountpoint"].Value)
			if !filepath.IsAbs(mp) || m[n]["canmount"].Value == "off" || len(mp) <= len(best) ||
				(abs != mp && !strings.HasPrefix(abs, strings.TrimSuffix(mp, "/")+"/")) {
				continue
			}
			best, name, props = mp, n, m[n]
		}
	}
	if name == "" || props["mounted"].Value == "yes" {
		return "", false, false
	}
	return name, props["keystatus"].Value == "unavailable", true
}

// newWrites says where new writes to the files of member go: blocks up
// to special_small_blocks land on the SSD, unless it reached its data
// limit.
type newWrites struct {
	ssb, recordsize uint64
	full            bool // the pool's SSD reached its data limit
	known           bool
}

func (x *explainer) newWrites(ctx context.Context, member string) newWrites {
	props, err := x.c.DatasetProps(ctx, member, zfs.PropSpecialSmallBlocks, "recordsize")
	if err != nil {
		x.log.Debug("cannot read special_small_blocks", "member", member, "err", err)
		return newWrites{}
	}
	ssb, err1 := strconv.ParseUint(props[zfs.PropSpecialSmallBlocks].Value, 10, 64)
	rs, err2 := strconv.ParseUint(props["recordsize"].Value, 10, 64)
	if err1 != nil || err2 != nil {
		return newWrites{}
	}
	pool, _, _ := strings.Cut(member, "/")
	sp, err := readSpecial(ctx, x.c, pool)
	if err != nil {
		x.log.Debug("cannot read the special class", "pool", pool, "err", err)
	}
	return newWrites{ssb: ssb, recordsize: rs, full: err == nil && sp.Full(), known: true}
}

// Why new writes go to the HDDs (newWrites.dest).
const (
	writesAboveSSB = "above_special_small_blocks"
	writesSSDFull  = "ssd_full"
)

// dest says where writes of blocks of size block go (0: the
// recordsize): hddWhy is "" for the SSD, else why the HDDs; ok is false
// if unknown.
func (n newWrites) dest(block uint64) (hddWhy string, ok bool) {
	if !n.known {
		return "", false
	}
	if block == 0 {
		block = n.recordsize
	}
	switch {
	case n.ssb == 0 || block > n.ssb:
		return writesAboveSSB, true
	case n.full:
		return writesSSDFull, true
	}
	return "", true
}

// text says where writes of blocks of size block go (0: the
// recordsize): "SSD", "HDDs: SSD full" or
// "HDDs: recordsize 4M > special_small_blocks 1M".
func (n newWrites) text(block uint64) string {
	why, ok := n.dest(block)
	what := "block size"
	if block == 0 {
		block, what = n.recordsize, "recordsize"
	}
	switch {
	case !ok:
		return ""
	case why == writesAboveSSB:
		return fmt.Sprintf("HDDs: %s %s > special_small_blocks %s", what, ui.Prop(block), ui.Prop(n.ssb))
	case why == writesSSDFull:
		return "HDDs: SSD full"
	}
	return "SSD"
}

// verdictOf is the verdict of one file in words.
type verdictOf struct {
	e mover.Explained
	// stay is why it stays on the SSD, the skip word of run-once ("" if
	// it moves or has nothing there).
	stay string
	// at is when it moves (zero: not by itself, or the next run).
	at time.Time
	// next: the next run moves it (at is that run's start).
	next bool
	// now is the time of the explain, for the dates shown.
	now time.Time
	// future: the file's age lies in the future, so it counts as old
	// (mover.FutureAgeMsg).
	future bool
}

// when formats t for the output of v.
func (v verdictOf) when(t time.Time) string { return ui.WhenAt(t, v.now) }

// verdict puts the mover's verdict on e into words.
func (x *explainer) verdict(d config.Dataset, e mover.Explained) verdictOf {
	v := verdictOf{e: e, now: x.now}
	if age, _ := e.File.Age(); age.After(x.now.Add(mover.FutureSlack)) {
		v.future = true
	}
	sched := x.cfg.Schedule
	minAge := time.Duration(d.Rules.MinAge)
	switch e.Action {
	case mover.ActMove:
		v.at, v.next = sched.NextStart(x.now), true
		return v
	case "":
		return v
	}
	v.stay = e.Reason.Word()
	switch e.Reason {
	case mover.SkipYoung:
		age, _ := e.File.Age()
		v.at = movesAt(sched, age.Add(minAge), x.now)
	case mover.SkipKept:
		if e.Kept != nil {
			due := e.Kept.Until
			if age, _ := e.File.Age(); age.Add(minAge).After(due) {
				due = age.Add(minAge)
			}
			v.at = movesAt(sched, due, x.now)
		}
	}
	if retried(e.Reason) {
		v.at = sched.NextStart(x.now)
	}
	return v
}

// retried reports whether the next run tries a file skipped for r again.
func retried(r mover.Reason) bool {
	return r == mover.SkipChanged || r == mover.SkipOpen || r == mover.SkipSpace
}

// movesAt returns the start of the first run at which a file old enough
// from due on is no longer young: the first window start at or after
// due, the next one if due has passed. Wall clock of the schedule,
// computed per day (config.Schedule): DST-safe.
func movesAt(s config.Schedule, due, now time.Time) time.Time {
	if !due.After(now) {
		return s.NextStart(now)
	}
	return s.NextStart(due.Add(-time.Nanosecond))
}

// where says where the bytes of e are now.
func where(e mover.Explained) string {
	total := e.SSD + e.HDD + e.Unknown
	pct := func(n uint64) string { return strconv.FormatUint((n*100+total/2)/total, 10) + "%" }
	switch {
	case total == 0 && e.Reason == mover.SkipInMetadata:
		return "SSD, in metadata"
	case total == 0:
		return "no data blocks (empty file)"
	case e.HDD == 0 && e.Unknown == 0:
		return "SSD, " + ui.Bytes(e.SSD)
	case e.SSD == 0 && e.Unknown == 0:
		return "HDDs, " + ui.Bytes(e.HDD)
	}
	var parts []string
	if e.SSD > 0 {
		parts = append(parts, fmt.Sprintf("%s on the SSD (%s)", ui.Bytes(e.SSD), pct(e.SSD)))
	}
	if e.HDD > 0 {
		parts = append(parts, fmt.Sprintf("%s on the HDDs (%s)", ui.Bytes(e.HDD), pct(e.HDD)))
	}
	if e.Unknown > 0 {
		parts = append(parts, fmt.Sprintf("%s on a removed vdev (%s)", ui.Bytes(e.Unknown), pct(e.Unknown)))
	}
	return "split: " + strings.Join(parts, ", ")
}

// nextText is the "next run" line of a file.
func nextText(v verdictOf) string {
	e := v.e
	switch {
	case e.Action == mover.ActMove && e.Partial:
		return fmt.Sprintf("moves %s to the HDDs, %s", ui.Bytes(e.Move), v.when(v.at))
	case e.Action == mover.ActMove:
		return fmt.Sprintf("moves %s to the HDDs, %s", ui.Bytes(e.Move), v.when(v.at))
	case v.stay != "" && e.Reason == mover.SkipYoung:
		age, from := e.File.Age()
		return "stays: " + v.stay + ", " + string(from) + " " + v.when(age.Local())
	case v.stay != "":
		return "stays: " + v.stay
	case e.ToSSD > 0:
		return fmt.Sprintf("brings %s back to the SSD: pinned by %s", ui.Bytes(e.ToSSD), pinnedBy(e))
	case e.SSD == 0 && e.HDD > 0:
		return "nothing to move: already on the HDDs"
	}
	return "nothing to move"
}

// pinnedBy names what pins e: its rules.pinned pattern, else its pin.
func pinnedBy(e mover.Explained) string {
	if e.Pinned == "" && e.Pin != nil {
		return ui.Safe(e.Pin.Path)
	}
	return strconv.Quote(e.Pinned)
}

// dsText names the dataset and, if it is another one, the tree member.
func dsText(d config.Dataset, e mover.Explained) string {
	if e.Member.Name == d.Name {
		return d.Name
	}
	return d.Name + ", tree member " + e.Member.Name
}

// showFile shows the verdict of one file.
func (x *explainer) showFile(arg string, d config.Dataset, e mover.Explained, nw newWrites) {
	v := x.verdict(d, e)
	if x.js != nil {
		x.js.add(fileDocOf(arg, d, v, nw))
		return
	}
	writes := nw.text(uint64(e.File.Blksize))
	if x.out == nil {
		attrs := []any{"path", arg, "dataset", d.Name, "member", e.Member.Name,
			"on_ssd", ui.Bytes(e.SSD), "on_hdd", ui.Bytes(e.HDD), "action", cmp.Or(string(e.Action), "none")}
		if e.Action == mover.ActMove {
			attrs = append(attrs, "bytes", ui.Bytes(e.Move))
		}
		if e.Reason != "" {
			attrs = append(attrs, "reason", string(e.Reason))
		}
		attrs = append(attrs, fileAttrs(v)...)
		if writes != "" {
			attrs = append(attrs, "new_writes", writes)
		}
		x.log.Info("explain", attrs...)
		return
	}
	lines := [][2]string{{"where", where(e)}, {"next run", nextText(v)}}
	switch {
	case v.at.IsZero() || v.next:
	case retried(e.Reason):
		lines = append(lines, [2]string{"moves", "tried again " + v.when(v.at)})
	default:
		lines = append(lines, [2]string{"moves", v.when(v.at)})
	}
	if v.future {
		lines = append(lines, [2]string{"age", futureText(v)})
	}
	lines = append(lines, extraLines(e, x.now)...)
	lines = append(lines, [2]string{"dataset", dsText(d, e)})
	if writes != "" {
		lines = append(lines, [2]string{"new writes", writes})
	}
	x.out.Println(x.out.Bold(ui.Safe(arg)))
	printPairs(x.out, lines)
}

// futureText is the age line of a file whose age lies in the future:
// "modified Mon 1 Jan 2200 00:00, in the future: treated as old".
func futureText(v verdictOf) string {
	age, from := v.e.File.Age()
	return string(from) + " " + v.when(age.Local()) + ", in the future: treated as old"
}

// fileAttrs are the log attributes of a verdict beyond the action.
func fileAttrs(v verdictOf) []any {
	e := v.e
	var attrs []any
	if v.stay != "" {
		attrs = append(attrs, "stays", v.stay)
	}
	if e.Reason == mover.SkipYoung || v.future {
		age, from := e.File.Age()
		attrs = append(attrs, string(from), age.Local().Format(logx.Minute))
	}
	if v.future {
		attrs = append(attrs, "age_future", true)
	}
	if !v.at.IsZero() {
		attrs = append(attrs, "moves_at", v.at.Format(logx.Minute))
	}
	if e.Pinned != "" {
		attrs = append(attrs, "pinned", e.Pinned)
	}
	switch {
	case e.Kept != nil && e.Kept.Pinned:
		attrs = append(attrs, "pinned_by", e.Kept.Path)
	case e.Kept != nil:
		attrs = append(attrs, "kept_until", e.Kept.Until.Local().Format(logx.Minute))
	}
	if e.Shared > 0 {
		attrs = append(attrs, "shared", ui.Bytes(e.Shared), "shared_with", e.SharedWith)
	}
	if e.ToSSD > 0 {
		attrs = append(attrs, "to_ssd", ui.Bytes(e.ToSSD))
	}
	return attrs
}

// extraLines are the notes of a file beyond its verdict: pinned data
// brought back, shared bytes left behind, a keep entry.
func extraLines(e mover.Explained, now time.Time) [][2]string {
	var ls [][2]string
	if e.ToSSD > 0 && e.Action != "" {
		ls = append(ls, [2]string{"correction", fmt.Sprintf("brings %s back to the SSD: pinned by %s", ui.Bytes(e.ToSSD), pinnedBy(e))})
	}
	if e.Shared > 0 && e.Action == mover.ActMove {
		what := "snapshot"
		if e.SharedWhy == mover.SkipSharedClone {
			what = "clone origin"
		}
		if e.SharedWhy == mover.SkipBlockCloned {
			ls = append(ls, [2]string{"stays", ui.Bytes(e.Shared) + " block-cloned"})
		} else {
			ls = append(ls, [2]string{"stays", fmt.Sprintf("%s shared with %s %s", ui.Bytes(e.Shared), what, e.SharedWith)})
		}
	}
	switch {
	case e.Kept != nil && e.Kept.Pinned:
		ls = append(ls, [2]string{"pinned on SSD", e.Kept.Path + " until zfs-tierd unpin"})
	case e.Kept != nil:
		ls = append(ls, [2]string{"kept on SSD", e.Kept.Path + " " + ui.Until(e.Kept.Until.Local(), now)})
	}
	return ls
}

// printPairs prints "label  value" lines, the labels aligned.
func printPairs(out *ui.Out, lines [][2]string) {
	w := 0
	for _, l := range lines {
		w = max(w, len(l[0]))
	}
	for _, l := range lines {
		out.Println(fmt.Sprintf("  %-*s  %s", w, l[0], ui.Safe(l[1])))
	}
}

// dirSum sums the verdicts of the files of a directory.
type dirSum struct {
	files             int
	size              uint64
	ssd, hdd, unknown uint64
	move              mover.Tally
	toSSD             mover.Tally
	stays             map[string]*stayGroup
	verbose           bool
	list              []verdictOf
	members           map[string]bool
}

// stayGroup is one reason files stay on the SSD.
type stayGroup struct {
	reason mover.Reason
	files  int
	bytes  uint64
	at     time.Time // the earliest move of its files (zero: none)
	last   time.Time // the latest move of its files
}

// text is the line of g in the summary of a directory:
// "101 files, 505M, first move Thu 17 Dec 02:00", "2 files, never moves".
func (g *stayGroup) text(now time.Time) string {
	t := ui.Plural(g.files, "file")
	if g.bytes > 0 {
		t += ", " + ui.Bytes(g.bytes)
	}
	switch {
	case g.at.IsZero():
		return t + ", never moves"
	case g.reason == mover.SkipKept:
		t += ", until " + ui.WhenAt(g.at, now)
		if !g.last.Equal(g.at) {
			t += " (first)"
		}
		return t
	case retried(g.reason):
		return t + ", tried again " + ui.WhenAt(g.at, now)
	}
	return t + ", first move " + ui.WhenAt(g.at, now)
}

func (s *dirSum) add(v verdictOf) {
	e := v.e
	s.files++
	s.size += uint64(max(e.File.Size, 0))
	s.ssd += e.SSD
	s.hdd += e.HDD
	s.unknown += e.Unknown
	if s.members == nil {
		s.members = map[string]bool{}
	}
	s.members[e.Member.Name] = true
	if e.Action == mover.ActMove {
		s.move.Files++
		s.move.Bytes += e.Move
	}
	if e.ToSSD > 0 {
		s.toSSD.Files++
		s.toSSD.Bytes += e.ToSSD
	}
	if v.stay != "" {
		if s.stays == nil {
			s.stays = map[string]*stayGroup{}
		}
		g := s.stays[v.stay]
		if g == nil {
			g = &stayGroup{reason: e.Reason}
			s.stays[v.stay] = g
		}
		g.files++
		g.bytes += e.SSD
		if !v.at.IsZero() && (g.at.IsZero() || v.at.Before(g.at)) {
			g.at = v.at
		}
		if v.at.After(g.last) {
			g.last = v.at
		}
	}
	if s.verbose {
		s.list = append(s.list, v)
	}
}

// stayOrder returns the reasons, most files first.
func (s *dirSum) stayOrder() []string {
	keys := make([]string, 0, len(s.stays))
	for k := range s.stays {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(cmp.Compare(s.stays[b].files, s.stays[a].files), cmp.Compare(a, b))
	})
	return keys
}

// showDir shows the summary of a directory (or a whole member), with
// --verbose every file.
func (x *explainer) showDir(arg string, it mover.TargetItem, d config.Dataset, s *dirSum, nw newWrites) {
	next := x.cfg.Schedule.NextStart(x.now)
	if x.js != nil {
		x.js.add(dirDocOf(arg, it, d, s, nw, next))
		return
	}
	writes := nw.text(0)
	if x.out == nil {
		attrs := []any{"path", arg, "dataset", d.Name, "member", it.Member, "files", s.files, "bytes", ui.Bytes(s.size),
			"on_ssd", ui.Bytes(s.ssd), "on_hdd", ui.Bytes(s.hdd),
			slog.Group("move", "files", s.move.Files, "bytes", ui.Bytes(s.move.Bytes)), "next_run", next.Format(logx.Minute)}
		if s.toSSD.Files > 0 {
			attrs = append(attrs, slog.Group("to_ssd", "files", s.toSSD.Files, "bytes", ui.Bytes(s.toSSD.Bytes)))
		}
		if writes != "" {
			attrs = append(attrs, "new_writes", writes)
		}
		x.log.Info("explain", attrs...)
		for _, k := range s.stayOrder() {
			g := s.stays[k]
			attrs := []any{"path", arg, "reason", string(g.reason), "stays", k, "files", g.files, "on_ssd", ui.Bytes(g.bytes)}
			switch {
			case g.reason == mover.SkipKept && !g.at.IsZero():
				attrs = append(attrs, "until", g.at.Format(logx.Minute))
			case !g.at.IsZero():
				attrs = append(attrs, "first_moves_at", g.at.Format(logx.Minute))
			}
			x.log.Info("explain stays", attrs...)
		}
		for _, v := range s.list {
			x.log.Info("explain file", append([]any{"path", filepath.Join(v.e.Member.Mountpoint, v.e.File.Paths[0]),
				"on_ssd", ui.Bytes(v.e.SSD), "on_hdd", ui.Bytes(v.e.HDD),
				"action", cmp.Or(string(v.e.Action), "none")}, fileAttrs(v)...)...)
		}
		return
	}
	name := arg
	if !it.Whole && !strings.HasSuffix(name, "/") {
		name += "/"
	}
	lines := [][2]string{{"files", fmt.Sprintf("%d, %s", s.files, ui.Bytes(s.size))}}
	pos := []string{ui.Bytes(s.ssd) + " on the SSD", ui.Bytes(s.hdd) + " on the HDDs"}
	if s.unknown > 0 {
		pos = append(pos, ui.Bytes(s.unknown)+" on a removed vdev")
	}
	lines = append(lines, [2]string{"where", strings.Join(pos, ", ")})
	if s.move.Files > 0 {
		lines = append(lines, [2]string{"next run", fmt.Sprintf("moves %s, %s, %s", ui.Plural(s.move.Files, "file"),
			ui.Bytes(s.move.Bytes), ui.WhenAt(next, x.now))})
	} else {
		lines = append(lines, [2]string{"next run", "nothing to move"})
	}
	if s.toSSD.Files > 0 {
		lines = append(lines, [2]string{"correction", fmt.Sprintf("brings %s of %s back to the SSD (pinned)",
			ui.Bytes(s.toSSD.Bytes), ui.Plural(s.toSSD.Files, "file"))})
	}
	for _, k := range s.stayOrder() {
		lines = append(lines, [2]string{k, s.stays[k].text(x.now)})
	}
	ds := d.Name
	if it.Member != d.Name {
		ds += ", tree member " + it.Member
	}
	if len(s.members) > 1 {
		ds += fmt.Sprintf(" (%d filesystems)", len(s.members))
	}
	lines = append(lines, [2]string{"dataset", ds})
	if writes != "" {
		lines = append(lines, [2]string{"new writes", writes})
	}
	x.out.Println(x.out.Bold(ui.Safe(name)))
	printPairs(x.out, lines)
	if len(s.list) == 0 {
		return
	}
	x.out.Println("")
	slices.SortFunc(s.list, func(a, b verdictOf) int { return cmp.Compare(a.e.Shown, b.e.Shown) })
	tb := x.out.NewTable(ui.Col{Name: "FILE"}, ui.Col{Name: "ON SSD", Right: true}, ui.Col{Name: "ON HDD", Right: true},
		ui.Col{Name: "REASON"})
	var rows [][]string
	for _, v := range s.list {
		rows = append(rows, []string{ui.Safe(v.e.Shown), ui.Bytes(v.e.SSD), ui.Bytes(v.e.HDD), shortVerdict(v)})
	}
	tb.Rows(rows)
}

// shortVerdict is the verdict of a file for the table of -v.
func shortVerdict(v verdictOf) string {
	e := v.e
	switch {
	case e.Action == mover.ActMove:
		return "moves next run"
	case v.stay != "" && !v.at.IsZero() && e.Reason == mover.SkipKept:
		return "stays: " + v.stay + ", until " + v.when(v.at)
	case v.stay != "" && !v.at.IsZero() && retried(e.Reason):
		return "stays: " + v.stay + ", tried again " + v.when(v.at)
	case v.stay != "" && !v.at.IsZero():
		return "stays: " + v.stay + ", moves " + v.when(v.at)
	case v.stay != "":
		return "stays: " + v.stay
	case e.ToSSD > 0:
		return "back to the SSD: pinned by " + pinnedBy(e)
	case e.HDD > 0:
		return "on the HDDs"
	}
	return "-"
}

// dropAttr removes the attribute name from attrs (key, value pairs).
func dropAttr(attrs []any, name string) []any {
	var out []any
	for i := 0; i+1 < len(attrs); i += 2 {
		if attrs[i] == name {
			continue
		}
		out = append(out, attrs[i], attrs[i+1])
	}
	return out
}
