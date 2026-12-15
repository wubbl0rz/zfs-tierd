package mover

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

// WhyNoEffect is the reason of a file zfs rewrite did not move.
const WhyNoEffect = "rewrite had no effect"

// noEffectFiles is how many files of a member the no-effect check reads
// back with zdb.
const noEffectFiles = 16

// noEffectCheck is the sample of the no-effect check of one batch: up
// to noEffectSample files of every member whose first batch it is.
type noEffectCheck struct {
	files   map[int][]*Candidate // member → files read back
	order   []int                // members in batch order
	inBatch map[key]uint64       // bytes of each file of the batch
}

// noEffect is what the correction run gets from the no-effect checks of
// Move: the members where zfs rewrite has no effect (no correction
// there), and the check of the last batch, which shares the correction
// run's zdb run (nil: none).
type noEffect struct {
	dead map[int]bool
	last *noEffectCheck
}

// noEffectSample picks the files the no-effect check reads back after
// batch: up to noEffectSample files of every member whose first batch
// this is (checked records them); nil if there is none. With -C the
// check is off: block-cloned blocks stay on the SSD on purpose, which
// zdb cannot tell apart.
func noEffectSample(batch []unit, opt Options, checked map[int]bool, res *Result) *noEffectCheck {
	if opt.Flags.SkipCloned {
		return nil
	}
	nc := &noEffectCheck{files: map[int][]*Candidate{}, inBatch: map[key]uint64{}}
	for _, u := range batch {
		k := u.c.key()
		m := u.c.Member
		if checked[m] || res.failed[k] || res.skipped[k] {
			continue
		}
		if _, seen := nc.inBatch[k]; !seen && len(nc.files[m]) < noEffectFiles && u.c.OnSSD > 0 {
			if len(nc.files[m]) == 0 {
				nc.order = append(nc.order, m)
			}
			nc.files[m] = append(nc.files[m], u.c)
		}
		nc.inBatch[k] += u.bytes()
	}
	if len(nc.order) == 0 {
		return nil
	}
	for _, m := range nc.order {
		checked[m] = true
	}
	return nc
}

// noEffectMsg is logged when the no-effect check cannot read the files
// back.
const noEffectMsg = "cannot check whether zfs rewrite moved the files"

// checkNoEffect reads back the files of nc with one inventory run
// (readBack) and judges them (judgeNoEffect).
func (e *Env) checkNoEffect(ctx context.Context, p *Plan, nc *noEffectCheck, res *Result) map[int]bool {
	return e.judgeNoEffect(p, nc, e.readBack(ctx, p, nc.files, nil, noEffectMsg), res)
}

// judgeNoEffect compares the SSD bytes of the files of nc read back
// (now, readBack) with the plan ("no effect"). zfs rewrite
// exits 0 also where it moves nothing (nopwrite, dedup: mover.Safety
// refuses the known cases; this catches the rest). A file whose SSD
// bytes did not shrink at all is failed with WhyNoEffect; if no checked
// file of a member moved, the member is returned as dead: its other
// files are not tried tonight. Files that changed meanwhile or vanished
// from zdb's view prove nothing.
func (e *Env) judgeNoEffect(p *Plan, nc *noEffectCheck, now map[int]map[uint64]zfs.FileMap, res *Result) map[int]bool {
	var dead map[int]bool
	for _, m := range nc.order {
		cs := nc.files[m]
		after, ok := now[m]
		if !ok {
			continue
		}
		conclusive, none := 0, 0
		var stuck []string
		for _, c := range cs {
			fm, ok := after[c.Ino]
			ssd := fm.SSDBytes()
			ctime, _, exists := p.stat(c)
			if !ok || !exists || !ctime.Equal(c.Ctime()) {
				continue
			}
			conclusive++
			if ssd < c.OnSSD {
				continue
			}
			none++
			stuck = append(stuck, p.Abs(c))
			k := c.key()
			res.failed[k] = true
			res.MoveFailed.Files++
			res.MoveFailed.Bytes += nc.inBatch[k]
			// Counted as moved after the batch; it did not move.
			res.Moved.Bytes -= min(res.Moved.Bytes, nc.inBatch[k])
			res.mark(k, ActFailed, WhyNoEffect)
		}
		if none == 0 {
			continue
		}
		if none == conclusive {
			if dead == nil {
				dead = map[int]bool{}
			}
			dead[m] = true
			e.Log.Error(fmt.Sprintf("zfs rewrite has no effect on %s: none of %d checked files left the SSD; its other files are skipped tonight (see zfs-tierd check)",
				p.Members[m].Name, conclusive), "dataset", p.Dataset.Name, "member", p.Members[m].Name, "files", strings.Join(stuck, ","))
			continue
		}
		e.Log.Warn(fmt.Sprintf("zfs rewrite had no effect on %d of %d checked files", none, conclusive),
			"dataset", p.Dataset.Name, "member", p.Members[m].Name, "files", strings.Join(stuck, ","))
	}
	return dead
}

// dropMembers removes the units of dead members from units[i:] and fails
// their files with WhyNoEffect.
func dropMembers(units []unit, i int, dead map[int]bool, moved map[key]bool, res *Result) []unit {
	out := units[:i:i]
	for _, u := range units[i:] {
		if !dead[u.c.Member] {
			out = append(out, u)
			continue
		}
		k := u.c.key()
		if res.failed[k] {
			continue
		}
		res.failed[k] = true
		if moved[k] {
			res.MoveFailed.Files++ // partly rewritten in an earlier batch
		} else {
			res.NoEffect++
		}
		res.mark(k, ActFailed, WhyNoEffect)
	}
	return out
}

// readBack reads the placement of the given files (member → files) of
// p again with one inventory run of the pool (zdb -bbbbb).
// cuts adds layout cuts per member (nil: the member's shared cuts
// only). The result holds, per member, every file that still exists:
// an empty FileMap for a file without blocks. Files zdb printed lines
// for the inventory did not understand are left out (unparseable,
// never touched); so are members the inventory failed for (msgs are
// logged: one per purpose of the run).
func (e *Env) readBack(ctx context.Context, p *Plan, files map[int][]*Candidate, cuts func(m int) []uint64, msgs ...string) map[int]map[uint64]zfs.FileMap {
	if len(files) == 0 {
		return nil
	}
	// zdb reads what is on disk.
	warn := func(attrs ...any) {
		for _, msg := range msgs {
			if ctx.Err() != nil {
				// Interrupted (SIGTERM): not a failure.
				e.Log.Debug(msg, attrs...)
				continue
			}
			e.Log.Warn(msg, attrs...)
		}
	}
	if err := e.ZFS.Sync(ctx, p.Pool); err != nil {
		warn("pool", p.Pool, "err", err)
		return nil
	}
	members := slices.Sorted(maps.Keys(files))
	wants := make([]zfs.Want, len(members))
	for i, m := range members {
		info := map[uint64]zfs.FileInfo{}
		for _, c := range files[m] {
			if size, btime, blksize, ok := scan.Info(p.Members[m].Mountpoint, p.Members[m].Tree.Dev, c.rel(), c.Ino); ok {
				info[c.Ino] = fileInfo(size, btime, blksize)
			}
		}
		lay := zfs.Layout{Cuts: p.Members[m].Shared.cuts()}
		if cuts != nil {
			lay.Cuts = cuts(m)
		}
		wants[i] = zfs.Want{Name: p.Members[m].Name, Lay: lay, File: func(o uint64) (zfs.FileInfo, bool) {
			fi, ok := info[o]
			return fi, ok
		}}
	}
	inv, err := e.ZFS.Inventory(ctx, p.Pool, p.placement(), wants)
	if err != nil {
		e.logKilled(err, "pool", p.Pool)
		warn("pool", p.Pool, "err", err)
		return nil
	}
	out := map[int]map[uint64]zfs.FileMap{}
	for i, m := range members {
		if err := inv.Err[i]; err != nil {
			warn("member", p.Members[m].Name, "err", err)
			continue
		}
		got := map[uint64]zfs.FileMap{}
		for _, c := range files[m] {
			if _, ok := wants[i].File(c.Ino); ok && !inv.Unparseable[i][c.Ino] {
				got[c.Ino] = inv.Files[i][c.Ino]
			}
		}
		out[m] = got
	}
	return out
}
