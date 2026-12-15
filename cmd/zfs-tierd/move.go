package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// moveRun is how long a move may run: it ignores the schedule;
// Ctrl-C stops it like run-once.
const moveRun = 30 * 24 * time.Hour

// assumedRate is the rewrite speed the overview's estimate assumes
// (bytes per second): nothing is measured before the first batch.
const assumedRate = 100 << 20

// Replaced in tests: whether stdin is a terminal the question can be
// asked on.
var stdinTerminal = func() bool { return isTerminal(os.Stdin) }

// moveArgs are the move flags.
type moveArgs struct {
	to      mover.Tier
	dataset string
	paths   []string
	yes     bool
	dryRun  bool
}

// cmdMove moves files, directories or a whole tree member to the HDDs
// or to the SSD now: a mover run with a target filter. It
// shows an overview first and asks (--yes: does not ask; no terminal
// and no --yes: refused, exit 2; --dry-run: only the overview).
//
// The question is asked without the mover lock:
// a prompt left open (a tmux session) would keep the daemon from its
// nightly run. The overview comes from a plan like --dry-run; after a
// yes the lock is taken, open windows are recovered, unfinished nights
// corrected, and everything is planned again under the lock (the moves
// use that plan; files changed meanwhile are skipped as always).
func cmdMove(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, configPath, stateDir, lockPath string, a moveArgs) int {
	if code, ok := mayAsk(log, out, a, stdinTerminal()); !ok {
		return code
	}
	if a.dryRun {
		cfg, target, r, plans, code, ok := previewMove(ctx, log, out, c, configPath, stateDir, a)
		if !ok {
			return code
		}
		if out != nil && out.Verbose() {
			// The files, like dry-run -v.
			rep := newReport(out, cfg, false)
			for _, pd := range plans {
				s := &pd.p.Selection
				row := dsRow{Name: pd.d.Name, Status: "ready", Numbers: true, Files: len(s.Move), Bytes: mover.Bytes(s.Move),
					Correct: len(s.Correct), Skipped: s.SkippedCount(), Metadata: s.SkippedTally(mover.SkipInMetadata).Files,
					Filesystems:    len(pd.p.Members),
					SkippedMembers: pd.p.SkippedMembers, Outcomes: pd.p.Outcomes()}
				if target.To == mover.ToSSD {
					row.Files, row.Bytes, row.Correct = len(s.Correct), mover.Bytes(s.Correct), 0
				}
				rep.add(row)
			}
			rep.finish(0)
		}
		if out != nil {
			out.Println("dry run: nothing moved")
		}
		if r.failed > 0 {
			return 1
		}
		return 0
	}

	asked := false
	if !a.yes {
		// Fail early: no question while another run holds the lock.
		l, err := takeMoveLock(log, lockPath)
		if err != nil {
			return 1
		}
		l.Unlock()
		_, target, _, plans, code, ok := previewMove(ctx, log, out, c, configPath, stateDir, a)
		if !ok {
			return code
		}
		if code, done := refuseMove(log, plans); done {
			return code
		}
		if makeOverview(target, plans).bytes > 0 {
			yes, err := askStart(ctx, out, confirmInput)
			if err != nil || !yes {
				if out != nil {
					out.Println("aborted, nothing moved")
				} else {
					log.Info("aborted, nothing moved")
				}
				return 1
			}
			asked = true
		}
	}

	l, err := takeMoveLock(log, lockPath)
	if err != nil {
		return 1
	}
	defer l.Unlock()
	cfg, g, pendingCode, ok := startRun(ctx, log, out, c, configPath, stateDir, nil)
	if !ok {
		return 1
	}
	target, code := resolveTargets(ctx, log, out, c, cfg, a)
	if target == nil {
		return code
	}
	start := time.Now()
	r, ok := newRunner(ctx, log, out, c, cfg, g, start, start.Add(moveRun), nil, target, false)
	if !ok {
		return 1
	}
	plans := r.planAll(ctx)
	if ctx.Err() != nil {
		log.Info("stopped before the overview: nothing moved")
		return 1 // run turns it into the code of the signal
	}
	switch {
	case asked:
		// Planned again under the lock: the numbers that are moved now.
		ov := makeOverview(target, plans)
		log.Info("planned again under the mover lock", "files", ov.files, "bytes", mover.HumanBytes(ov.bytes))
		if out != nil {
			out.Println(fmt.Sprintf("planned again: %s, %s", ui.Plural(ov.files, "file"), mover.HumanBytes(ov.bytes)))
		}
	case !a.yes:
		// The overview was shown before the lock: nothing to ask.
	default:
		showOverview(log, out, cfg, target, plans)
	}
	if code, done := refuseMove(log, plans); done {
		return code
	}
	if makeOverview(target, plans).bytes == 0 {
		// Nothing to rewrite: no question, only the keep list (a target
		// already on the SSD is kept there all the same).
		for _, pd := range plans {
			updateKeep(log, cfg, target, pd.d, time.Now())
		}
		if out != nil {
			out.Println("nothing to move")
		}
		return max(pendingCode, r.finish())
	}
	if out != nil {
		r.rep = newReport(out, cfg, true)
		for _, row := range r.held {
			r.rep.add(row)
		}
	}
	for _, pd := range plans {
		if ctx.Err() != nil {
			r.rep.add(dsRow{Name: pd.d.Name, Status: "stopped"})
			continue
		}
		if r.move(ctx, pd) {
			return 1
		}
		updateKeep(log, cfg, target, pd.d, time.Now())
	}
	return max(pendingCode, r.finish())
}

// takeMoveLock takes the mover lock without waiting; it logs why not.
func takeMoveLock(log *slog.Logger, lockPath string) (*lock.Lock, error) {
	l, err := lock.TryLock(lockPath)
	if errors.Is(err, lock.ErrLocked) {
		log.Error("another zfs-tierd run holds the lock (the daemon's nightly run, run-once or another move): not starting",
			"lock", lockPath, "fix", "try again when it is done: journalctl -u zfs-tierd -f")
		return nil, err
	}
	if err != nil {
		log.Error("cannot take lock", "err", err)
		return nil, err
	}
	return l, nil
}

// previewMove plans the targets of a without the lock and shows the
// overview (--dry-run, and the question of an interactive move).
func previewMove(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, configPath, stateDir string,
	a moveArgs) (cfg *config.Config, target *mover.Target, r *runner, plans []*planned, code int, ok bool) {
	cfg, ok = loadConfig(log, configPath, stateDir)
	if !ok {
		return nil, nil, nil, nil, 1, false
	}
	target, code = resolveTargets(ctx, log, out, c, cfg, a)
	if target == nil {
		return nil, nil, nil, nil, code, false
	}
	r, ok = newRunner(ctx, log, out, c, cfg, nil, time.Now(), time.Now().Add(moveRun), nil, target, true)
	if !ok {
		return nil, nil, nil, nil, 1, false
	}
	plans = r.planAll(ctx)
	if ctx.Err() != nil {
		log.Info("stopped before the overview: nothing moved")
		return nil, nil, nil, nil, 1, false // run turns it into the code of the signal
	}
	showOverview(log, out, cfg, target, plans)
	return cfg, target, r, plans, 0, true
}

// refuseMove ends a move whose plans cannot move anything: none could be
// planned, or nothing fits on the SSD (done true, exit code).
func refuseMove(log *slog.Logger, plans []*planned) (code int, done bool) {
	if len(plans) == 0 {
		log.Error("nothing can be moved: no dataset of the targets could be planned")
		return 1, true
	}
	if ssdFull(plans) {
		log.Error("refused: nothing fits on the SSD (see the warning above for the numbers)")
		return 1, true
	}
	return 0, false
}

// mayAsk decides before anything else whether move may run:
// --dry-run and --yes never ask; otherwise the question needs a terminal
// on stdin. Without one the move is refused with exit 2.
func mayAsk(log *slog.Logger, out *ui.Out, a moveArgs, tty bool) (code int, ok bool) {
	if a.dryRun || a.yes || tty {
		return 0, true
	}
	msg := "move shows an overview and asks before it starts, but stdin is not a terminal: pass --yes to start without asking"
	log.Error(msg, "fix", "zfs-tierd move --dry-run ...   # to see the overview only")
	return 2, false
}

// askStart asks "Start? [y/N]" (on stdout, or stderr in log mode); only
// y or yes starts.
func askStart(ctx context.Context, out *ui.Out, in io.Reader) (bool, error) {
	if out != nil {
		out.Printf("Start? [y/N] ")
	} else {
		fmt.Fprint(os.Stderr, "Start? [y/N] ")
	}
	ans, err := readLine(ctx, in)
	if err != nil {
		if out != nil {
			out.Println("")
		}
		return false, err
	}
	ans = strings.ToLower(strings.TrimSpace(ans))
	return ans == "y" || ans == "yes", nil
}

// resolveTargets turns the arguments into targets (mover.Resolver). A
// wrong target is a usage error: exit 2, nothing changed.
func resolveTargets(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, a moveArgs) (*mover.Target, int) {
	res := &mover.Resolver{ZFS: c, MountInfo: scan.MountInfo, Datasets: cfg.Datasets,
		Warn: func(msg string, attrs ...any) { log.Warn(msg, attrs...) }}
	t := &mover.Target{To: a.to}
	var errs []error
	if a.dataset != "" {
		it, err := res.Dataset(ctx, a.dataset)
		if err != nil {
			errs = append(errs, err)
		} else {
			t.Items = append(t.Items, it)
		}
	}
	for _, p := range a.paths {
		it, err := res.Path(ctx, p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		t.Items = append(t.Items, it)
	}
	if len(errs) > 0 {
		code := 2
		for _, err := range errs {
			var te *mover.TargetError
			if !errors.As(err, &te) {
				code = 1 // reading the trees failed
				log.Error("cannot resolve the targets", "err", err)
				continue
			}
			attrs := []any{"target", te.Arg, "reason", te.Msg}
			if te.Hint != "" {
				attrs = append(attrs, "hint", te.Hint)
			}
			log.Error("cannot move this target", attrs...)
		}
		return nil, code
	}
	t.Items = mover.Dedupe(t.Items)
	return t, 0
}

// planAll plans every dataset with a target (all plans first, then the
// overview, then the moves).
func (r *runner) planAll(ctx context.Context) []*planned {
	var out []*planned
	for _, d := range r.target.Datasets(r.cfg.Datasets) {
		if ctx.Err() != nil {
			break
		}
		if pd := r.plan(ctx, d); pd != nil {
			out = append(out, pd)
		}
	}
	return out
}

// targetArgs lists the targets as given.
func targetArgs(t *mover.Target) []string {
	out := make([]string, len(t.Items))
	for i, it := range t.Items {
		out[i] = it.Arg
		if it.Whole {
			out[i] = "--dataset " + it.Arg
		}
	}
	return out
}

// ssdFull reports whether a move to the SSD found no room at all: the
// space guard cut every file and none is left.
func ssdFull(plans []*planned) bool {
	cut, left := false, 0
	for _, pd := range plans {
		s := &pd.p.Selection
		left += len(s.Correct)
		cut = cut || s.Cut != nil && s.Cut.ToSSD
	}
	return cut && left == 0
}

// overview sums what the plans say about each target.
type overview struct {
	items  []mover.TargetItem
	tally  []mover.TargetTally
	cuts   []string // limits reached (space guards)
	bytes  uint64   // to move
	files  int
	shared uint64
}

func makeOverview(t *mover.Target, plans []*planned) overview {
	o := overview{items: t.Items, tally: make([]mover.TargetTally, len(t.Items))}
	for _, pd := range plans {
		s := &pd.p.Selection
		for i, tt := range s.Targets {
			x := &o.tally[i]
			x.Files += tt.Files
			x.SSD += tt.SSD
			x.HDD += tt.HDD
			x.Move.Files += tt.Move.Files
			x.Move.Bytes += tt.Move.Bytes
			x.Already += tt.Already
			x.Open += tt.Open
			x.Pinned += tt.Pinned
			x.Young += tt.Young
			x.Other += tt.Other
			x.NoSpace += tt.NoSpace
			x.Metadata += tt.Metadata
			x.Shared += tt.Shared
		}
		if s.Cut != nil {
			o.cuts = append(o.cuts, s.Cut.Limits...)
		}
	}
	for _, x := range o.tally {
		o.bytes += x.Move.Bytes
		o.files += x.Move.Files
		o.shared += x.Shared
	}
	return o
}

// sum returns the total of one counter over all targets.
func (o overview) sum(f func(mover.TargetTally) int) int {
	n := 0
	for _, x := range o.tally {
		n += f(x)
	}
	return n
}

// estimate returns the number of windows and the time a move of bytes
// takes at assumedRate: to the HDDs the batches of a night
// (first 64 MiB, then what max_seconds allows, at most max_bytes) and
// the pauses of max_open_ratio; to the SSD no windows.
func estimate(bytes uint64, b config.Batch, toSSD bool) (windows int, took time.Duration) {
	if bytes == 0 {
		return 0, 0
	}
	rewrite := time.Duration(float64(bytes) / assumedRate * float64(time.Second))
	if toSSD {
		return 0, rewrite
	}
	maxBytes := uint64(b.MaxBytes)
	per := min(max(uint64(assumedRate*b.MaxDuration().Seconds()*0.8), 16<<20), maxBytes)
	first := min(uint64(64<<20), maxBytes)
	windows = 1
	if bytes > first {
		windows += int((bytes - first + per - 1) / per)
	}
	return windows, time.Duration(float64(rewrite) / b.OpenRatio())
}

// showOverview prints (human) or logs the overview of a move:
// per target the files, their bytes on the SSD and the HDDs, what moves,
// what is already there, open, pinned and young files, the estimate, the
// note about other writes during the windows (to the HDDs), the special
// class fill and the keep list (to the SSD).
func showOverview(log *slog.Logger, out *ui.Out, cfg *config.Config, t *mover.Target, plans []*planned) {
	o := makeOverview(t, plans)
	toSSD := t.To == mover.ToSSD
	where := "the HDDs"
	if toSSD {
		where = "the SSD"
	}
	var lines []string // notes, printed (human) or logged as INFO
	note := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	if n := o.sum(func(x mover.TargetTally) int { return x.Young }); n > 0 && !toSSD {
		note("%s younger than min_age: moved anyway (move ignores min_age, the size rules and the keep list)", isAre(n))
	}
	if n := o.sum(func(x mover.TargetTally) int { return x.Pinned }); n > 0 {
		note("%s pinned and skipped: the correction run would bring them back to the SSD (take them out of rules.pinned to move them)", isAre(n))
	}
	if n := o.sum(func(x mover.TargetTally) int { return x.Open }); n > 0 {
		note("%s open for writing and skipped (move again once closed)", isAre(n))
	}
	if n := o.sum(func(x mover.TargetTally) int { return x.Other }); n > 0 {
		note("%s skipped for other reasons (changed since the scan, immutable, at a quota, blocks shared with a snapshot or clone; dry-run -v lists them)", isAre(n))
	}
	if n := o.sum(func(x mover.TargetTally) int { return x.Metadata }); n > 0 {
		note("%s too small to move (data stored in metadata)", isAre(n))
	}
	if o.shared > 0 {
		note("%s stay where they are: shared with a clone origin or a snapshot (snapshot_shared: skip)", mover.HumanBytes(o.shared))
	}
	if n := o.sum(func(x mover.TargetTally) int { return x.NoSpace }); n > 0 {
		note("%s do not fit and stay where they are: %s", ui.Plural(n, "file"), strings.Join(o.cuts, "; "))
	}
	windows, took := estimate(o.bytes, cfg.Batch, toSSD)
	var datasets []string
	for _, pd := range plans {
		datasets = append(datasets, pd.d.Name)
	}
	switch {
	case o.bytes == 0:
		note("nothing to rewrite")
	case toSSD:
		note("estimate: %s in %s (at an assumed %s/s); no tiering windows: the files are rewritten under the dataset's own special_small_blocks, which puts their blocks on the SSD",
			mover.HumanBytes(o.bytes), roughly(took), mover.HumanBytes(assumedRate))
	default:
		note("estimate: %s in about %s of at most %ds, %s with the pauses of max_open_ratio %g (at an assumed %s/s), then the correction run",
			mover.HumanBytes(o.bytes), ui.Plural(windows, "window"), cfg.Batch.MaxSeconds, roughly(took), cfg.Batch.OpenRatio(), mover.HumanBytes(assumedRate))
		note("while a window is open (at most %ds each), other writes to %s go to the HDDs too; the correction run afterwards brings back what belongs on the SSD",
			cfg.Batch.MaxSeconds, strings.Join(datasets, ", "))
	}
	if toSSD {
		for _, pd := range plans {
			sp := pd.p.SpecialSpace
			if sp.Size == 0 {
				continue
			}
			var add uint64
			for _, c := range pd.p.Selection.Correct {
				add += c.Bytes
			}
			note("special vdev of pool %s: %s used of %s, data limit %s; after the move about %s",
				pd.p.Pool, mover.HumanBytes(sp.Alloc), mover.HumanBytes(sp.Size), mover.HumanBytes(sp.DataLimit()), mover.HumanBytes(sp.Alloc+add))
		}
	}
	var warns []string
	if toSSD {
		for _, pd := range plans {
			age := time.Duration(pd.d.Rules.MinAge)
			if age == 0 {
				warns = append(warns, fmt.Sprintf("min_age of %s is 0: nothing keeps the targets on the SSD, the next night moves them to the HDDs again", pd.d.Name))
				continue
			}
			note("kept on the SSD for min_age (%s) of %s: the nights leave them alone until %s",
				age, pd.d.Name, time.Now().Add(age).Format(logx.Minute))
		}
	}

	if out == nil {
		for i, it := range o.items {
			x := o.tally[i]
			log.Info("move overview", "target", it.Arg, "dataset", it.Dataset, "member", it.Member, "move_to", string(t.To),
				"files", x.Files, "on_ssd", mover.HumanBytes(x.SSD), "on_hdd", mover.HumanBytes(x.HDD),
				slog.Group("move", "files", x.Move.Files, "bytes", mover.HumanBytes(x.Move.Bytes)),
				"already_there", x.Already, "open", x.Open, "pinned", x.Pinned, "young", x.Young, "other", x.Other, "no_space", x.NoSpace,
				"in_metadata", x.Metadata)
		}
		log.Info("move estimate", "move_to", string(t.To), "files", o.files, "bytes", mover.HumanBytes(o.bytes),
			"windows", windows, "duration", roughly(took))
		for _, l := range lines {
			log.Info(l)
		}
		for _, w := range warns {
			log.Warn(w)
		}
		return
	}
	out.Println(out.Bold(fmt.Sprintf("move to %s: %s", where, ui.Plural(len(o.items), "target"))))
	tb := out.NewTable(ui.Col{Name: "TARGET"}, ui.Col{Name: "FILES", Right: true}, ui.Col{Name: "ON SSD", Right: true},
		ui.Col{Name: "ON HDD", Right: true}, ui.Col{Name: "MOVE", Right: true}, ui.Col{Name: "SIZE", Right: true},
		ui.Col{Name: "THERE", Right: true}, ui.Col{Name: "OPEN", Right: true}, ui.Col{Name: "PINNED", Right: true},
		ui.Col{Name: "YOUNG", Right: true}, ui.Col{Name: "OTHER", Right: true})
	var rows [][]string
	var tot mover.TargetTally
	for i, it := range o.items {
		x := o.tally[i]
		name := it.Arg
		if it.Whole {
			name = it.Arg + " (dataset)"
		} else if it.IsDir && !strings.HasSuffix(name, "/") {
			name += "/"
		}
		rows = append(rows, overviewRow(ui.Safe(name), x))
		tot.Files += x.Files
		tot.SSD += x.SSD
		tot.HDD += x.HDD
		tot.Move.Files += x.Move.Files
		tot.Move.Bytes += x.Move.Bytes
		tot.Already += x.Already
		tot.Open += x.Open
		tot.Pinned += x.Pinned
		tot.Young += x.Young
		tot.Other += x.Other
		tot.Metadata += x.Metadata
	}
	if len(o.items) > 1 {
		rows = append(rows, overviewRow("total", tot))
	}
	tb.Rows(rows)
	out.Println("")
	for _, l := range lines {
		out.Println(l)
	}
	for _, w := range warns {
		out.Println(out.Yellow("warning: ") + w)
	}
}

func overviewRow(name string, x mover.TargetTally) []string {
	zero := func(n uint64) string {
		if n == 0 {
			return "0"
		}
		return mover.HumanBytes(n)
	}
	return []string{name, fmt.Sprint(x.Files), zero(x.SSD), zero(x.HDD), fmt.Sprint(x.Move.Files), zero(x.Move.Bytes),
		fmt.Sprint(x.Already), fmt.Sprint(x.Open), fmt.Sprint(x.Pinned), fmt.Sprint(x.Young), fmt.Sprint(x.Other + x.NoSpace + x.Metadata)}
}

// roughly formats an estimate: "under a minute", "about 12 minutes".
func roughly(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < time.Hour:
		return fmt.Sprintf("about %d minutes", int(d.Round(time.Minute).Minutes()))
	}
	return fmt.Sprintf("about %.1f hours", d.Hours())
}

// updateKeep writes the keep list after the move of dataset d: to
// the SSD, one entry per target until now + the dataset's
// min_age (min_age 0: none, warned in the overview); to the HDDs, the
// entries of the targets go. Expired entries are dropped. A corrupt list
// is replaced with a warning.
func updateKeep(log *slog.Logger, cfg *config.Config, t *mover.Target, d config.Dataset, now time.Time) {
	var add, remove []mover.KeepEntry
	for _, it := range t.Items {
		if it.Dataset != d.Name {
			continue
		}
		e := it.Keep(now.Add(time.Duration(d.Rules.MinAge)))
		switch {
		case t.To == mover.ToHDD:
			remove = append(remove, e)
		case d.Rules.MinAge > 0:
			add = append(add, e)
		}
	}
	if len(add) == 0 && len(remove) == 0 {
		return
	}
	corrupt, err := mover.UpdateKeep(cfg.StateDir, add, remove, now)
	if corrupt != nil {
		log.Warn(mover.KeepUnreadableMsg+"; replaced", "err", corrupt)
	}
	if err != nil {
		log.Warn("cannot save the keep list: the next night may move the targets to the HDDs again", "err", err)
		return
	}
	for _, e := range add {
		log.Info("kept on the SSD until min_age has passed", "dataset", d.Name, "target", e.Path,
			"until", e.Until.Local().Format(logx.Minute))
	}
}

// moveUsage checks the move flags (parseCLI): --target ssd|hdd, either
// --dataset or paths, --yes and --dry-run not together.
func moveUsage(to, dataset string, paths []string, yes, dry bool) string {
	switch {
	case to == "":
		return "move needs --target ssd or --target hdd"
	case !slices.Contains([]string{"ssd", "hdd"}, to):
		return fmt.Sprintf("unknown --target %q (ssd, hdd)", to)
	case dataset != "" && len(paths) > 0:
		return "give either --dataset or paths, not both"
	case dataset == "" && len(paths) == 0:
		return "move needs files or directories, or --dataset DATASET for a whole filesystem"
	case yes && dry:
		return "--yes and --dry-run exclude each other: drop one"
	}
	return ""
}

// isAre returns "1 file is" / "3 files are".
func isAre(n int) string {
	if n == 1 {
		return "1 file is"
	}
	return fmt.Sprintf("%d files are", n)
}
