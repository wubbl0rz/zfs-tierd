package mover

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"syscall"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

// Options control one mover run.
type Options struct {
	Batch config.Batch
	// Flags are the rewrite flags of the run (resolved from config, the
	// kernel module's capabilities and the pool feature); members with
	// NoPhysical drop -P.
	Flags    rewrite.Flags
	Deadline time.Time // no new batch after this (end of schedule)
	// Health, if set, is called before every batch and before the
	// correction run; an error (a *PoolStopError) stops all work on the
	// pool.
	Health func(ctx context.Context) error
	// Progress, if set, is called after each batch.
	Progress func(Progress)
	// Enough, if set, is called after each batch but the last one with
	// the progress of the dataset: a non-empty reason ends the batches
	// (Result.Enough; the correction run follows as usual). The
	// emergency run stops this way once the special class fill is below
	// its stop_at, or when moving does not lower it.
	Enough func(ctx context.Context, p Progress) string
	// Night keeps tonight's window state next to the config;
	// the zero value keeps it in memory only.
	Night night.Store
	// ToSSD: a move --target ssd. Its candidates go through
	// the correction run, which then has no time budget (only the
	// Deadline) and bounds each rewrite call by its size.
	ToSSD bool
}

// flags returns the rewrite flags for files of member m.
func (o Options) flags(m *Member) rewrite.Flags {
	fl := o.Flags
	if m.NoPhysical {
		fl.Physical = false
	}
	return fl
}

// PoolStopError ends all work on a pool for the night: the
// pool's health changed during the run, a rewrite hit an I/O error or
// found the pool full, or a command was slow.
type PoolStopError struct {
	Pool   string
	Reason string // short, for status columns: "pool DEGRADED", "I/O error", "no space left", ...
	// Failed: a rewrite failed with the error that stopped the pool (I/O
	// error, no space left): the run counts as failed.
	Failed bool
	Err    error // details, may be nil
}

func (e *PoolStopError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("pool %s: %s: %v", e.Pool, e.Reason, e.Err)
	}
	return fmt.Sprintf("pool %s: %s", e.Pool, e.Reason)
}

const (
	// firstTarget is the size of the first batch, before any throughput
	// is known.
	firstTarget = 64 << 20
	minTarget   = 16 << 20
	// maxChunk caps one rewrite range, so a single big file never keeps
	// a window open for long.
	maxChunk = 128 << 20
	// correctTimeout bounds one rewrite call of the correction run.
	correctTimeout = 10 * time.Minute
)

// closeTimeout bounds opening and closing a window (each with its own
// context; both ignore cancellation). closeSyncTimeout bounds the zpool
// sync before closing: it is optional (`zfs set` waits for the txg
// anyway) and must never use up the time of the close (a sync
// took 1m48s on a dying HDD). The daemon's stopTimeout
// covers both. Variables for tests.
var (
	closeTimeout     = 2 * time.Minute
	closeSyncTimeout = 30 * time.Second
)

// ctimeTolerance: the correction run checks every file changed since
// the first window of the run opened, less this tolerance (coarse
// timestamps). A variable for tests.
var ctimeTolerance = 10 * time.Second

// watchdogGrace: the watchdog deadline is max_seconds + 10 s. A variable
// for tests.
var watchdogGrace = 10 * time.Second

// Integration tests shorten ctimeTolerance and watchdogGrace with these
// environment variables (Go durations) instead of waiting them out; only
// binaries built with the testhook tag read them (hook_on.go).
const (
	CtimeToleranceEnv = "ZFS_TIERD_TEST_CTIME_TOLERANCE"
	WatchdogGraceEnv  = "ZFS_TIERD_TEST_WATCHDOG_GRACE"
)

// Errors that end the run for a dataset.
var (
	// ErrWatchdog: a rewrite did not finish in time; the window was closed
	// and the mover pauses this dataset.
	ErrWatchdog = errors.New("watchdog: zfs rewrite took too long, mover paused for this dataset")
	// ErrCloseWindow: closing a window failed. Dangerous (new writes go to
	// the HDDs); recover must run.
	ErrCloseWindow = errors.New("closing the tiering window failed")
)

// Window is one open/close interval.
type Window struct {
	Opened, Closed time.Time
}

// Result summarizes a run for one dataset.
type Result struct {
	// Enough is why Options.Enough ended the batches early ("" if it
	// did not).
	Enough string
	// Moved counts the planned files rewritten without a failure or a
	// skip, and the bytes rewritten (also of a file whose other range
	// failed).
	Moved Tally
	// SkippedChanged and SkippedOpen count the files the run skipped
	// itself (each file once; files the plan already skipped are not
	// counted again).
	SkippedChanged int
	SkippedOpen    int
	// Skipped is the number of files skipped in the plan or the run,
	// each counted once; a file corrected in the end is not skipped.
	Skipped int
	// Failed counts the batches and corrections in which a rewrite
	// failed.
	Failed int
	// CorrectFailed counts the corrections whose rewrite failed.
	CorrectFailed int
	Windows       []Window
	OpenTime      time.Duration
	Corrected     Tally
	Stopped       string // why the run ended early, empty if complete
	// CorrectionSkipped: the special class was above its data limit, the
	// correction run was skipped.
	CorrectionSkipped bool
	// MoveFailed counts the planned files (and bytes) whose rewrite
	// failed (not in Moved).
	MoveFailed Tally
	// Decoupled are the block-cloned bytes of the moved files, now stored
	// separately (without -C).
	Decoupled uint64
	// Files is the outcome of every file, only with Env.RecordFiles:
	// planned moves, corrections, then the skips of the plan.
	Files []FileOutcome
	// NoEffect counts the files left out because zfs rewrite had no
	// effect on their member (checkNoEffect); the files checked are in
	// MoveFailed.
	NoEffect int
	// Blind counts the batches and correction runs left out because the
	// open-file detection is blind (file leases refused: scan.BlindError,
	// an ERROR): the dataset fails (exit 1).
	Blind int
	// ChildFailed counts the rewrite children that died without being
	// told to (killed from outside, crashed): an ERROR, the dataset fails
	// (exit 1).
	ChildFailed int

	// poolStop: a rewrite hit an I/O error or found the pool full; no
	// more work on the pool tonight.
	poolStop *PoolStopError

	// night is tonight's window state, nil until the first window.
	night      *nightRun
	nightState *night.Night
	nightWarn  bool // a write of the night state failed (warned once)

	failed      map[key]bool
	reached     map[key]bool        // planned moves the rewrite child reached (Moved.Files: those neither failed nor skipped)
	refused     map[Reason][]string // files zfs rewrite can never process, as shown
	unphysical  map[key]string      // files changed during zfs rewrite -P, rewritten again without -P, as shown
	lost        map[int]bool        // members whose mountpoint shows another filesystem now
	idx         map[key]int         // file → index in Files (moves)
	skipped     map[key]bool        // skipped by the run
	corrected   map[key]bool        // correction attempted: true if it succeeded
	corrections []FileOutcome       // outcomes of the correction run
}

func newResult() Result {
	return Result{failed: map[key]bool{}, skipped: map[key]bool{}, corrected: map[key]bool{},
		refused: map[Reason][]string{}, lost: map[int]bool{}}
}

// refuse records a file zfs rewrite refused for good: a
// skip, not a failure; finish logs one warning per reason.
func (r *Result) refuse(p *Plan, c *Candidate, why Reason) {
	k := c.key()
	r.runSkip(p, k)
	r.mark(k, ActSkip, why.Word())
	if r.refused == nil {
		r.refused = map[Reason][]string{}
	}
	r.refused[why] = append(r.refused[why], c.shown())
}

// refusedMsgs are the warnings about files zfs rewrite refused, one per
// reason and dataset.
var refusedMsgs = map[Reason]string{
	SkipQuota:      "zfs rewrite refused files whose user, group or project is at its quota (Disk quota exceeded); they stay where they are",
	SkipPermission: "zfs rewrite refused files (Operation not permitted: immutable or append-only attribute?); they stay where they are",
	SkipReadOnly:   "zfs rewrite refused files on a read-only filesystem; they stay where they are",
	SkipAccess:     "zfs rewrite refused files (Permission denied: CAP_DAC_OVERRIDE missing or a security module like AppArmor denied it?); they stay where they are",
}

// runSkip records a file the run skips; it reports whether the file is
// new to the skip counts (not skipped before by the plan or the run).
func (r *Result) runSkip(p *Plan, k key) bool {
	if r.skipped[k] || p.Selection.skippedKeys[k] {
		return false
	}
	r.skipped[k] = true
	return true
}

// FailedFiles is the number of files whose rewrite failed (moves and
// corrections).
func (r *Result) FailedFiles() int {
	return r.MoveFailed.Files + r.CorrectFailed + r.NoEffect
}

// mark records the outcome of a planned move. A failure sticks, and a
// later successful range does not hide a skip.
func (r *Result) mark(k key, a Action, why string) {
	i, ok := r.idx[k]
	if !ok {
		return
	}
	o := &r.Files[i]
	if o.Action == ActFailed || (a == ActMoved && o.Action == ActSkip && o.Reason != WhyStopped) {
		return
	}
	o.Action, o.Reason = a, why
}

func partialWord(c *Candidate) string {
	if c.Whole() {
		return ""
	}
	return WhyPartial
}

// unit is one piece of work: a whole file or one range of it.
type unit struct {
	c *Candidate
	r *zfs.Range // nil: whole file
}

func (u unit) bytes() uint64 {
	if u.r == nil {
		return u.c.Bytes
	}
	return u.r.Length
}

// headsFirst moves the smallest unit of every member to the front,
// smallest first, the rest keeps its order (oldest first). The no-effect
// check reads back the files of every member's first batch with a zdb
// run of the whole pool: with every member in the first
// batch (as far as their heads fit), one run checks them all instead of
// one run per batch in which another member shows up.
func headsFirst(us []unit) []unit {
	head := map[int]int{} // member → index of its smallest unit
	for i, u := range us {
		if j, ok := head[u.c.Member]; !ok || u.bytes() < us[j].bytes() {
			head[u.c.Member] = i
		}
	}
	if len(head) < 2 {
		return us
	}
	idx := slices.Collect(maps.Values(head))
	slices.SortFunc(idx, func(a, b int) int {
		if c := cmp.Compare(us[a].bytes(), us[b].bytes()); c != 0 {
			return c
		}
		return a - b
	})
	out := make([]unit, 0, len(us))
	taken := map[int]bool{}
	for _, i := range idx {
		out = append(out, us[i])
		taken[i] = true
	}
	for i, u := range us {
		if !taken[i] {
			out = append(out, u)
		}
	}
	return out
}

// splitUnits turns candidates into units of at most chunk bytes (cut at
// block boundaries, blockChunk; one block if a block is larger).
func splitUnits(cs []Candidate, chunk uint64) []unit {
	var us []unit
	for i := range cs {
		c := &cs[i]
		if c.Whole() && c.Bytes <= chunk {
			us = append(us, unit{c: c})
			continue
		}
		ranges := c.Ranges
		if c.Whole() {
			ranges = c.Data
			if ranges == nil {
				ranges = []zfs.Range{{Offset: 0, Length: uint64(c.Size)}}
			}
		}
		ch := blockChunk(chunk, c.Blksize)
		for _, r := range ranges {
			for off := r.Offset; off < r.Offset+r.Length; {
				n := min(ch-(off%ch), r.Offset+r.Length-off)
				us = append(us, unit{c: c, r: &zfs.Range{Offset: off, Length: n}})
				off += n
			}
		}
	}
	return us
}

// blockChunk rounds chunk down to whole blocks of blk bytes (at least
// one block; blk 0: unknown, chunk as is). Chunks are MiB multiples, a
// recordsize above 1M (or an odd single block) may not divide them: a
// unit boundary inside a block would make both calls rewrite that block
// (the child widens every -P range to whole blocks, OpenZFS #19368).
func blockChunk(chunk uint64, blk uint32) uint64 {
	b := uint64(blk)
	if b == 0 || chunk%b == 0 {
		return chunk
	}
	return max(chunk/b*b, b)
}

// Move runs the batches for one plan, then the correction run.
func (e *Env) Move(ctx context.Context, p *Plan, opt Options) (Result, error) {
	res := newResult()
	if e.RecordFiles {
		res.idx = make(map[key]int, len(p.Selection.Move))
		for i := range p.Selection.Move {
			c := &p.Selection.Move[i]
			res.idx[c.key()] = len(res.Files)
			o := moveOutcome(c, ActSkip)
			o.Reason = WhyStopped
			res.Files = append(res.Files, o)
		}
	}
	total := Bytes(p.Selection.Move)
	log := e.Log.With("dataset", p.Dataset.Name)
	maxBytes := uint64(opt.Batch.MaxBytes)
	chunk := max(min(maxBytes, maxChunk)&^(1<<20-1), 1<<20)
	units := headsFirst(splitUnits(p.Selection.Move, chunk))
	moved := map[key]bool{}
	res.reached = moved
	target := min(uint64(firstTarget), maxBytes)
	runStart := e.Now()

	checked := map[int]bool{} // members whose first batch was checked (checkNoEffect)
	// Members where zfs rewrite has no effect (no correction either),
	// and the no-effect check of the last batch, done with the
	// correction run's zdb run.
	noEffect := &noEffect{dead: map[int]bool{}}
	stop := func(err error) (Result, error) {
		res.Stopped = err.Error()
		var ps *PoolStopError
		if errors.As(err, &ps) {
			res.Stopped = ps.Reason
		}
		log.Warn("mover stopped, correction run skipped", "reason", err)
		e.finish(p, &res)
		return res, err
	}
	for i := 0; i < len(units); {
		if ctx.Err() != nil {
			res.Stopped = "interrupted"
			break
		}
		if !e.Now().Before(opt.Deadline) {
			res.Stopped = "end of schedule window"
			break
		}
		if opt.Health != nil {
			if err := opt.Health(ctx); err != nil {
				return stop(err)
			}
		}
		// A zfs send -p/-R of the dataset would carry the window
		// (special_small_blocks=0 and the journal) to its copy: wait
		// for it to finish.
		if !e.waitSends(ctx, p.Dataset.Name, opt.Deadline) {
			res.Stopped = "end of schedule window"
			if ctx.Err() != nil {
				res.Stopped = "interrupted"
			}
			break
		}
		var batch []unit
		var size uint64
		for i < len(units) && (len(batch) == 0 || size+units[i].bytes() <= target) {
			batch = append(batch, units[i])
			size += units[i].bytes()
			i++
		}
		batch = e.verify(p, batch, &res)
		if len(batch) == 0 {
			continue
		}
		// The night state before the window: a crash from here on is
		// corrected at the next start.
		if err := e.recordBatch(ctx, p, opt, batch, &res); err != nil {
			e.finish(p, &res)
			return res, err
		}

		w, written, done, rewriteTime, err := e.window(ctx, p, batch, opt, &res)
		if !w.Opened.IsZero() {
			res.Windows = append(res.Windows, w)
			res.OpenTime += w.Closed.Sub(w.Opened)
		}
		for i, u := range batch {
			k := u.c.key()
			if res.skipped[k] {
				continue // refused or gone while the batch ran
			}
			if done == nil || !done[i] {
				// Never reached (killed, hung, stopped after an I/O
				// error): neither moved nor failed.
				continue
			}
			moved[k] = true
			if !res.failed[k] {
				res.mark(k, ActMoved, partialWord(u.c))
			}
		}
		res.Moved.Bytes += written
		if opt.Progress != nil {
			opt.Progress(Progress{Done: res.Moved.Bytes, Total: total, Windows: len(res.Windows)})
		}
		if err != nil {
			e.finish(p, &res)
			return res, err
		}
		if res.poolStop != nil {
			return stop(res.poolStop)
		}
		log.Debug("batch done", "bytes", HumanBytes(written), "units", len(batch),
			"open", w.Closed.Sub(w.Opened).Round(time.Millisecond), "target", HumanBytes(target))

		t0 := e.Now()
		if nc := noEffectSample(batch, opt, checked, &res); nc != nil {
			if i < len(units) {
				if dead := e.checkNoEffect(ctx, p, nc, &res); len(dead) > 0 {
					units = dropMembers(units, i, dead, moved, &res)
					maps.Copy(noEffect.dead, dead)
				}
			} else {
				// The last batch: nothing left to spare, its check
				// shares the correction run's zdb run (one whole-pool
				// run instead of two). Not checked if the
				// run stops before the correction run.
				noEffect.last = nc
			}
		}
		checkTime := e.Now().Sub(t0)

		// Adapt the batch size so a window stays within max_seconds.
		if rewriteTime > 0 && written > 0 {
			rate := float64(written) / rewriteTime.Seconds()
			t := uint64(rate * opt.Batch.MaxDuration().Seconds() * 0.8)
			target = min(max(t, minTarget), maxBytes)
		}

		if i < len(units) && opt.Enough != nil {
			if why := opt.Enough(ctx, Progress{Done: res.Moved.Bytes, Total: total, Windows: len(res.Windows)}); why != "" {
				res.Enough = why
				log.Info("mover stops early", "reason", why)
				break
			}
		}

		// Pause so windows are open at most max_open_ratio of the time;
		// the no-effect check counts as pause. A pool that went bad
		// during the batch (slow command, new errors) stops before the
		// pause: the pause grows with a slow window (a 1m48s zpool sync
		// on a throttled HDD was followed by a 1m49s pause).
		if i < len(units) && opt.Health != nil {
			if err := opt.Health(ctx); err != nil {
				return stop(err)
			}
		}
		if i < len(units) {
			ratio := opt.Batch.OpenRatio()
			pause := time.Duration(float64(w.Closed.Sub(w.Opened))*(1/ratio-1)) - checkTime
			if rest := opt.Deadline.Sub(e.Now()); pause > rest {
				pause = rest
			}
			if err := e.Sleep(ctx, pause); err != nil {
				res.Stopped = "interrupted"
				break
			}
		}
	}

	if ctx.Err() != nil && res.Stopped == "" {
		res.Stopped = "interrupted" // during the last batch
	}
	if ctx.Err() == nil && opt.Health != nil {
		if err := opt.Health(ctx); err != nil {
			return stop(err)
		}
	}
	if ctx.Err() == nil {
		finished, err := e.correct(ctx, p, opt, res.night, noEffect, &res)
		if err != nil {
			return stop(err)
		}
		if res.poolStop != nil {
			return stop(res.poolStop)
		}
		if finished && ctx.Err() == nil {
			e.nightCorrected(ctx, opt, p.Dataset.Name, p, &res, res.night)
		}
	}
	e.finish(p, &res)
	if !opt.Flags.SkipCloned {
		var cloned uint64
		for i := range p.Selection.Move {
			c := &p.Selection.Move[i]
			if k := c.key(); moved[k] && !res.failed[k] && !res.skipped[k] {
				cloned += c.Cloned
			}
		}
		if cloned > 0 {
			res.Decoupled = cloned
			log.Info(ClonedMovedMsg, "bytes", HumanBytes(cloned))
		}
	}

	movedGroup := slog.Group("moved", "files", res.Moved.Files, "bytes", HumanBytes(res.Moved.Bytes))
	if opt.ToSSD {
		movedGroup = slog.Group("moved_to_ssd", "files", res.Corrected.Files, "bytes", HumanBytes(res.Corrected.Bytes))
	}
	skippedDone := []any{"changed", res.SkippedChanged, "open_for_writing", res.SkippedOpen, "failed", res.Failed}
	if n := p.unreadable(); n > 0 {
		skippedDone = append(skippedDone, "unreadable", n)
	}
	done := []any{
		movedGroup,
		slog.Group("windows", "count", len(res.Windows), "open_time", res.OpenTime.Round(time.Millisecond),
			"run_time", e.Now().Sub(runStart).Round(time.Second)),
		slog.Group("skipped", skippedDone...),
		slog.Group("corrected", "files", res.Corrected.Files, "bytes", HumanBytes(res.Corrected.Bytes)),
	}
	if res.Stopped != "" {
		done = append([]any{"stopped", res.Stopped}, done...)
	}
	if res.Enough != "" {
		done = append([]any{"enough", res.Enough}, done...)
	}
	log.Info("mover done", done...)
	return res, nil
}

// loseMember marks member m as left alone for the rest of the run: its
// mountpoint shows another filesystem now.
func (r *Result) loseMember(m int) {
	if r.lost == nil {
		r.lost = map[int]bool{}
	}
	r.lost[m] = true
}

// verify drops units whose file changed since the plan or is now open for
// writing, of files the run skipped already, and of members whose
// mountpoint shows another filesystem now (the member is
// left alone for the rest of the run).
func (e *Env) verify(p *Plan, batch []unit, res *Result) []unit {
	ok := map[key]bool{}
	want := map[key]bool{}
	mounted := map[int]bool{}
	for _, u := range batch {
		k := u.c.key()
		if _, seen := ok[k]; seen {
			continue
		}
		m := u.c.Member
		if _, checked := mounted[m]; !checked && !res.lost[m] {
			mounted[m] = true
			if err := e.CheckMount(p.Members[m].Name, p.Members[m].Mountpoint); err != nil {
				res.loseMember(m)
				e.Log.Warn("tree member skipped for the rest of the run", "dataset", p.Dataset.Name,
					"member", p.Members[m].Name, "reason", err.Error())
			}
		}
		if res.lost[m] {
			ok[k] = false
			res.runSkip(p, k)
			res.mark(k, ActSkip, SkipMountChanged.Word())
			continue
		}
		if res.skipped[k] {
			ok[k] = false
			continue
		}
		ctime, _, exists := p.stat(u.c)
		good := exists && ctime.Equal(u.c.Ctime())
		ok[k] = good
		if good {
			want[k] = true
		} else {
			if res.runSkip(p, k) {
				res.SkippedChanged++
			}
			res.mark(k, ActSkip, SkipChanged.Word())
			e.Log.Debug("skip: changed since plan", "path", p.Abs(u.c))
		}
	}
	open, err := e.openProbe()(p, want)
	if err != nil {
		lvl := slog.LevelWarn
		if scan.IsBlind(err) {
			lvl = slog.LevelError // blind: writers may go unseen
		}
		e.Log.Log(context.Background(), lvl, "cannot check open files, skipping batch", "err", err, "files", len(want))
		// Skipped, not silently dropped; blind detection (an ERROR) fails
		// the run.
		for k := range want {
			res.runSkip(p, k)
			res.mark(k, ActSkip, WhyUnchecked)
		}
		if scan.IsBlind(err) {
			res.Blind++
		}
		return nil
	}
	for k := range open {
		ok[k] = false
		if res.runSkip(p, k) {
			res.SkippedOpen++
		}
		res.mark(k, ActSkip, SkipOpen.Word())
	}
	var out []unit
	for _, u := range batch {
		if ok[u.c.key()] {
			out = append(out, u)
		}
	}
	return out
}

// window opens a tiering window, rewrites the batch and closes the
// window. The window is closed on every path, also when ctx is
// cancelled.
//
// done reports per unit whether the rewrite child reached it.
func (e *Env) window(ctx context.Context, p *Plan, batch []unit, opt Options, res *Result) (w Window, written uint64, done []bool, rewriteTime time.Duration, err error) {
	ds := p.Dataset.Name
	if err := e.ZFS.Sync(ctx, p.Pool); err != nil {
		return w, 0, nil, 0, err
	}
	// Busy member filesystems while the window is open: zpool export
	// fails instead of taking the window to another host.
	held, release := e.holdRoots(p, batch, res)
	defer release()
	e.Log.Debug("member roots held during the window", "dataset", ds, "held", held)
	// Opening ignores cancellation like closing: a `zfs set` killed by
	// SIGTERM may already have applied, and a window opened but not
	// known as open would stay open.
	octx, ocancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	j, err := e.ZFS.OpenWindow(octx, ds)
	killed := octx.Err() != nil
	ocancel()
	if err != nil {
		if j.Source == "" {
			return w, 0, nil, 0, fmt.Errorf("open window: %w", err) // before the zfs set
		}
		return w, 0, nil, 0, e.settleOpen(ctx, ds, j, err, killed)
	}
	w.Opened = e.Now()
	runWindowHook(p.Pool, ds)

	deadline := opt.Batch.MaxDuration() + watchdogGrace
	wctx, cancel := context.WithTimeout(ctx, deadline)
	written, done, watchdog := e.rewriteBatch(wctx, p, batch, opt, res)
	cancel()
	rewriteTime = e.Now().Sub(w.Opened)

	sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), closeSyncTimeout)
	syncErr := e.ZFS.Sync(sctx, p.Pool)
	scancel()
	// Its own context, created after the sync: closing must not lose
	// to a slow sync.
	cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer ccancel()
	kept, closeErr := e.ZFS.CloseWindow(cctx, ds, j)
	w.Closed = e.Now()
	defer e.afterWindow(ctx, p, res, closeErr)
	if kept != nil {
		// The next window journals the new value; the correction run
		// rewrites under it.
		e.Log.Warn(zfs.KeptMsg, "dataset", ds, "special_small_blocks", kept.Value, "source", kept.Source,
			"journal", j.String())
	}
	if closeErr != nil {
		msg := "CLOSING TIERING WINDOW FAILED: new writes go to the HDDs until `zfs-tierd recover` succeeds"
		if errors.Is(closeErr, zfs.ErrJournalNotRemoved) {
			msg = "CLOSING TIERING WINDOW FAILED: window closed, only its journal could not be removed (`zfs-tierd recover` removes it)"
		}
		e.Log.Error(msg, "dataset", ds, "err", closeErr)
		return w, written, done, rewriteTime, fmt.Errorf("%w: %w", ErrCloseWindow, closeErr)
	}
	if syncErr != nil {
		e.Log.Warn("zpool sync before closing the window failed", "err", syncErr)
	}
	if watchdog {
		return w, written, done, rewriteTime, ErrWatchdog
	}
	return w, written, done, rewriteTime, nil
}

// OpenUnknownMsg is the ERROR when the zfs set of a window was killed
// at its timeout and the window cannot be found open: the set may still
// apply (it waits for its sync task in the kernel, which a signal does
// not stop). The run aborts like a failed close, so recovery runs.
const OpenUnknownMsg = "OPENING TIERING WINDOW TIMED OUT: the window may still open; aborting so `zfs-tierd recover` closes it"

// settleOpen handles the failed zfs set of OpenWindow (journal j, error
// openErr; killed: by the timeout of the open). A set killed at its
// timeout may have applied: the journal is read
// back; a window this run opened is closed again at once and the error
// is an ordinary dataset error. If the journal cannot be read, shows
// another window, or the killed set left none (it may still apply), the
// error is ErrCloseWindow: the run aborts and recovery closes it.
func (e *Env) settleOpen(ctx context.Context, ds string, j zfs.Journal, openErr error, killed bool) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	v, src, err := e.ZFS.GetProp(rctx, ds, zfs.PropWindow)
	switch {
	case err != nil:
		e.Log.Error("OPENING TIERING WINDOW FAILED and its state cannot be read: aborting so `zfs-tierd recover` closes it",
			"dataset", ds, "err", openErr, "read_err", err)
		return fmt.Errorf("%w: open window: %w (window state unknown: %w)", ErrCloseWindow, openErr, err)
	case src == "local" && v == j.String():
		kept, cerr := e.ZFS.CloseWindow(rctx, ds, j)
		if kept != nil {
			e.Log.Warn(zfs.KeptMsg, "dataset", ds, "special_small_blocks", kept.Value, "source", kept.Source, "journal", j.String())
		}
		if cerr != nil {
			e.Log.Error("CLOSING TIERING WINDOW FAILED: new writes go to the HDDs until `zfs-tierd recover` succeeds",
				"dataset", ds, "err", cerr, "open_err", openErr)
			return fmt.Errorf("%w: %w", ErrCloseWindow, cerr)
		}
		e.Log.Warn("opening the tiering window failed after zfs set applied; closed it again", "dataset", ds, "err", openErr)
		return fmt.Errorf("open window: %w", openErr)
	case src == "local" || killed:
		e.Log.Error(OpenUnknownMsg, "dataset", ds, "err", openErr, "journal", v, "source", src)
		return fmt.Errorf("%w: open window: %w", ErrCloseWindow, openErr)
	}
	return fmt.Errorf("open window: %w", openErr)
}

// rewriteBatch rewrites the units of one batch in one child process
// (rewrite.Runner): whole files and ranges, each with the flags of its
// member (encrypted members drop -P). The child is killed at the
// watchdog deadline (ctx). done reports per unit whether the child
// reached it.
func (e *Env) rewriteBatch(ctx context.Context, p *Plan, batch []unit, opt Options, res *Result) (written uint64, done []bool, watchdog bool) {
	jobs := make([]job, len(batch))
	for i, u := range batch {
		jobs[i] = job{c: u.c, r: u.r, fl: opt.flags(p.Members[u.c.Member])}
	}
	outs, stop := e.runJobs(ctx, p, jobs, res)
	done = make([]bool, len(batch))
	var failed []failure
	gone := 0
	for i, u := range batch {
		o := outs[i]
		if !o.Done {
			continue // not reached: killed, or stopped after an I/O error
		}
		done[i] = true
		k := u.c.key()
		switch v, why := e.judge(p, u.c, o, res); {
		case v == verdictOK:
			written += u.bytes()
		case v == verdictChanged:
			if res.runSkip(p, k) {
				res.SkippedChanged++
			}
			res.mark(k, ActSkip, SkipChanged.Word())
			gone++
		case v == verdictOpen:
			if res.runSkip(p, k) {
				res.SkippedOpen++
			}
			res.mark(k, ActSkip, SkipOpen.Word())
		case v == verdictRefused && !res.failed[k]:
			if !res.skipped[k] {
				res.refuse(p, u.c, why)
			}
		default: // failed, I/O error, refused after another range failed
			res.moveFailed(u)
			failed = append(failed, failure{u.c.shown(), o.Err()})
		}
	}
	if gone > 0 {
		e.Log.Debug("skip: changed or deleted while the batch ran", "files", gone)
	}
	if len(failed) > 0 {
		res.Failed++
		e.Log.Warn("zfs rewrite failed", failAttrs(p, failed)...)
	}
	if stop {
		return written, done, ctx.Err() == context.DeadlineExceeded
	}
	return written, done, false
}

// job is one rewrite: a whole file (r nil) or a range of it.
type job struct {
	c  *Candidate
	r  *zfs.Range
	fl rewrite.Flags
}

// failure is a failed rewrite for the log.
type failure struct {
	path string
	err  error
}

// failAttrs describes failed rewrites without listing all of them.
func failAttrs(p *Plan, fs []failure) []any {
	first := make([]string, 0, 3)
	for _, f := range fs[:min(len(fs), 3)] {
		first = append(first, fmt.Sprintf("%s: %v", f.path, f.err))
	}
	return []any{"dataset", p.Dataset.Name, "files", len(fs), "first", first}
}

// rewriteRequest builds the child's request for jobs.
func rewriteRequest(p *Plan, jobs []job) rewrite.Request {
	req := rewrite.Request{Pool: p.Pool}
	idx := map[int]int{}
	for _, j := range jobs {
		m := j.c.Member
		mi, ok := idx[m]
		if !ok {
			mi = len(req.Members)
			idx[m] = mi
			var dev uint64
			if t := p.Members[m].Tree; t != nil {
				dev = t.Dev
			}
			req.Members = append(req.Members, rewrite.Member{Path: p.Members[m].Mountpoint, Dev: dev})
		}
		f := rewrite.File{Member: mi, Rel: j.c.rel(), Ino: j.c.Ino, Flags: j.fl.Bits()}
		if j.r != nil {
			f.Off, f.Len = j.r.Offset, j.r.Length
		}
		req.Files = append(req.Files, f)
	}
	return req
}

// rewriter returns the Rewriter of e.
func (e *Env) rewriter() Rewriter {
	if e.Rewriter != nil {
		return e.Rewriter
	}
	return defaultRewriter(e)
}

// logKilled logs an ERROR if err says that zdb or the rewrite child was
// SIGKILLed by someone other than zfs-tierd – with the sizing hint and
// the MemoryMax fix unless the cgroup shows no OOM kill
// (zfs.KilledError.OOM) – and reports whether it did.
func (e *Env) logKilled(err error, attrs ...any) bool {
	msg, ka, ok := zfs.Killed(err)
	if ok {
		e.Log.Error(msg, append(attrs, ka...)...)
	}
	return ok
}

// defaultRewriter runs the ioctls in a child process; a variable for the
// unit tests (no ZFS there).
var defaultRewriter = func(*Env) Rewriter { return rewrite.Runner{} }

// runJobs rewrites jobs in one child process and returns one outcome per
// job. stop is true if the batch must end: ctx ended (watchdog,
// cancellation; the child was killed), the child hung in the kernel or
// died, or a rewrite hit an I/O error or found the pool full
// (res.poolStop is set). Files the child did not reach have
// Done false; after the child died, the file it was working on fails
// (Outcome.Lost) and res.ChildFailed counts it.
func (e *Env) runJobs(ctx context.Context, p *Plan, jobs []job, res *Result) (outs []rewrite.Outcome, stop bool) {
	outs, err := e.rewriter().Run(ctx, rewriteRequest(p, jobs))
	switch {
	case err == nil:
	case errors.Is(err, rewrite.ErrHung):
		e.Log.Error("zfs rewrite does not exit even after SIGKILL (hung in the kernel?)", "dataset", p.Dataset.Name, "files", len(jobs))
		stop = true
	case isKilled(err):
		// Killed from outside, also if the run is stopping now: below.
		stop = e.childDied(p, err, outs, res)
	case (errors.Is(err, rewrite.ErrKilled) || ctx.Err() != nil) && Interrupted(ctx):
		// SIGTERM/SIGINT: a deliberate stop, not a failure; the
		// file in flight is neither moved nor failed.
		e.Log.Info("zfs rewrite stopped: run interrupted", "reason", context.Cause(ctx), "dataset", p.Dataset.Name, "files", len(jobs))
		stop = true
	case errors.Is(err, rewrite.ErrKilled) || ctx.Err() != nil:
		e.Log.Error("zfs rewrite stopped", "reason", context.Cause(ctx), "dataset", p.Dataset.Name, "files", len(jobs))
		stop = true
	default:
		stop = e.childDied(p, err, outs, res)
	}
	for i, o := range outs {
		if !o.Done || res.poolStop != nil {
			continue
		}
		ps := poolStopOf(p.Pool, o)
		if ps == nil {
			continue
		}
		where := jobs[i].c.shown()
		if o.Errno == 0 {
			where += ": rewrite without -P"
		}
		ps.Err = fmt.Errorf("%s: %w", where, ps.Err)
		msg := "zfs rewrite hit an I/O error, no more work on this pool tonight"
		if ps.Reason == ReasonNoSpace {
			msg = "the pool is full (zfs rewrite: no space left on device), no more work on this pool tonight"
		}
		e.Log.Error(msg, "dataset", p.Dataset.Name, "err", ps.Err)
		res.poolStop = ps
		stop = true
	}
	return outs, stop
}

// childDied handles a rewrite child that died on its own: killed from
// outside (OOM killer, MemoryMax, kill -9) or crashed. The file it was
// working on – the first without an outcome, it rewrites them in order –
// fails with that cause; the others were not touched. It returns true: the
// batch stops.
func (e *Env) childDied(p *Plan, err error, outs []rewrite.Outcome, res *Result) bool {
	if !e.logKilled(err, "dataset", p.Dataset.Name) {
		e.Log.Error("zfs rewrite child failed", "dataset", p.Dataset.Name, "err", err)
	}
	res.ChildFailed++
	for i := range outs {
		if !outs[i].Done {
			outs[i] = rewrite.Outcome{I: i, Done: true, Lost: childLost(err)}
			break
		}
	}
	return true
}

// ReasonNoSpace is the PoolStopError reason of a rewrite that failed
// with ENOSPC: the HDDs filled up during the run (foreign writes); every
// further window would only fail again and divert foreign writes to the
// full HDDs.
const ReasonNoSpace = "no space left"

// poolStopOf returns the stop of the pool for an outcome that failed
// with EIO or ENOSPC (also on the rewrite again without -P), nil for
// others. Err is the errno.
func poolStopOf(pool string, o rewrite.Outcome) *PoolStopError {
	for _, errno := range []syscall.Errno{o.Errno, o.AgainErrno} {
		switch errno {
		case syscall.EIO:
			return &PoolStopError{Pool: pool, Reason: "I/O error", Failed: true, Err: errno}
		case syscall.ENOSPC:
			return &PoolStopError{Pool: pool, Reason: ReasonNoSpace, Failed: true, Err: errno}
		}
	}
	return nil
}

// childLost is the failure of the file a rewrite child was working on
// when it died with err: "rewrite child killed by SIGKILL …" without the
// sizing hint (logged once with the child's ERROR).
func childLost(err error) error {
	var ke *zfs.KilledError
	if errors.As(err, &ke) {
		return fmt.Errorf("not finished: %s", ke.Error())
	}
	return fmt.Errorf("not finished: the rewrite child failed")
}

// isKilled reports whether err says a tool was SIGKILLed from outside
// (zfs.KilledError): an ERROR also when the run is stopping (systemd's
// OOMPolicy=stop sends SIGTERM right after an OOM kill).
func isKilled(err error) bool {
	var ke *zfs.KilledError
	return errors.As(err, &ke)
}

// Interrupted reports whether ctx ended because the run was stopped
// (SIGTERM, SIGINT, the daemon's stop), not by a timeout of its own
// (the watchdog).
func Interrupted(ctx context.Context) bool {
	return ctx.Err() != nil && !errors.Is(context.Cause(ctx), context.DeadlineExceeded)
}

// RedoFailedMsg is the ERROR when the rewrite without -P after a race
// failed (OpenZFS #19368).
const RedoFailedMsg = "zfs rewrite without -P failed for a file changed during zfs rewrite -P: " +
	"an incremental zfs send may miss its change until it is written again; counted as failed"

// verdict sorts the outcome of a rewrite.
type verdict int

const (
	verdictOK      verdict = iota
	verdictChanged         // gone or replaced since the plan: skipped as changed
	verdictOpen            // a running program (ETXTBSY): skipped as open
	verdictRefused         // can never be rewritten: skipped with a reason
	verdictFailed
)

// judge sorts the outcome o of a rewrite of c: a file that vanished or
// changed since the plan (deleted, renamed, replaced, a directory on its
// path swapped for a symlink or a mount) is skipped as changed and comes
// back next night; a running program (ETXTBSY) is skipped as open; a
// file zfs rewrite can never process (EDQUOT, EPERM, EACCES, EROFS:
// refusal) is skipped with that reason; the others failed
// (an I/O error too, runJobs stops the pool).
// Only real failures count as a failed call (exit code 1): a
// churning writer must not make hundreds of vanished files fail the run.
// A file changed during a rewrite with -P was rewritten again without
// -P: noted for the INFO at the end of the dataset.
func (e *Env) judge(p *Plan, c *Candidate, o rewrite.Outcome, res *Result) (verdict, Reason) {
	if o.Raced {
		if o.AgainErrno == 0 {
			if res.unphysical == nil {
				res.unphysical = map[key]string{}
			}
			res.unphysical[c.key()] = c.shown()
		} else if o.Errno == 0 && o.Lost == nil {
			// The file is on the HDDs with its old birth time: a failure
			// (exit 1), not a moved file: an incremental send would miss
			// the change.
			e.Log.Error(RedoFailedMsg, "dataset", p.Dataset.Name, "path", c.shown(), "err", o.AgainErrno.Error())
			return verdictFailed, ""
		}
		e.Log.Debug("changed during zfs rewrite -P, rewritten without -P", "path", c.shown())
	}
	switch {
	case o.Lost != nil:
		// The child died during this file: failed, whatever the
		// file looks like now.
		return verdictFailed, ""
	case o.Errno == 0:
		return verdictOK, ""
	case o.Mismatch:
		e.Log.Debug("skip: not the planned file anymore", "path", c.shown(), "step", o.Op)
		return verdictChanged, ""
	case o.Errno == syscall.EIO || o.Errno == syscall.ENOSPC:
		return verdictFailed, ""
	case o.Op == rewrite.OpOpen && (o.Errno == syscall.ELOOP || o.Errno == syscall.EXDEV):
		// RESOLVE_NO_SYMLINKS, RESOLVE_NO_XDEV: a directory on the path
		// became a symlink or a mountpoint since the plan.
		e.Log.Warn("file skipped: its path now leads through a symlink or another filesystem (a directory was replaced since the plan)",
			"dataset", p.Dataset.Name, "path", c.shown(), "err", o.Errno.Error())
		return verdictChanged, ""
	case o.Op == rewrite.OpOpen && (o.Errno == syscall.ENOENT || o.Errno == syscall.ENOTDIR):
		return verdictChanged, ""
	case o.Op == rewrite.OpOpen && o.Errno == syscall.EAGAIN:
		// Another holder's lease (an NFSv4 delegation, Samba with kernel
		// oplocks) was not given back within seconds: in use, next night.
		e.Log.Debug("skip: another lease holder did not let go of the file", "path", c.shown())
		return verdictChanged, ""
	}
	if o.Errno == syscall.ETXTBSY {
		// A running program: the lease probe cannot see it (it denies
		// writes, it does not write), the kernel refuses the open.
		e.Log.Debug("skip: running program", "path", c.shown())
		return verdictOpen, ""
	}
	if why := refusal(o.Errno); why != "" {
		return verdictRefused, why
	}
	if p.vanished(c) {
		return verdictChanged, ""
	}
	return verdictFailed, ""
}

// vanished reports whether the file of c is gone from its path or
// changed since the plan.
func (p *Plan) vanished(c *Candidate) bool {
	ctime, _, ok := p.stat(c)
	return !ok || !ctime.Equal(c.Ctime())
}

// moveFailed records a failed rewrite of u.
func (r *Result) moveFailed(u unit) {
	k := u.c.key()
	if !r.failed[k] {
		r.failed[k] = true
		r.MoveFailed.Files++
	}
	r.MoveFailed.Bytes += u.bytes()
	r.mark(k, ActFailed, "")
}

// UnphysicalMsg is the INFO about files that changed while zfs rewrite
// -P ran and were rewritten again without -P (OpenZFS #19368,
// rewrite/physical.go): the after-check (a read of the EOF
// block, then ctime, mtime and size by fstat on the rewrite's own fd)
// saw a change. The range is rewritten again after a txg sync without
// -P: its blocks get a new logical birth time and the next incremental
// send includes them.
const UnphysicalMsg = "files changed during zfs rewrite -P were rewritten without -P so incremental sends include the change"

// finish counts the skipped files and completes the file list: each file
// appears once, with its final action. A correction beats a skip (of the
// plan or of a planned move); a file skipped twice keeps the first reason.
func (e *Env) finish(p *Plan, res *Result) {
	for _, why := range []Reason{SkipQuota, SkipPermission, SkipAccess, SkipReadOnly} {
		if files := res.refused[why]; len(files) > 0 {
			slices.Sort(files)
			e.Log.Warn(refusedMsgs[why], "dataset", p.Dataset.Name, "reason", string(why), "files", len(files),
				"first", files[:min(len(files), 3)])
		}
	}
	if len(res.unphysical) > 0 {
		names := slices.Sorted(maps.Values(res.unphysical))
		e.Log.Info(UnphysicalMsg, "dataset", p.Dataset.Name, "files", len(names), "first", names[:min(len(names), 3)])
		res.unphysical = nil
	}
	res.Skipped = p.Selection.SkippedCount() + len(res.skipped)
	res.Moved.Files = 0
	for k := range res.reached {
		if !res.failed[k] && !res.skipped[k] {
			res.Moved.Files++
		}
	}
	for k, ok := range res.corrected {
		if ok && (p.Selection.skippedKeys[k] || res.skipped[k]) {
			res.Skipped--
		}
	}
	if !e.RecordFiles {
		return
	}
	for _, o := range res.corrections {
		i, planned := res.idx[o.key]
		switch {
		case o.Action != ActSkip && planned:
			res.Files[i] = o
		case o.Action == ActSkip && (planned || p.Selection.skippedKeys[o.key]):
		default:
			res.Files = append(res.Files, o)
		}
	}
	res.corrections = nil
	for _, o := range p.Selection.SkippedFiles {
		if _, attempted := res.corrected[o.key]; !attempted {
			res.Files = append(res.Files, o)
		}
	}
}

// recordCorrect records the outcome of a correction; why "" keeps the
// reason of the candidate.
func (e *Env) recordCorrect(res *Result, c *Candidate, a Action, why string) {
	if !e.RecordFiles {
		return
	}
	o := correctOutcome(c, a)
	if why != "" || a == ActFailed {
		o.Reason = why
	}
	res.corrections = append(res.corrections, o)
}

// sendPoll is how often the mover looks again for a running zfs send
// (waitSends). A variable for tests.
var sendPoll = 10 * time.Second

// SendWaitMsg is the INFO while the mover waits for a zfs send.
const SendWaitMsg = "a zfs send with properties of the dataset is running: waiting for it before opening a tiering window " +
	"(the stream would carry special_small_blocks=0 and the window journal)"

// SendUnverifiedMsg is the WARN when the binary of a process with the
// command line of a zfs send cannot be read: it is waited for like a send.
const SendUnverifiedMsg = "cannot tell whether a process is a zfs send (its /proc/PID/exe is not readable): waiting for it as for a zfs send"

// SendUnverifiedFix is the suggestion for SendUnverifiedMsg.
const SendUnverifiedFix = scan.SendBlindFix

// waitSends waits until no running `zfs send` carries the properties of
// dataset (scan.Send.Carries), polling every sendPoll, at
// most until deadline. It returns false if the deadline passed or ctx
// ended first. Sends by tools that use libzfs or the ioctl directly are
// not seen; a send started while a window is open neither (windows last
// seconds).
func (e *Env) waitSends(ctx context.Context, dataset string, deadline time.Time) bool {
	exe, err := scan.ExeOf(cmp.Or(e.SendExe, zfs.Resolve("zfs")))
	if err != nil {
		e.Log.Warn("cannot look for running zfs send processes", "err", err)
		return true
	}
	logged := false
	for {
		ss, err := scan.Sends(e.ProcRoot, exe)
		if err != nil {
			e.Log.Warn("cannot look for running zfs send processes", "err", err)
			return true
		}
		var hit *scan.Send
		for i := range ss {
			if ss[i].Carries(dataset) {
				hit = &ss[i]
				break
			}
		}
		if hit == nil {
			if logged {
				e.Log.Info("zfs send finished, tiering windows open again", "dataset", dataset)
			}
			return true
		}
		if !logged {
			attrs := []any{"dataset", dataset, "pid", hit.PID, "command", "zfs send " + strings.Join(hit.Args, " "),
				"until", deadline.Format(logx.Minute)}
			if hit.Unverified {
				e.Log.Warn(SendUnverifiedMsg, append(attrs, "fix", SendUnverifiedFix)...)
			} else {
				e.Log.Info(SendWaitMsg, attrs...)
			}
			logged = true
		}
		rest := deadline.Sub(e.Now())
		if rest <= 0 {
			e.Log.Warn("zfs send still running at the end of the schedule window: nothing more moved tonight", "dataset", dataset, "pid", hit.PID)
			return false
		}
		if err := e.Sleep(ctx, min(sendPoll, rest)); err != nil {
			return false
		}
	}
}
