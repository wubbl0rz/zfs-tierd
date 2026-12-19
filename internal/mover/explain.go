package mover

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

// `zfs-tierd explain` says why a file is where it is. It plans like a
// night (the same scan, inventory, open-file probe and selection) and
// reads the verdict of each file it is asked about from the plan, so it
// never disagrees with a run. A plan of one file reads only that file
// (scan.One, zfs.Client.ObjectPlacement).

// Explained is what a night's plan says about one file.
type Explained struct {
	// Item is the index of the target item covering the file.
	Item   int
	Member *Member
	File   *scan.File
	// Shown is the path as tables show it (Member.Show).
	Shown string
	// SSD, HDD and Unknown are the file's bytes by class (Unknown: on
	// a removed vdev). Placed is false if zdb listed no block of it.
	SSD, HDD, Unknown uint64
	Placed            bool
	// Action is ActMove (the next run moves Move bytes, Partial: not
	// the whole file), ActSkip (Reason) or "" (nothing to move).
	Action  Action
	Reason  Reason
	Move    uint64
	Partial bool
	// ToSSD are the HDD bytes of a pinned file (rules.pinned or a pin)
	// the correction run brings back to the SSD.
	ToSSD uint64
	// Pinned is the first pattern that pins the file, "" if none.
	Pinned string
	// Kept is the keep entry covering the file, nil if none; Pin the
	// pin covering it, nil if none (it may lie above Kept).
	Kept *KeepEntry
	Pin  *KeepEntry
	// Shared are the SSD bytes that stay because they are shared
	// (SharedWhy) with SharedWith: a snapshot or a clone origin.
	Shared     uint64
	SharedWhy  Reason
	SharedWith string
}

// Abs is the absolute path of the file.
func (x *Explained) Abs() string {
	return filepath.Join(x.Member.Mountpoint, filepath.FromSlash(x.File.Paths[0]))
}

// Explain plans dataset d like a night and hands every file covered by
// an item of t (t.To is ignored) to fn: directories, whole members, or
// files with hard links. It changes nothing (zpool sync aside).
func (e *Env) Explain(ctx context.Context, d config.Dataset, configured []string, t *Target, fn func(Explained)) (*Plan, error) {
	e.explain, e.RecordFiles, e.Target = t, true, nil
	defer func() { e.explain = nil }()
	p, err := e.MakePlan(ctx, d, configured)
	if err != nil {
		return nil, err
	}
	e.explained(p, fn)
	return p, nil
}

// ExplainFile is Explain for one file with a single link (it): only
// that file is scanned and read with zdb. nlink > 1 is an error: the
// other paths need the scan of Explain.
func (e *Env) ExplainFile(ctx context.Context, d config.Dataset, configured []string, it TargetItem) (Explained, *Plan, error) {
	e.explain, e.RecordFiles, e.Target = &Target{Items: []TargetItem{it}}, true, nil
	defer func() { e.explain, e.walk = nil, nil }()
	var links uint32
	e.walk = func(m *Member, _ time.Time) (*scan.Tree, error) {
		t, n, err := scan.One(m.Mountpoint, it.Rel)
		links = n
		return t, err
	}
	p, err := e.planMembers(ctx, d, configured, time.Time{}, map[string]bool{it.Member: true})
	if err != nil {
		return Explained{}, nil, err
	}
	if len(p.Members) != 1 {
		return Explained{}, p, fmt.Errorf("%s: member not planned", it.Member)
	}
	if links > 1 {
		return Explained{}, p, ErrLinks
	}
	m := p.Members[0]
	if err := e.objectInventory(ctx, p, m, it.Ino); err != nil {
		return Explained{}, p, err
	}
	if err := e.planSelect(p); err != nil {
		return Explained{}, p, err
	}
	var x Explained
	found := false
	e.explained(p, func(y Explained) { x, found = y, true })
	if !found {
		return Explained{}, p, fmt.Errorf("%s: not found in the plan", it.Arg)
	}
	return x, p, nil
}

// ErrLinks: a file with more than one link needs the scan of its whole
// filesystem (Explain).
var ErrLinks = fmt.Errorf("file has hard links")

// objectInventory is planInventory for the one file ino of member m:
// zdb reads that object only.
func (e *Env) objectInventory(ctx context.Context, p *Plan, m *Member, ino uint64) error {
	t0 := e.Now()
	if err := e.ZFS.Sync(ctx, p.Pool); err != nil {
		return err
	}
	pl := p.placement()
	var err error
	if pl.Cloned, p.BcloneUsed, p.BcloneSaved, err = e.ZFS.ClonedBlocks(ctx, p.Pool); err != nil {
		e.Log.Warn("block reference table unreadable: cloned blocks count as plain",
			"pool", p.Pool, "err", err)
	}
	size, btime, blksize, ok := m.Tree.Info(ino)
	pos, ok2 := m.Tree.Index(ino)
	if !ok || !ok2 {
		return fmt.Errorf("inode %d not in the scan of %s", ino, m.Name)
	}
	om, err := e.ZFS.ObjectPlacement(ctx, m.Name, ino, pl, fileInfo(size, btime, blksize), zfs.Layout{Cuts: m.Shared.cuts()})
	if err != nil {
		return fmt.Errorf("%s object %d: %w", m.Name, ino, err)
	}
	m.inv, m.invSorted, m.hddOnly, m.embedded = nil, true, make(bitset, (m.Tree.Len()+63)/64), nil
	switch {
	case om.Unparseable:
		m.Unparseable = map[uint64]bool{ino: true}
	case om.Embedded:
		m.embedded.set(pos)
	case len(om.Extents) > 0:
		m.placed(om.FileMap, p.Dataset.Rules.Pinned)
	}
	p.InventoryTime = e.Now().Sub(t0)
	return nil
}

// explained hands the verdict of every file of p covered by an explain
// item to fn, from p's selection (Env.RecordFiles).
func (e *Env) explained(p *Plan, fn func(Explained)) {
	s := &p.Selection
	moves := map[key]*Candidate{}
	for i := range s.Move {
		moves[s.Move[i].key()] = &s.Move[i]
	}
	corrects := map[key]*Candidate{}
	for i := range s.Correct {
		corrects[s.Correct[i].key()] = &s.Correct[i]
	}
	skips := map[key]Reason{}
	for _, o := range s.SkippedFiles {
		skips[o.key] = ReasonOf(o.Reason)
	}
	for mi, m := range p.Members {
		if m.explain == nil {
			continue
		}
		placed := map[uint64]zfs.FileMap{}
		for _, f := range m.explained {
			placed[f.Obj] = f
		}
		for i, f := range m.Tree.All() {
			if m.explain[i] < 0 {
				continue
			}
			k := key{mi, f.Ino}
			// The tree reuses f for the next file.
			fc := *f
			fc.Paths = slices.Clone(f.Paths)
			x := Explained{Item: int(m.explain[i]), Member: m, File: &fc, Shown: m.Show(f.Paths[0])}
			fm, ok := placed[f.Ino]
			x.Placed = ok
			for _, ext := range fm.Extents {
				switch ext.Class {
				case zfs.ClassSSD:
					x.SSD += ext.Length
					why := m.Shared.why(ext.Birth)
					if why == "" && ext.Cloned && e.SkipCloned {
						why = SkipBlockCloned
					}
					if why != "" {
						x.Shared += ext.Length
						x.SharedWhy = why
					}
				case zfs.ClassHDD:
					x.HDD += ext.Length
				default:
					x.Unknown += ext.Length
				}
			}
			x.SharedWith = m.Shared.with(x.SharedWhy)
			if c := moves[k]; c != nil {
				x.Action, x.Move, x.Partial = ActMove, c.Bytes, !c.Whole()
			} else if r, ok := skips[k]; ok {
				x.Action, x.Reason = ActSkip, r
			}
			if c := corrects[k]; c != nil {
				x.ToSSD = c.Bytes
			}
			for _, p := range p.Dataset.Rules.Pinned {
				if matchAny([]string{p}, m.Fold, m.patternPaths(f.Paths)) {
					x.Pinned = p
					break
				}
			}
			if m.kept != nil && m.kept[i] >= 0 && int(m.kept[i]) < len(p.keep) {
				k := p.keep[m.kept[i]]
				x.Kept = &k
			}
			if m.pin != nil && m.pin[i] >= 0 && int(m.pin[i]) < len(p.keep) {
				k := p.keep[m.pin[i]]
				x.Pin = &k
			}
			fn(x)
		}
	}
}

// ReasonOf returns the reason whose word (Reason.Word) is w; reasons
// that share a word map back to the first in SkipReasons, a word that is
// no skip word (partial, window, ...) is its own reason.
func ReasonOf(w string) Reason {
	if r, ok := reasonWords()[w]; ok {
		return r
	}
	return Reason(w)
}

var reasonWords = sync.OnceValue(func() map[string]Reason {
	m := map[string]Reason{}
	for _, r := range SkipReasons {
		if _, ok := m[r.Word()]; !ok {
			m[r.Word()] = r
		}
	}
	return m
})

// SkipReasons are all reasons a file is skipped. Reasons that share a
// word ("no access") map back to the first of them.
var SkipReasons = []Reason{SkipPinned, SkipYoung, SkipSmall, SkipLarge, SkipOpen, SkipChanged, SkipUnparseable,
	SkipImmutable, SkipAppendOnly, SkipQuota, SkipPermission, SkipReadOnly, SkipAccess, SkipMountChanged,
	SkipIndirect, SkipSpace, SkipBlockCloned, SkipLinkUnread, SkipKept, SkipPinnedOnSSD, SkipInMetadata, SkipSharedClone,
	SkipSharedSnapshot, SkipBudget}

// with names what blocks shared for reason r are shared with: the
// newest snapshot, the clone origin or the snapshots with clones.
func (s *Shared) with(r Reason) string {
	if s == nil {
		return ""
	}
	switch r {
	case SkipSharedSnapshot:
		return s.Newest.Name
	case SkipSharedClone:
		if s.Origin != "" {
			return s.Origin
		}
		var names []string
		for _, sn := range s.CloneSnaps {
			names = append(names, sn.Name)
		}
		return strings.Join(names, ", ")
	}
	return ""
}
