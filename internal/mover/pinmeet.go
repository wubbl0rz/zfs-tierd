package mover

import (
	"cmp"
	"path/filepath"
	"slices"
)

// move --to hdd refuses a target that is pinned, lies inside a pin or
// holds one: moving it would undo the pin without the user's word.

// PinMeet says how a target of move --to hdd meets a pin.
type PinMeet int

const (
	PinIsTarget PinMeet = iota // the target is the pin
	PinAbove                   // the target lies inside the pin
	PinBelow                   // the target holds the pin
)

// PinnedTarget is a target of move --to hdd that meets a pin.
type PinnedTarget struct {
	// Target is the index into Target.Items.
	Target int
	Meet   PinMeet
	// Pin is the pin's path now, as unpin takes it.
	Pin string
}

// pinnedTargets finds the targets of t that meet a pin of p.keep in the
// scanned trees of p's members: by inode and creation time like the
// keep list, so a pin renamed since the last night is found too.
func pinnedTargets(p *Plan, t *Target) []PinnedTarget {
	var out []PinnedTarget
	add := func(ti int, meet PinMeet, pin string) {
		x := PinnedTarget{Target: ti, Meet: meet, Pin: pin}
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	ds := p.Dataset.Name
	mountpoints := map[string]string{}
	for _, m := range p.Members {
		mountpoints[m.Name] = m.Mountpoint
	}
	// A whole pin is unpinned by its mountpoint.
	wholePath := func(k KeepEntry) string {
		if mp, ok := mountpoints[k.Member]; ok && filepath.IsAbs(mp) {
			return mp
		}
		return k.Path
	}
	for _, m := range p.Members {
		if m.Tree == nil {
			continue
		}
		var tw, pw []int
		for i, it := range t.Items {
			if it.Whole && it.covers(ds, m.Name) {
				tw = append(tw, i)
			}
		}
		for i, k := range p.keep {
			if k.Pinned && k.Whole && k.covers(ds, m.Name) {
				pw = append(pw, i)
			}
		}
		pms, _ := pinMarks(p.keep, ds, m.Name)
		if len(pw) == 0 && len(pms) == 0 {
			continue
		}
		tms, _ := t.marks(ds, m.Name)
		for _, ti := range tw {
			for _, pi := range pw {
				tm, pm := t.Items[ti].Member, p.keep[pi].Member
				switch {
				case tm == pm:
					add(ti, PinIsTarget, wholePath(p.keep[pi]))
				case p.keep[pi].covers(ds, tm):
					add(ti, PinAbove, wholePath(p.keep[pi]))
				default:
					add(ti, PinBelow, wholePath(p.keep[pi]))
				}
			}
		}
		tr := m.Tree
		path := func(rel string) string { return filepath.Join(m.Mountpoint, filepath.FromSlash(rel)) }
		// The marks found in the tree, by directory and by file.
		dirT := make([]int, tr.Dirs())
		dirP := make([]int, tr.Dirs())
		for d := range dirT {
			dirT[d], dirP[d] = -1, -1
			if _, ino, btime, known := tr.DirIdent(int32(d)); ino != 0 {
				dirT[d] = tms.find(ino, btime, known, true)
				dirP[d] = pms.find(ino, btime, known, true)
			}
		}
		// up calls fn for each directory from d to the root.
		up := func(d int32, fn func(int32)) {
			for d >= 0 && int(d) < len(dirT) {
				fn(d)
				d, _, _, _ = tr.DirIdent(d)
			}
		}
		node := func(ti, pi int, parent int32, self string) {
			if ti >= 0 && pi >= 0 {
				add(ti, PinIsTarget, self)
			}
			if ti >= 0 {
				for _, w := range pw {
					add(ti, PinAbove, wholePath(p.keep[w]))
				}
				up(parent, func(d int32) {
					if dirP[d] >= 0 {
						add(ti, PinAbove, path(tr.DirPath(d)))
					}
				})
			}
			if pi >= 0 {
				for _, w := range tw {
					add(w, PinBelow, self)
				}
				up(parent, func(d int32) {
					if dirT[d] >= 0 {
						add(dirT[d], PinBelow, self)
					}
				})
			}
		}
		for d := range dirT {
			if dirT[d] < 0 && dirP[d] < 0 {
				continue
			}
			parent, _, _, _ := tr.DirIdent(int32(d))
			node(dirT[d], dirP[d], parent, path(tr.DirPath(int32(d))))
		}
		for i := range tr.Len() {
			dir, ino, btime, known := tr.FileIdent(i)
			ti, pi := tms.find(ino, btime, known, false), pms.find(ino, btime, known, false)
			if ti >= 0 || pi >= 0 {
				node(ti, pi, dir, path(tr.Path(i)))
			}
		}
	}
	slices.SortStableFunc(out, func(a, b PinnedTarget) int {
		return cmp.Or(cmp.Compare(a.Target, b.Target), cmp.Compare(a.Pin, b.Pin))
	})
	return out
}
