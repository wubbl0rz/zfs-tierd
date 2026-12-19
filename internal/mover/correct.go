package mover

import (
	"context"
	"log/slog"
	"path"
	"slices"
	"sort"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// correctBudget bounds the correction run of one dataset: no rewrite
// starts after it. Files that belong on the SSD are found
// again next night; the blocks other files got on the HDDs tonight stay
// there. A variable for tests.
var correctBudget = 30 * time.Minute

// ToSSDFullMsg: move --to ssd found the special class above its data
// limit when it started: its rewrites would land on the HDDs.
const ToSSDFullMsg = "SSD above its data limit: nothing moved to the SSD"

// CorrectionCutMsg, ToSSDCutMsg: the special class reached its data
// limit during the correction run or move --to ssd; the rest would land
// on the HDDs.
const (
	CorrectionCutMsg = "SSD reached its data limit: correction run stopped"
	ToSSDCutMsg      = "SSD reached its data limit: move to the SSD stopped"
)

// roomOf is what sp takes before it reaches its data limit.
func roomOf(sp Special) uint64 {
	if sp.Alloc >= sp.DataLimit() {
		return 0
	}
	return sp.DataLimit() - sp.Alloc
}

// correctRate (bytes per second) bounds a rewrite call of the correction
// run and of move --to ssd: correctTimeout plus one second per
// correctRate bytes. A big pinned file (a directory pinned after the
// fact) would otherwise be killed at correctTimeout every night and end
// the correction run.
const correctRate = 16 << 20

// progressEvery is the least time between two progress reports of a
// move to the SSD (one per file otherwise).
const progressEvery = 200 * time.Millisecond

// chunkRanges splits ranges into pieces of at most chunk bytes, aligned
// to chunk boundaries (like splitUnits).
func chunkRanges(rs []zfs.Range, chunk uint64) []zfs.Range {
	var out []zfs.Range
	for _, r := range rs {
		for off := r.Offset; off < r.Offset+r.Length; {
			n := min(chunk-(off%chunk), r.Offset+r.Length-off)
			out = append(out, zfs.Range{Offset: off, Length: n})
			off += n
		}
	}
	return out
}

// keepReason says why a file belongs on the SSD by its rules: pinned, or
// younger than min_age (by its age, scan.File.Age; an age in the future
// is not young); "" if the mover may move it (the size rules only keep
// the mover away). fold: Member.Fold.
func keepReason(r config.Rules, fold bool, paths []string, f *scan.File, now time.Time) Reason {
	age, _ := f.Age()
	switch {
	case matchAny(r.Pinned, fold, paths):
		return SkipPinned
	case r.MinAge > 0 && !age.After(now.Add(FutureSlack)) && now.Sub(age) < time.Duration(r.MinAge):
		return SkipYoung
	}
	return ""
}

// patternPaths returns the paths of a file of member m as the rule
// patterns see them (Input.patternPaths).
func (m *Member) patternPaths(paths []string) []string {
	if !m.Below || m.Base == "" {
		return paths
	}
	ps := make([]string, len(paths))
	for i, p := range paths {
		ps[i] = path.Join(m.Base, p)
	}
	return ps
}

// nightRun is tonight's window state of a dataset for the correction
// run: blocks on the HDDs born after Txg were written during
// or after the windows, unless the mover itself rewrote the file
// (Moved). After a crash it comes from the night state file.
type nightRun struct {
	// Txg is the last committed txg before the first window opened.
	Txg uint64
	// Since is when the first window opened: files with an older ctime
	// were not written since (ctime filter of the candidates).
	Since time.Time
	// Moved holds the files the mover rewrote onto the HDDs tonight:
	// never pulled back.
	Moved map[key]bool
}

// correctionCandidates lists the files of the correction run:
//   - the planned corrections (pinned files, by rules.pinned or a pin,
//     that had blocks on the HDDs in the inventory); a file changed since the plan is read again
//     with zdb (Recheck);
//   - if a window was opened (nr set): every file of every member (each
//     scanned again, unless the scan of a correction-only pass is fresh)
//     whose ctime is not before the first window opened (less
//     ctimeTolerance) and that the mover did not move. Its current ctime
//     may lie after the windows: a file written in a window and again
//     afterwards (a database written all the time) must be found too.
//     Its placement is read with zdb.
//
// Files moved tonight, empty files, unparseable objects and
// the members in skip (zfs rewrite has no effect there) are left out.
func (e *Env) correctionCandidates(p *Plan, nr *nightRun, skip map[int]bool, res *Result) []Candidate {
	var todo []Candidate
	planned := map[key]bool{}
	for _, c := range p.Selection.Correct {
		planned[c.key()] = true
		if skip[c.Member] {
			continue
		}
		ctime, size, ok := p.stat(&c)
		if !ok {
			e.recordCorrect(res, &c, ActSkip, WhyGone)
			continue
		}
		if !ctime.Equal(c.Ctime()) && c.Why == WhyToSSD {
			// move --to ssd: changed since the plan, its HDD ranges
			// are stale (moved by the next move).
			if res.runSkip(p, c.key(), SkipChanged.Word()) {
				res.SkippedChanged++
			}
			e.recordCorrect(res, &c, ActSkip, SkipChanged.Word())
			continue
		}
		if !ctime.Equal(c.Ctime()) {
			c.Recheck = true
		}
		if c.Recheck {
			c.Size = size
		}
		todo = append(todo, c)
	}
	if nr == nil {
		return todo
	}
	since := nr.Since.Add(-ctimeTolerance)
	now := e.Now()
	future := now.Add(FutureSlack)
	for i, m := range p.Members {
		if skip[i] {
			continue
		}
		tree := m.Tree
		if !p.rescanned {
			var err error
			// Only files changed since the windows are candidates: the
			// rest is not held (the plan's tree is).
			tree, err = scan.WalkChanged(m.Mountpoint, since)
			if err != nil {
				e.Log.Error("correction run: directory scan failed", "member", m.Name, "err", err)
				continue
			}
			if tree.Dev != m.Tree.Dev {
				e.Log.Error("correction run: mountpoint now shows another filesystem: member skipped", "member", m.Name)
				continue
			}
			// The plan reported the paths it could not read already.
			var fresh []scan.Unreadable
			for _, u := range tree.Unreadable {
				if !slices.ContainsFunc(m.Tree.Unreadable, func(o scan.Unreadable) bool { return o.Rel == u.Rel }) {
					fresh = append(fresh, u)
				}
			}
			for _, msg := range UnreadableReport(p.Dataset.Name, p.Pool, m, fresh) {
				msg.Msg = "correction run: " + msg.Msg
				e.logMsg(context.Background(), msg)
			}
		}
		pin := pinCover(p.keep, p.Dataset.Name, m.Name, tree)
		in := Input{Member: i, Tree: tree}
		if i > 0 {
			in.Show = m.Show
		}
		for pos, f := range tree.All() {
			ino := f.Ino
			k := key{i, ino}
			// Empty files have no blocks to rewrite; unparseable ones
			// are never touched; zfs rewrite can't write
			// immutable or append-only files or files at their quota.
			// A ctime in the future says nothing about the windows: such
			// a file would be read with zdb every night.
			if nr.Moved[k] || planned[k] || f.Size == 0 || m.Unparseable[ino] || f.Ctime.Before(since) ||
				f.Ctime.After(future) || f.Immutable || f.AppendOnly || m.overQuota(f) {
				continue
			}
			c := in.candidate(f, pos, nil)
			c.Bytes = uint64(f.Size)
			c.Why = keepReason(p.Dataset.Rules, m.Fold, m.patternPaths(f.Paths), f, now)
			if pin != nil && pin[pos] >= 0 {
				c.Why = SkipPinned
			}
			c.Recheck = true
			todo = append(todo, c)
		}
	}
	return todo
}

// recheckMsg is logged when the correction run cannot read the files
// to recheck.
const recheckMsg = "correction run: inventory failed, changed files are not corrected now"

// noEffectSkipMsg: the correction run leaves out a member where zfs
// rewrite has no effect.
const noEffectSkipMsg = "correction run: zfs rewrite has no effect: member skipped"

// recheckFiles returns the candidates with Recheck per member: their
// placement is read again with zdb (readBack).
func recheckFiles(todo []Candidate) map[int][]*Candidate {
	byMember := map[int][]*Candidate{}
	for i := range todo {
		if c := &todo[i]; c.Recheck {
			byMember[c.Member] = append(byMember[c.Member], c)
		}
	}
	return byMember
}

// recheckCuts returns the layout cuts of the readBack of the correction
// run: a member with files to recheck gets the night start txg as a cut
// too (window blocks), the others their shared cuts only.
func (e *Env) recheckCuts(p *Plan, nr *nightRun, byMember map[int][]*Candidate) func(m int) []uint64 {
	return func(m int) []uint64 {
		cuts := p.Members[m].Shared.cuts()
		if _, ok := byMember[m]; ok && nr != nil && nr.Txg > 0 {
			cuts = append(slices.Clone(cuts), nr.Txg)
			slices.Sort(cuts)
		}
		return cuts
	}
}

// recheck sets the ranges of the candidates with Recheck (byMember) from
// their placement read again (now, readBack; correctRanges). Candidates
// without such ranges and files that are gone or became unparseable are
// dropped. ok is false if the inventory failed for a member (those files
// wait for the next correction run).
func (e *Env) recheck(p *Plan, nr *nightRun, todo []Candidate, byMember map[int][]*Candidate, now map[int]map[uint64]zfs.FileMap) (out []Candidate, ok bool) {
	ok = true
	if len(byMember) == 0 {
		return todo, ok
	}
	var nightTxg uint64
	if nr != nil {
		nightTxg = nr.Txg
	}
	for m := range byMember {
		if _, done := now[m]; !done {
			ok = false
		}
	}
	out = todo[:0]
	for _, c := range todo {
		if !c.Recheck {
			out = append(out, c)
			continue
		}
		fm, found := now[c.Member][c.Ino]
		if !found {
			e.Log.Debug("correction run: gone or unparseable, skipped", "path", p.Abs(&c))
			continue
		}
		ranges := correctRanges(fm.Extents, c.Size, c.Why == SkipPinned, nightTxg, p.Members[c.Member].Shared)
		if len(ranges) == 0 {
			continue
		}
		// Always by ranges, also more than MaxRanges (one call of the
		// child with a job per range): a whole-file rewrite would bring
		// pre-night HDD blocks and blocks shared with a snapshot or a
		// clone origin to the SSD.
		c.Ranges, c.Bytes = ranges, rangeBytes(ranges)
		out = append(out, c)
	}
	return out, ok
}

// correctRanges returns the ranges of a file of size bytes to bring
// back to the SSD (blocks shared with a clone origin or a
// snapshot never, sh):
//   - pinned: every block on the HDDs;
//   - any other file: only its window blocks (windowBlocks).
//
// Ranges are clamped to the file (a block at or beyond the end was
// written before the file shrank: nothing to rewrite there).
func correctRanges(ext []zfs.Extent, size int64, pinned bool, nightTxg uint64, sh *Shared) []zfs.Range {
	var pick []zfs.Extent
	if pinned {
		for _, x := range ext {
			if x.Class == zfs.ClassHDD && sh.why(x.Birth) == "" {
				pick = append(pick, x)
			}
		}
	} else {
		pick = windowBlocks(ext, nightTxg, sh)
	}
	var out []zfs.Range
	for _, x := range pick {
		if size <= 0 || x.Offset >= uint64(size) {
			continue
		}
		n := min(x.Length, uint64(size)-x.Offset)
		out = append(out, zfs.Range{Offset: x.Offset, Length: n})
	}
	return out
}

// windowBlocks returns the blocks of a file that the mover did not move
// to bring back to the SSD: "window blocks follow the rest of the
// file". Window blocks are blocks on the HDDs
// born after the night start txg (nightTxg; 0: no window tonight,
// nothing). By the bytes born at or before it:
//   - mostly on the HDDs (more HDD than SSD bytes) – a big old file
//     appended to, chmod-ed or renamed during a window: its window
//     blocks stay on the HDDs, where the mover would put them anyway;
//   - a new file (nothing before the night) or mostly on the SSD: its
//     window blocks come back.
//
// Blocks on the HDDs born before the night always stay (no 50 GB
// pull-back after an append or a mv).
func windowBlocks(ext []zfs.Extent, nightTxg uint64, sh *Shared) []zfs.Extent {
	if nightTxg == 0 {
		return nil
	}
	var preHDD, preSSD uint64
	var win []zfs.Extent
	for _, x := range ext {
		switch {
		case x.Birth <= nightTxg && x.Class == zfs.ClassHDD:
			preHDD += x.Length
		case x.Birth <= nightTxg && x.Class == zfs.ClassSSD:
			preSSD += x.Length
		case x.Class == zfs.ClassHDD && sh.why(x.Birth) == "":
			win = append(win, x)
		}
	}
	if preHDD > preSSD {
		return nil
	}
	return win
}

// correct brings blocks back to the SSD that belong there, no
// window needed: the rule already says SSD. The candidates
// (correctionCandidates) are pinned/young files with blocks on the HDDs,
// and every file changed since the first window of the run opened that
// the run did not move. Files that only tonight can show what they got
// in the windows come first, the files that belong on the SSD by their
// rules (found again next night) last; no rewrite starts after
// correctBudget. Files open for writing are corrected too (zfs rewrite
// is safe against concurrent writers), running programs not
// (ETXTBSY). Files changed since the inventory or open for writing are
// rewritten without -P: with -P a concurrent append can drop out of
// incremental streams (OpenZFS #19368); the others with -P, guarded like
// the moves (rewriteP: changed during the call → again without -P).
// An error is a pool stop
// (Options.Health after the zdb calls). Members whose mountpoint shows
// another filesystem now are left alone.
//
// ne holds the members where zfs rewrite has no effect (left out) and
// the no-effect check of Move's last batch: its files are read back with
// the same zdb run as the files to recheck (one whole-pool run instead
// of two), and members it finds dead are left out as well.
//
// finished is false if the correction run did not get through: stopped
// at its budget, interrupted, or a zdb call failed. The night state then
// stays and the next start corrects again.
func (e *Env) correct(ctx context.Context, p *Plan, opt Options, nr *nightRun, ne *noEffect, res *Result) (finished bool, err error) {
	start := e.Now()
	skip := map[int]bool{}
	var last *noEffectCheck
	if ne != nil {
		for m := range ne.dead {
			skip[m] = true
			e.Log.Warn(noEffectSkipMsg, "member", p.Members[m].Name)
		}
		last = ne.last
	}
	for i, m := range p.Members {
		if skip[i] {
			continue
		}
		if res.lost[i] {
			skip[i] = true
			continue
		}
		if err := e.CheckMount(m.Name, m.Mountpoint); err != nil {
			skip[i] = true
			res.loseMember(i)
			e.Log.Warn("correction run: member skipped", "dataset", p.Dataset.Name, "member", m.Name, "reason", err.Error())
		}
	}
	todo := e.correctionCandidates(p, nr, skip, res)
	// Above the data limit of the special class every rewrite lands on
	// the HDDs again: the run would repeat itself every night.
	// Skipped, the night counts as corrected.
	var sp Special
	if len(todo) > 0 {
		var full bool
		if sp, full = e.specialFull(ctx, p); full {
			msg := CorrectionFullMsg
			if opt.ToSSD {
				msg = ToSSDFullMsg
			}
			e.Log.Warn(msg, append([]any{"dataset", p.Dataset.Name, "files", len(todo)}, sp.Attrs()...)...)
			res.CorrectionSkipped = true
			todo = nil
		}
	}
	// One zdb run for the files to recheck and the no-effect check of
	// the last batch.
	byMember := recheckFiles(todo)
	files := map[int][]*Candidate{}
	var msgs []string
	if len(byMember) > 0 {
		msgs = append(msgs, recheckMsg)
		for m, cs := range byMember {
			files[m] = cs
		}
	}
	if last != nil {
		msgs = append(msgs, noEffectMsg)
		for m, cs := range last.files {
			files[m] = append(files[m], cs...)
		}
	}
	var now map[int]map[uint64]zfs.FileMap
	if len(files) > 0 {
		now = e.readBack(ctx, p, files, e.recheckCuts(p, nr, byMember), msgs...)
	}
	if last != nil {
		dead := e.judgeNoEffect(p, last, now, res)
		if len(dead) > 0 {
			for m := range dead {
				e.Log.Warn(noEffectSkipMsg, "member", p.Members[m].Name)
			}
			todo = slices.DeleteFunc(todo, func(c Candidate) bool { return dead[c.Member] })
			for m := range dead {
				delete(byMember, m)
			}
		}
	}
	todo, zdbOK := e.recheck(p, nr, todo, byMember, now)
	if len(files) > 0 && ctx.Err() == nil && opt.Health != nil {
		if err := opt.Health(ctx); err != nil {
			return false, err
		}
	}
	if len(todo) == 0 {
		return zdbOK && ctx.Err() == nil, nil
	}
	sort.SliceStable(todo, func(i, j int) bool { return todo[i].Why == "" && todo[j].Why != "" })
	// A move to the SSD reports its progress like the batches of a move
	// to the HDDs, at most every progressEvery.
	var shown time.Time
	progress := func() {
		if !opt.ToSSD || opt.Progress == nil || e.Now().Sub(shown) < progressEvery {
			return
		}
		shown = e.Now()
		opt.Progress(Progress{Done: res.Corrected.Bytes, Total: Bytes(p.Selection.Correct)})
	}
	want := map[key]bool{}
	for _, c := range todo {
		want[c.key()] = true
	}
	open, err := e.openProbe()(p, want)
	if err != nil {
		lvl := slog.LevelWarn
		if scan.IsBlind(err) {
			lvl = slog.LevelError // blind: writers may go unseen
		}
		e.Log.Log(ctx, lvl, "correction run: cannot check open files, skipped", "err", err)
		if scan.IsBlind(err) {
			res.Blind++
		}
		return false, nil
	}
	// The rewrites fill the SSD: once it reaches its data limit the
	// rest would land on the HDDs. room is what was free at the last
	// read, added what was rewritten since.
	room, added := roomOf(sp), uint64(0)
	for i := range todo {
		c := &todo[i]
		if ctx.Err() != nil {
			return false, nil
		}
		if sp.Size > 0 && added+c.Bytes > room {
			if err := e.ZFS.Sync(ctx, p.Pool); err != nil && ctx.Err() != nil {
				return false, nil
			}
			// A failed read (logged) ends the tracking.
			now, full := e.specialFull(ctx, p)
			sp, room, added = now, roomOf(now), 0
			if full {
				rest := todo[i:]
				msg := CorrectionCutMsg
				if opt.ToSSD {
					msg = ToSSDCutMsg
				}
				e.Log.Warn(msg, append([]any{"dataset", p.Dataset.Name, "files_left", len(rest),
					"bytes_left", ui.Bytes(Bytes(rest))}, now.Attrs()...)...)
				res.CorrectionCut = len(rest)
				return zdbOK, nil
			}
		}
		if opt.ToSSD && !e.Now().Before(opt.Deadline) {
			e.Log.Warn("move stopped at its deadline", "dataset", p.Dataset.Name, "files_left", len(todo[i:]))
			return false, nil
		}
		if !opt.ToSSD && e.Now().Sub(start) > correctBudget {
			rest := todo[i:]
			e.Log.Warn("correction run hit its time budget: rest at the next start",
				"dataset", p.Dataset.Name, "budget", correctBudget, "files_left", len(rest), "bytes_left", ui.Bytes(Bytes(rest)))
			return false, nil
		}
		// A running program the probe missed (started since): the
		// rewrite fails with ETXTBSY (verdictOpen).
		if _, _, ok := p.stat(c); !ok {
			e.recordCorrect(res, c, ActSkip, WhyGone)
			continue
		}
		fl := opt.flags(p.Members[c.Member])
		if c.Recheck || open[c.key()] {
			fl.Physical = false
		}
		// Chunks like the moves; a big file gets more time.
		ranges := chunkRanges(c.Ranges, blockChunk(maxChunk, c.Blksize))
		timeout := correctTimeout + time.Duration(c.Bytes/correctRate)*time.Second
		if ranges == nil {
			ranges = []zfs.Range{{}}
		}
		jobs := make([]job, len(ranges))
		for j := range ranges {
			jobs[j] = job{c: c, fl: fl}
			if ranges[j].Length > 0 {
				jobs[j].r = &ranges[j]
			}
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		outs, stop := e.runJobs(cctx, p, jobs, res)
		cancel()
		worst, why := verdictOK, Reason("")
		var failErr error
		for _, o := range outs {
			if !o.Done {
				continue
			}
			v, r := e.judge(p, c, o, res)
			if v == verdictFailed && failErr == nil {
				failErr = o.Err()
			}
			if v > worst {
				worst, why = v, r
			}
		}
		if stop {
			// Failed: an I/O error or a full pool (res.poolStop), or
			// the child died during this file (Outcome.Lost). Not
			// counted: a correction cut short by the watchdog or an
			// interruption.
			if res.poolStop != nil || worst == verdictFailed {
				if _, seen := res.corrected[c.key()]; !seen {
					res.corrected[c.key()] = false
				}
				res.Failed++
				res.CorrectFailed++
				e.recordCorrect(res, c, ActFailed, "")
			}
			return false, nil
		}
		switch worst {
		case verdictChanged:
			// Deleted, renamed or replaced meanwhile: nothing to
			// correct. (A changed ctime proves nothing here: the
			// correction run rewrites files that are being written.)
			e.recordCorrect(res, c, ActSkip, WhyGone)
			continue
		case verdictOpen:
			if res.runSkip(p, c.key(), SkipOpen.Word()) {
				res.SkippedOpen++
			}
			e.recordCorrect(res, c, ActSkip, SkipOpen.Word())
			continue
		case verdictRefused:
			// zfs rewrite can never process it.
			res.refuse(p, c, why)
			e.recordCorrect(res, c, ActSkip, why.Word())
			continue
		}
		if worst == verdictFailed {
			// Attempted (listed once, as failed), but neither corrected
			// nor less skipped.
			if _, seen := res.corrected[c.key()]; !seen {
				res.corrected[c.key()] = false
			}
			res.Failed++
			res.CorrectFailed++
			e.Log.Warn("zfs rewrite failed", failAttrs(p, []failure{{c.shown(), failErr}})...)
			e.recordCorrect(res, c, ActFailed, "")
			continue
		}
		res.Corrected.add(c.Bytes)
		added += c.Bytes
		res.corrected[c.key()] = true
		progress()
		e.recordCorrect(res, c, ActCorrected, "")
		e.Log.Debug("brought back to SSD", "path", p.Abs(c), "bytes", ui.Bytes(c.Bytes), "ranges", len(c.Ranges))
	}
	return zdbOK, nil
}
