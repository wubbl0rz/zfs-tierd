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
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// moveRun is how long a move may run: it ignores the schedule;
// Ctrl-C stops it like run-once.
const moveRun = 30 * 24 * time.Hour

// assumedRate is the rewrite speed the overview's estimate assumes
// (bytes per second): nothing is measured before the first batch.
const assumedRate = 100 << 20

// moveMountInfo is the mount table the targets are checked against; ""
// in tests: no check.
var moveMountInfo = scan.MountInfo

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
	// until is --until as given ("" if not) and the time it names.
	untilArg string
	until    time.Time
	// pin: zfs-tierd pin, a move to the SSD that pins its targets.
	pin bool
}

// name is the command: move or pin.
func (a moveArgs) name() string {
	if a.pin {
		return "pin"
	}
	return "move"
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
func cmdMove(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, configPath, stateDir, lockPath string, a moveArgs) (code int) {
	if code, ok := mayAsk(log, out, a, stdinTerminal()); !ok {
		return code
	}
	if a.dryRun {
		cfg, target, r, plans, code, ok := previewMove(ctx, runLog(log, runlog.KindDryRun), out, c, configPath, stateDir, lockPath, a)
		if !ok {
			return code
		}
		if out != nil && out.Verbose() {
			// The files, like run-once --dry-run -v.
			rep := newReport(out, cfg, false)
			for _, pd := range plans {
				s := &pd.p.Selection
				row := dsRow{Name: pd.d.Name, Status: "ready", Numbers: true, Files: len(s.Move), Bytes: mover.Bytes(s.Move),
					ToSSD: len(s.Correct), Skipped: s.SkippedCount(), Skips: s.SkippedWords(),
					Filesystems:    len(pd.p.Members),
					SkippedMembers: pd.p.SkippedMembers, Outcomes: pd.p.Outcomes()}
				if target.To == mover.ToSSD {
					row.Files, row.Bytes, row.ToSSD = len(s.Correct), mover.Bytes(s.Correct), 0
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
		plog := runLog(log, runlog.KindMove)
		_, target, _, plans, code, ok := previewMove(ctx, plog, out, c, configPath, stateDir, lockPath, a)
		if !ok {
			return code
		}
		if code, done := refuseMove(plog, plans); done {
			return code
		}
		if ov := makeOverview(target, plans); ov.bytes > 0 {
			yes, err := askStart(ctx, out, confirmInput, moveQuestion(ov, target))
			if err != nil || !yes {
				if out != nil {
					out.Println("aborted, nothing moved")
				} else {
					plog.Info("aborted, nothing moved")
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
	// Collects the totals of "run finished" and of the metrics; a move
	// is no run of the history and runs no hooks (never begun).
	s, ctx, log := newRunSum(ctx, log, runlog.KindMove, "move")
	cfg, g, pendingCode, ok := startRun(ctx, log, out, c, nil, configPath, stateDir, nil)
	if !ok {
		return 1
	}
	target, code := resolveTargets(ctx, log, out, c, cfg, a)
	if target == nil {
		return code
	}
	start := time.Now()
	defer func() { s.endMove(ctx, cfg.StateDir, start, code) }()
	attrs := []any{"until", start.Add(moveRun).Format(logx.Minute), "move_to", string(target.To), "targets", targetArgs(target)}
	if a.pin {
		attrs = append(attrs, "pin", true)
	}
	log.Info("run started", attrs...)
	r, ok := newRunner(ctx, log, out, c, cfg, g, start, start.Add(moveRun), nil, target, false)
	if !ok {
		return 1
	}
	plans := r.planAll(ctx)
	if ctx.Err() != nil {
		log.Info("stopped before the overview: nothing moved")
		return 1 // run turns it into the code of the signal
	}
	if refusePinned(log, target, plans) {
		return 1
	}
	switch {
	case asked:
		// Planned again under the lock: the numbers that are moved now.
		ov := makeOverview(target, plans)
		log.Info("planned again under the mover lock", "files", ov.files, "bytes", ui.Bytes(ov.bytes))
		if out != nil {
			out.Println(fmt.Sprintf("planned again: %s, %s", ui.Plural(ov.files, "file"), ui.Bytes(ov.bytes)))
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
		keepCode := 0
		for _, pd := range plans {
			keepCode = max(keepCode, updateKeep(log, cfg, target, pd, false, time.Now(), a))
		}
		if out != nil {
			out.Println("nothing to move")
		}
		prior := max(pendingCode, keepCode)
		return max(prior, r.finish(ctx, prior, ""))
	}
	if out != nil {
		r.rep = newReport(out, cfg, true)
		for _, row := range r.held {
			r.rep.add(row)
		}
	}
	// The plans are made: the total is exact.
	names := make([]string, len(plans))
	for i, pd := range plans {
		names[i] = pd.d.Name
	}
	r.total = newRunTotal(names)
	full := false
	for _, pd := range plans {
		r.total.set(pd.d.Name, planBytes(target, pd), false)
	}
	keepCode := 0
	for _, pd := range plans {
		if ctx.Err() != nil {
			r.total.end(pd.d.Name, 0)
			r.rep.add(dsRow{Name: pd.d.Name, Status: "stopped"})
			continue
		}
		if r.move(ctx, pd) {
			return 1
		}
		full = full || r.lastFull
		keepCode = max(keepCode, updateKeep(log, cfg, target, pd, r.lastFull, time.Now(), a))
	}
	prior := max(pendingCode, keepCode)
	code = max(prior, r.finish(ctx, prior, ""))
	if full {
		// Like a move refused up front: nothing fitted.
		code = max(code, 1)
	}
	return code
}

// takeMoveLock takes the mover lock without waiting; it logs why not.
func takeMoveLock(log *slog.Logger, lockPath string) (*lock.Lock, error) {
	l, err := lock.TryLock(lockPath)
	if errors.Is(err, lock.ErrLocked) {
		log.Error("another zfs-tierd run is in progress: not starting", "lock", lockPath)
		return nil, err
	}
	if err != nil {
		log.Error("cannot take the mover lock", "err", err)
		return nil, err
	}
	return l, nil
}

// busyOnly reports whether a preview planned nothing because a run in
// progress had the windows open: no overview that says "nothing to
// move".
func busyOnly(r *runner, plans []*planned) bool { return len(plans) == 0 && r.busy > 0 }

// previewMove plans the targets of a without the lock and shows the
// overview (--dry-run, and the question of an interactive move); a run
// holding the lock at lockPath may have windows open.
func previewMove(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, configPath, stateDir, lockPath string,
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
	r.lockPath = lockPath
	plans = r.planAll(ctx)
	if ctx.Err() != nil {
		log.Info("stopped before the overview: nothing moved")
		return nil, nil, nil, nil, 1, false // run turns it into the code of the signal
	}
	if refusePinned(log, target, plans) {
		return nil, nil, nil, nil, 1, false
	}
	if busyOnly(r, plans) {
		return nil, nil, nil, nil, 1, false
	}
	showOverview(log, out, cfg, target, plans)
	return cfg, target, r, plans, 0, true
}

// refusePinned logs the targets of move --to hdd that meet a pin, one
// error each with unpin as the fix, and reports whether there were any:
// the move then moves nothing.
func refusePinned(log *slog.Logger, t *mover.Target, plans []*planned) bool {
	found := false
	for _, pd := range plans {
		for _, x := range pd.p.PinnedTargets {
			found = true
			log.Error(pinnedTargetMsg(t.Items[x.Target].Arg, x), "fix", "zfs-tierd unpin "+shell.Quote(x.Pin))
		}
	}
	return found
}

// pinnedTargetMsg is the error of target arg that meets a pin.
func pinnedTargetMsg(arg string, x mover.PinnedTarget) string {
	what := "pinned"
	switch x.Meet {
	case mover.PinAbove:
		what = "inside the pinned " + ui.Safe(x.Pin)
	case mover.PinBelow:
		what = "holds the pinned " + ui.Safe(x.Pin)
	}
	return ui.Safe(arg) + ": " + what + ", nothing moved"
}

// refuseMove ends a move whose plans cannot move anything: none could be
// planned, or nothing fits on the SSD (done true, exit code).
func refuseMove(log *slog.Logger, plans []*planned) (code int, done bool) {
	if len(plans) == 0 {
		log.Error("no target could be planned: nothing moved")
		return 1, true
	}
	if full, ssd := ssdFull(plans); full {
		attrs := []any{}
		if ssd {
			attrs = append(attrs, "fix", NoRoomFix)
		}
		log.Error(NoRoomMsg, attrs...)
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
	// The question needs a terminal; --yes answers it.
	log.Error(a.name()+" needs a terminal to ask", "fix", moveCommand(a))
	return 2, false
}

// moveCommand is the command line of the move a with --yes.
func moveCommand(a moveArgs) string {
	cmd := "zfs-tierd move --yes --to " + string(a.to)
	if a.pin {
		cmd = "zfs-tierd pin --yes"
	}
	if a.dataset != "" {
		cmd += " --dataset " + shell.Quote(a.dataset)
	}
	if a.untilArg != "" {
		cmd += " --until " + shell.Quote(a.untilArg)
	}
	for _, p := range a.paths {
		cmd += " " + shell.Quote(p)
	}
	return cmd
}

// moveQuestion is the question before a move: "Move 3 files (1.20G)
// to the HDDs?", for a pin "Move 3 files (1.20G) to the SSD and pin
// them?".
func moveQuestion(o overview, t *mover.Target) string {
	where := "the HDDs"
	if t.To == mover.ToSSD {
		where = "the SSD"
	}
	if t.Pin {
		where += " and pin them"
	}
	return fmt.Sprintf("Move %s (%s) to %s?", ui.Plural(o.files, "file"), ui.Bytes(o.bytes), where)
}

// askStart asks question with "[y/N]" (on stdout, or stderr in log
// mode); only y or yes starts.
func askStart(ctx context.Context, out *ui.Out, in io.Reader, question string) (bool, error) {
	if out != nil {
		out.Printf("%s [y/N] ", question)
	} else {
		fmt.Fprintf(os.Stderr, "%s [y/N] ", question)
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
	res := &mover.Resolver{ZFS: c, MountInfo: moveMountInfo, Datasets: cfg.Datasets, To: a.to, Mountpoints: a.pin,
		Warn: func(msg string, attrs ...any) { log.Warn(msg, attrs...) }}
	t := &mover.Target{To: a.to, Until: a.until, Pin: a.pin}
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
			logTargetError(log, te)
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
// space guard cut every file and none is left; ssdLimit: the SSD's data
// limit was reached (not only a quota).
func ssdFull(plans []*planned) (full, ssdLimit bool) {
	cut, left := false, 0
	for _, pd := range plans {
		s := &pd.p.Selection
		left += len(s.Correct)
		if s.Cut != nil && s.Cut.ToSSD {
			cut = true
			ssdLimit = ssdLimit || s.Cut.SSDLimit
		}
	}
	return cut && left == 0, ssdLimit
}

// NoRoomMsg and NoRoomFix: move --to ssd refused, nothing fits (the
// limits are in the overview above).
const (
	NoRoomMsg = "nothing fits on the SSD: nothing moved"
	NoRoomFix = "zfs-tierd run-once --emergency   # frees SSD space"
)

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
			addTally(&o.tally[i], *tt)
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

// addTally adds the counts of y to x.
func addTally(x *mover.TargetTally, y mover.TargetTally) {
	x.Files += y.Files
	x.SSD += y.SSD
	x.HDD += y.HDD
	x.Move.Files += y.Move.Files
	x.Move.Bytes += y.Move.Bytes
	x.Already += y.Already
	x.Open += y.Open
	x.Pinned += y.Pinned
	x.Young += y.Young
	for r, n := range y.Other {
		if x.Other == nil {
			x.Other = map[mover.Reason]int{}
		}
		x.Other[r] += n
	}
	x.NoSpace += y.NoSpace
	x.Metadata += y.Metadata
	x.Shared += y.Shared
}

// skippedLine groups the skipped files of all targets by reason word,
// like run-once: "skipped: 1 open, 1 in snapshot, 2 in metadata"; ""
// if none. Files left out for space have their own note.
func (o overview) skippedLine() string {
	words := map[string]int{}
	for _, x := range o.tally {
		words[mover.SkipOpen.Word()] += x.Open
		words[mover.SkipPinned.Word()] += x.Pinned
		words[mover.SkipInMetadata.Word()] += x.Metadata
		for r, n := range x.Other {
			words[r.Word()] += n
		}
	}
	return skipsNote(words)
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
		note("%s younger than min_age: moved anyway", ui.Plural(n, "file"))
	}
	if l := o.skippedLine(); l != "" {
		note("%s", l)
	}
	if o.shared > 0 {
		note("%s shared with a snapshot or clone: stays", ui.Bytes(o.shared))
	}
	if n := o.sum(func(x mover.TargetTally) int { return x.NoSpace }); n > 0 {
		note("not enough space for %s: %s", ui.Plural(n, "file"), strings.Join(o.cuts, "; "))
	}
	windows, took := estimate(o.bytes, cfg.Batch, toSSD)
	if o.bytes == 0 {
		note("nothing to move")
	} else {
		note("%s, takes %s", ui.Bytes(o.bytes), roughly(took))
	}
	for _, l := range fillLines(plans, toSSD) {
		note("%s", l)
	}
	var warns []string
	if toSSD {
		now := time.Now()
		var held [][2]string // how long, dataset
		dates := map[string]bool{}
		pins := 0 // datasets whose targets stay pinned
		pinned := alreadyPinned(cfg, t)
		for _, pd := range plans {
			if !keptAny(t, pd) {
				continue // nothing of it moves
			}
			if t.Pin || allPinned(t, pd, pinned) {
				pins++
				held = append(held, [2]string{"", pd.d.Name})
				continue
			}
			until, ok := keepUntil(t, pd.d, now)
			if !ok {
				warns = append(warns, fmt.Sprintf("min_age of %s is 0: the next night moves them back to the HDDs", pd.d.Name))
				continue
			}
			// The first window after the keep entry expires, as status
			// shows it; an expiry at midnight also names the last day.
			moves := ui.WhenAt(movesAt(cfg.Schedule, until, now), now)
			w := "until " + moves
			if day, ok := ui.Through(until.Local(), now); ok {
				w = "through " + day + ", moves " + moves
			}
			dates[w] = true
			held = append(held, [2]string{w, pd.d.Name})
		}
		switch {
		case len(held) > 0 && pins == len(held):
			note("pinned on SSD: stays until zfs-tierd unpin")
		case len(dates) == 1 && pins == 0:
			note("kept on SSD %s", held[0][0])
		default:
			for _, h := range held {
				if h[0] == "" {
					note("pinned on SSD: %s", h[1])
				} else {
					note("kept on SSD %s: %s", h[0], h[1])
				}
			}
		}
	}

	if out == nil {
		for i, it := range o.items {
			x := o.tally[i]
			log.Info("move overview", "target", it.Arg, "dataset", it.Dataset, "member", it.Member, "move_to", string(t.To),
				"files", x.Files, "on_ssd", ui.Bytes(x.SSD), "on_hdd", ui.Bytes(x.HDD),
				slog.Group("move", "files", x.Move.Files, "bytes", ui.Bytes(x.Move.Bytes)),
				"already_there", x.Already, "open", x.Open, "pinned", x.Pinned, "young", x.Young, "other", x.OtherCount(), "no_space", x.NoSpace,
				"in_metadata", x.Metadata)
		}
		log.Info("move estimate", "move_to", string(t.To), "files", o.files, "bytes", ui.Bytes(o.bytes),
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
		ui.Col{Name: "ALREADY", Right: true}, ui.Col{Name: "OPEN", Right: true}, ui.Col{Name: "PINNED", Right: true},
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
		addTally(&tot, x)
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
	return []string{name, fmt.Sprint(x.Files), ui.Bytes(x.SSD), ui.Bytes(x.HDD), fmt.Sprint(x.Move.Files), ui.Bytes(x.Move.Bytes),
		fmt.Sprint(x.Already), fmt.Sprint(x.Open), fmt.Sprint(x.Pinned), fmt.Sprint(x.Young), fmt.Sprint(x.OtherCount() + x.NoSpace + x.Metadata)}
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

// fillLines are the SSD fill of each pool before and after the move, in
// percent of its data limit: "SSD of tank: 33% → 41% of 2.90G".
func fillLines(plans []*planned, toSSD bool) []string {
	var pools []string
	sps := map[string]mover.Special{}
	delta := map[string]int64{}
	for _, pd := range plans {
		sp := pd.p.SpecialSpace
		if sp.DataLimit() == 0 {
			continue
		}
		if _, ok := sps[pd.p.Pool]; !ok {
			pools = append(pools, pd.p.Pool)
			sps[pd.p.Pool] = sp
		}
		if toSSD {
			for _, c := range pd.p.Selection.Correct {
				delta[pd.p.Pool] += int64(c.Bytes)
			}
		} else {
			for _, c := range pd.p.Selection.Move {
				delta[pd.p.Pool] -= int64(c.OnSSD)
			}
		}
	}
	var ls []string
	for _, pool := range pools {
		sp := sps[pool]
		after := sp
		after.Alloc = uint64(max(int64(sp.Alloc)+delta[pool], 0))
		ls = append(ls, fmt.Sprintf("SSD of %s: %.0f%% → %.0f%% of %s", pool,
			emergency.FillPct(sp), emergency.FillPct(after), ui.Bytes(sp.DataLimit())))
	}
	return ls
}

// keepUntil is when the keep entries of a move to the SSD in dataset d
// expire: --until, else now + min_age; ok false: no entry (min_age 0).
func keepUntil(t *mover.Target, d config.Dataset, now time.Time) (until time.Time, ok bool) {
	switch {
	case t.Pin:
		return time.Time{}, true
	case !t.Until.IsZero():
		return t.Until, true
	case d.Rules.MinAge == 0:
		return time.Time{}, false
	}
	return now.Add(time.Duration(d.Rules.MinAge)), true
}

// updateKeep writes the keep list after the move of the dataset of pd:
// to the SSD, one entry until keepUntil (none: warned in the overview)
// per target that moved or was there already (kept); none for a target
// the space guard cut entirely, and with full (the SSD was above its
// data limit, nothing moved) only for those already there. To the HDDs,
// the entries of the targets go. Expired entries are dropped. A corrupt
// list is replaced with a warning. A list that cannot be written is an
// error (1): the next night would move the files back; its fix repeats
// the move a, which then only writes the list.
func updateKeep(log *slog.Logger, cfg *config.Config, t *mover.Target, pd *planned, full bool, now time.Time, a moveArgs) int {
	d := pd.d
	var add, remove []mover.KeepEntry
	until, keep := keepUntil(t, d, now)
	for i, it := range t.Items {
		if it.Dataset != d.Name {
			continue
		}
		e := it.Keep(until)
		if t.Pin {
			e = it.Pin()
		}
		switch {
		case t.To == mover.ToHDD:
			remove = append(remove, e)
		case keep && kept(pd, i, full):
			e.Placed = movedPlaced(pd, i, now)
			add = append(add, e)
		}
	}
	if len(add) == 0 && len(remove) == 0 {
		return 0
	}
	// Under the lock: the list does not change before UpdateKeep.
	old, _ := mover.LoadKeep(cfg.StateDir)
	pinned := func(e mover.KeepEntry) bool {
		return slices.ContainsFunc(old, func(o mover.KeepEntry) bool { return o.Pinned && o.Same(e) })
	}
	corrupt, err := mover.UpdateKeep(cfg.StateDir, add, remove, now)
	if corrupt != nil {
		log.Warn("keep list unreadable: replaced", "err", corrupt)
	}
	if err != nil {
		log.Error(keepSaveMsg, "err", err, "fix", moveCommand(a)+keepSaveFixNote)
		return 1
	}
	for _, e := range add {
		switch {
		case e.Pinned:
			log.Info("pinned on the SSD", "dataset", d.Name, "target", e.Path)
		case pinned(e):
			log.Info("already pinned: pin kept", "dataset", d.Name, "target", e.Path)
		default:
			log.Info("kept on the SSD", "dataset", d.Name, "target", e.Path,
				"until", e.Until.Local().Format(logx.Minute))
		}
	}
	return 0
}

// movedPlaced is where the files of target i of a move to the SSD
// planned in pd are after the move, as planned (nil if unknown).
func movedPlaced(pd *planned, i int, now time.Time) *mover.KeepPlaced {
	ts := pd.p.Selection.Targets
	x, ok := ts[i]
	if !ok || x == nil {
		return nil
	}
	moved := min(x.Move.Bytes, x.HDD)
	return &mover.KeepPlaced{At: now, Files: x.Files, SSD: x.SSD + moved, HDD: x.HDD - moved}
}

// kept reports whether target i of a move to the SSD planned in pd gets
// a keep entry: it moves files (none if full: nothing moved), or all of
// them are there already. A target the space guard cut entirely moves
// nothing and gets none.
func kept(pd *planned, i int, full bool) bool {
	x := pd.p.Selection.Targets[i]
	if x == nil {
		return !full
	}
	if x.NoSpace > 0 && x.Move.Files == 0 {
		return false
	}
	return !full || x.Move.Files == 0
}

// alreadyPinned reports which items of a move to the SSD are pinned
// already: their pin stays, no keep entry ends it (updateKeep).
func alreadyPinned(cfg *config.Config, t *mover.Target) map[int]bool {
	if t.Pin {
		return nil
	}
	old, _ := mover.LoadKeep(cfg.StateDir)
	out := map[int]bool{}
	for i, it := range t.Items {
		e := it.Keep(time.Time{})
		if slices.ContainsFunc(old, func(o mover.KeepEntry) bool { return o.Pinned && o.Same(e) }) {
			out[i] = true
		}
	}
	return out
}

// allPinned reports whether every target of the dataset of pd that
// gets a keep entry is pinned already.
func allPinned(t *mover.Target, pd *planned, pinned map[int]bool) bool {
	for i, it := range t.Items {
		if it.Dataset == pd.d.Name && kept(pd, i, false) && !pinned[i] {
			return false
		}
	}
	return true
}

// keptAny reports whether a target of the dataset of pd gets a keep
// entry (kept).
func keptAny(t *mover.Target, pd *planned) bool {
	for i, it := range t.Items {
		if it.Dataset == pd.d.Name && kept(pd, i, false) {
			return true
		}
	}
	return false
}

const (
	// keepSaveMsg: the keep list cannot be written after a move.
	keepSaveMsg = "cannot save the keep list: the next night may move them back"
	// keepSaveFixNote follows the repeated move in the fix.
	keepSaveFixNote = "   # once the error is fixed"
)

// moveUsage checks the move flags (parseCLI): --to ssd|hdd, either
// --dataset or paths, --yes and --dry-run not together, --until only
// to the SSD.
func moveUsage(to, dataset string, paths []string, yes, dry, until bool) string {
	switch {
	case to == "":
		return "move needs --to ssd or --to hdd"
	case !slices.Contains([]string{"ssd", "hdd"}, to):
		return fmt.Sprintf("unknown --to %q (ssd, hdd)", to)
	case dataset != "" && len(paths) > 0:
		return "give either --dataset or paths, not both"
	case dataset == "" && len(paths) == 0:
		return "move needs files or directories, or --dataset DATASET for a whole filesystem"
	case yes && dry:
		return "--yes and --dry-run exclude each other: drop one"
	case until && to != "ssd":
		return "--until needs --to ssd: drop --until"
	}
	return ""
}

// maxUntilYears bounds --until: more is a typo, and the keep list
// cannot store years past 9999.
const maxUntilYears = 100

// parseUntil parses --until: a duration from now ("30d", like
// min_age), a date (kept through that day, until the next local
// midnight) or an RFC 3339 time. It must lie after now and at most
// maxUntilYears ahead.
func parseUntil(s string, now time.Time) (time.Time, error) {
	var t time.Time
	if d, err := config.ParseDuration(s); err == nil {
		t = now.Add(time.Duration(d))
	} else if errors.Is(err, config.ErrDurationTooLong) {
		return time.Time{}, untilTooFar(s)
	} else if day, err := time.ParseInLocation(time.DateOnly, s, time.Local); err == nil {
		t = day.AddDate(0, 0, 1)
	} else if t, err = time.Parse(time.RFC3339, s); err != nil {
		return time.Time{}, fmt.Errorf("invalid value %q for --until %s (e.g. 30d, 2027-01-31)", s, flagUntil.arg)
	}
	if !t.After(now) {
		return time.Time{}, fmt.Errorf("--until %s is not in the future: give a later date or a duration like 30d", s)
	}
	if t.After(now.AddDate(maxUntilYears, 0, 0)) {
		return time.Time{}, untilTooFar(s)
	}
	return t, nil
}

// untilTooFar is the error of an --until s beyond maxUntilYears.
func untilTooFar(s string) error {
	return fmt.Errorf("--until %s is more than %d years ahead: give an earlier date", s, maxUntilYears)
}

// logTargetError logs a target that cannot be used: the path first,
// its fix on a line of its own.
func logTargetError(log *slog.Logger, te *mover.TargetError) {
	var attrs []any
	if te.Fix != "" {
		attrs = append(attrs, "fix", te.Fix)
	}
	log.Error(te.Error(), attrs...)
}
