// Package mover selects files and moves them from the SSD to the HDDs.
package mover

import (
	"path"
	"slices"
	"sort"
	"syscall"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

// Reason says why a file with SSD blocks is not moved.
type Reason string

const (
	SkipPinned  Reason = "pinned"
	SkipYoung   Reason = "younger_than_min_age"
	SkipSmall   Reason = "below_min_size"
	SkipLarge   Reason = "above_max_size"
	SkipOpen    Reason = "open_for_writing"
	SkipChanged Reason = "changed_since_inventory"
	// SkipUnparseable: zdb printed a block line of the file the
	// inventory did not understand; the file is never moved
	// or corrected.
	SkipUnparseable Reason = "zdb_unparseable"

	// Files zfs rewrite can never process: skipped, not
	// failed, so they do not fail the run every night.
	//
	// SkipImmutable, SkipAppendOnly: chattr +i / +a (statx attributes of
	// the scan); zfs rewrite cannot open them for writing.
	SkipImmutable  Reason = "immutable"
	SkipAppendOnly Reason = "append_only"
	// SkipQuota: the owner or group is at its quota (zfs userspace), or
	// zfs rewrite failed with EDQUOT (also project quotas).
	SkipQuota Reason = "quota_exceeded"
	// SkipPermission, SkipReadOnly: zfs rewrite failed with EPERM or
	// EROFS (attribute set, filesystem made read-only after the scan).
	SkipPermission Reason = "permission"
	SkipReadOnly   Reason = "read_only"
	// SkipAccess: zfs rewrite failed with EACCES: root without
	// CAP_DAC_OVERRIDE, or a security module denied it.
	SkipAccess Reason = "access_denied"
	// SkipMountChanged: the member's mountpoint shows another filesystem
	// since the plan; the member is left alone for the
	// rest of the run.
	SkipMountChanged Reason = "mountpoint_changed"
	// SkipIndirect: a block of the file lies on a removed (indirect)
	// vdev and on no special vdev: zpool remove copied it somewhere, the
	// inventory cannot tell where. Never moved.
	SkipIndirect Reason = "indirect_vdev"
	// SkipSpace: moving the file would store data shared with a snapshot
	// or a block clone a second time, and that does not fit the space
	// left under a quota or on the HDDs (space guard).
	SkipSpace Reason = "no_space"
	// SkipBlockCloned: block-cloned SSD blocks with zfs rewrite -C
	// (ZFS 2.4.5+): rewrite leaves them where they are, so they are not
	// counted as moved and not tried every night. Counted
	// like the shared blocks (kept_shared).
	SkipBlockCloned Reason = "block_cloned"
	// SkipLinkUnread: the file has a hard link below a path the
	// directory scan could not read (scan.Tree.LinkUnread); the rules
	// might keep it on the SSD by that path.
	SkipLinkUnread Reason = "link_unreadable"
	// SkipKept: covered by an entry of the keep list (zfs-tierd move
	// --to ssd) that has not expired.
	SkipKept Reason = "kept_on_ssd"
	// SkipPinnedOnSSD: covered by a pin of the keep list (zfs-tierd
	// pin).
	SkipPinnedOnSSD Reason = "pinned_on_ssd"
	// SkipInMetadata: the file's data is so small that ZFS stores it
	// inside the block pointer (embedded data), with the metadata on
	// the special vdev. It has no data block: no rewrite can move it.
	SkipInMetadata Reason = "in_metadata"
	// WhyToSSD is the Why of a candidate of zfs-tierd move --to
	// ssd: its HDD blocks go to the SSD (rewritten without a window,
	// like a correction).
	WhyToSSD Reason = "to_ssd"
)

// OpenLargeSize: files at least this large skipped as open for writing
// are tracked over the nights (guest disk images on a
// directory storage).
const OpenLargeSize = 1 << 30

// refusal maps the errno of a rewrite to the reason of a file it can
// never rewrite, "" for any other error: EDQUOT (owner at
// a user, group or project quota), EPERM (immutable or append-only:
// opening for writing fails), EACCES (no CAP_DAC_OVERRIDE, a security
// module), EROFS (read-only filesystem or mount).
func refusal(errno syscall.Errno) Reason {
	switch errno {
	case syscall.EDQUOT:
		return SkipQuota
	case syscall.EPERM:
		return SkipPermission
	case syscall.EACCES:
		return SkipAccess
	case syscall.EROFS:
		return SkipReadOnly
	}
	return ""
}

// FutureSlack: a ctime or age (scan.File.Age) more than this ahead of
// the clock is "in the future"; below it, clocks of NFS clients or a
// small NTP step are not worth a warning.
const FutureSlack = 5 * time.Minute

// MaxRanges: a file with more scattered SSD ranges and nothing on the
// HDDs (only holes between them) is rewritten whole.
const MaxRanges = 64

// key identifies a file of a plan: member index and inode (inodes are
// per filesystem, so the members of a tree can share them).
type key struct {
	m   int
	ino uint64
}

// Candidate is a file to rewrite.
type Candidate struct {
	Member int // index into Plan.Members
	Ino    uint64
	// Rel is the first path, relative to the member's mountpoint, if
	// given; candidates of a selection leave it empty and find their path
	// in the tree (src, pos: no string per file). Use
	// rel().
	Rel string
	// src is the tree of the candidate's member and how its paths are
	// shown, pos the file's position in it.
	src  *source
	Size int64
	// The age (scan.File.Age) and ctime at the plan (Age, Ctime; 24
	// bytes instead of two time.Time).
	ageSec, ctimeSec int64
	ageNs, ctimeNs   uint32
	// Ranges to rewrite; nil means the whole file.
	Ranges []zfs.Range
	// Data are the parts of a whole-file candidate that hold data (its
	// extents, merged; nil: [0, Size)). A whole sparse file is split
	// into units along them, not along its size.
	Data []zfs.Range
	// Bytes is what the rewrite writes.
	Bytes uint64
	// OnSSD is what the inventory found on the SSD (moves only).
	OnSSD uint64
	// Why a correction is needed (SkipPinned, SkipYoung); empty for a
	// file changed while a window was open that does not belong on the
	// SSD by its rules (only the blocks it got on the HDDs tonight are
	// corrected).
	Why Reason
	// Growth is what the move adds to the space used (moves only): the
	// bytes to rewrite that are shared with a snapshot (born at or before
	// the newest one) or block-cloned (without -C) – their old copy stays
	// (space guard).
	Growth uint64
	// Cloned are the block-cloned bytes the move copies apart (without
	// -C).
	Cloned uint64
	pos    int32
	// tgt is the target of a move run covering the file (Selection.Targets).
	tgt int32
	// Recheck: the file changed since the inventory, Ranges are stale;
	// the correction run reads its placement again with zdb.
	Recheck bool
	// Blksize is the file's data block size at the scan (st_blksize, 0:
	// unknown): large files are split into units at block boundaries.
	Blksize uint32
}

// Age is the file's age time at the plan (scan.File.Age).
func (c *Candidate) Age() time.Time { return time.Unix(c.ageSec, int64(c.ageNs)) }

// Ctime is the file's ctime at the plan.
func (c *Candidate) Ctime() time.Time { return time.Unix(c.ctimeSec, int64(c.ctimeNs)) }

// SetTimes sets Age and Ctime.
func (c *Candidate) SetTimes(age, ctime time.Time) {
	c.ageSec, c.ageNs = age.Unix(), uint32(age.Nanosecond())
	c.ctimeSec, c.ctimeNs = ctime.Unix(), uint32(ctime.Nanosecond())
}

func (c *Candidate) key() key { return key{c.Member, c.Ino} }

// source is where the candidates of a member find their paths.
type source struct {
	tree *scan.Tree
	// show maps a path relative to the member to the one shown in
	// tables and logs; nil: unchanged (Input.Show).
	show func(rel string) string
}

// rel returns the first path of the file, relative to the member's
// mountpoint.
func (c *Candidate) rel() string {
	if c.Rel == "" && c.src != nil {
		return c.src.tree.Path(int(c.pos))
	}
	return c.Rel
}

// shown returns the path for tables and logs.
func (c *Candidate) shown() string {
	r := c.rel()
	if c.src != nil && c.src.show != nil {
		return c.src.show(r)
	}
	return r
}

// Whole reports whether the whole file is rewritten.
func (c Candidate) Whole() bool { return c.Ranges == nil }

// Tally counts files and bytes.
type Tally struct {
	Files int
	Bytes uint64
}

func (t *Tally) add(b uint64) { t.Files++; t.Bytes += b }

// Selection is the plan for one dataset.
type Selection struct {
	Move    []Candidate // SSD → HDD, oldest mtime first
	Correct []Candidate // HDD → SSD: pinned files with blocks on the HDDs
	Skipped map[Reason]*Tally
	// Shared counts the files the rules would move that have blocks on
	// the SSD shared with a clone origin or a snapshot (SkipSharedClone,
	// SkipSharedSnapshot), and those bytes: they stay where they are,
	// the rest of the file is moved.
	Shared map[Reason]*Tally
	OnHDD  Tally // files already completely on the HDDs
	// SSDBytes and HDDBytes are where the data of all files is: the
	// per-dataset numbers of status.
	SSDBytes, HDDBytes uint64
	// SkippedFiles lists the skipped files, only with Input.Record.
	SkippedFiles []FileOutcome
	// PinnedCounts has, per pinned pattern, the files it matched (all
	// files of the scan, on the SSD or not).
	PinnedCounts []int
	// FutureAge counts the files whose age (scan.File.Age) lies more
	// than FutureSlack ahead of the clock, FutureFirst names the first
	// ones.
	FutureAge   int
	FutureFirst []string
	// Indirect counts the files skipped because blocks lie on a removed
	// vdev (SkipIndirect).
	Indirect Tally
	// Cut lists what the space guard left out, nil if
	// nothing.
	Cut *Cut
	// OpenLarge are the files of at least OpenLargeSize skipped as open
	// for writing.
	OpenLarge []OpenFile
	// Targets counts the files of each target of a move run, by
	// Target.Items index; nil otherwise.
	Targets map[int]*TargetTally
	// Kept counts the files with SSD blocks skipped per keep entry
	// (SkipKept, SkipPinnedOnSSD), by index into the keep list.
	Kept map[int]int
	// KeptPlaced is where the files covered by each keep entry are, by
	// index into the keep list (night runs).
	KeptPlaced map[int]*KeepPlaced

	// skippedKeys holds all skipped files with their reason, so a run
	// counts a file skipped again (or corrected) only once.
	skippedKeys map[key]Reason
}

// TargetTally is the overview of one target of a move run.
type TargetTally struct {
	Files    int            // regular files of the target
	SSD, HDD uint64         // their bytes on the SSD and on the HDDs
	Move     Tally          // to move (bytes: what the rewrite writes)
	Already  int            // already where the target wants them (nothing to move)
	Open     int            // open for writing: skipped
	Pinned   int            // pinned: skipped (move --to hdd)
	Young    int            // younger than min_age: moved anyway
	Other    map[Reason]int // skipped for another reason (changed, immutable, …)
	NoSpace  int            // left out by the space guard (no_space)
	Metadata int            // data inside block pointers, no block to move (in_metadata)
	Shared   uint64         // bytes left where they are: shared with a clone origin or a snapshot (skip)
}

// skipOther counts a file of the target skipped for r.
func (t *TargetTally) skipOther(r Reason) {
	if t.Other == nil {
		t.Other = map[Reason]int{}
	}
	t.Other[r]++
}

// OtherCount is the number of files skipped for another reason.
func (t TargetTally) OtherCount() int {
	n := 0
	for _, c := range t.Other {
		n += c
	}
	return n
}

func (s *Selection) target(i int) *TargetTally {
	if s.Targets == nil {
		s.Targets = map[int]*TargetTally{}
	}
	t := s.Targets[i]
	if t == nil {
		t = &TargetTally{}
		s.Targets[i] = t
	}
	return t
}

// OpenFile is a large file skipped as open for writing.
type OpenFile struct {
	Member int
	Ino    uint64
	Path   string // as shown
	Size   int64
}

// SkippedCount returns the number of skipped files over all reasons.
func (s *Selection) SkippedCount() int {
	n := 0
	for _, t := range s.Skipped {
		n += t.Files
	}
	return n
}

// SkippedWords returns the number of skipped files per reason, by its
// word (Reason.Word).
func (s *Selection) SkippedWords() map[string]int {
	m := map[string]int{}
	for r, t := range s.Skipped {
		if t.Files > 0 {
			m[r.Word()] += t.Files
		}
	}
	return m
}

// SkippedTally returns the tally for r (zero if none).
func (s *Selection) SkippedTally(r Reason) Tally {
	if t := s.Skipped[r]; t != nil {
		return *t
	}
	return Tally{}
}

// keptPlaced counts a file of keep entry i with ssd and hdd bytes.
func (s *Selection) keptPlaced(i int, ssd, hdd uint64) {
	if s.KeptPlaced == nil {
		s.KeptPlaced = map[int]*KeepPlaced{}
	}
	k := s.KeptPlaced[i]
	if k == nil {
		k = &KeepPlaced{}
		s.KeptPlaced[i] = k
	}
	k.Files++
	k.SSD += ssd
	k.HDD += hdd
}

func (s *Selection) skip(r Reason, b uint64, f *scan.File, in *Input) {
	k := key{in.Member, f.Ino}
	if in.Record {
		s.SkippedFiles = append(s.SkippedFiles, FileOutcome{
			Rel: in.show(f.Paths[0]), Size: f.Size, SSD: b, Action: ActSkip, Reason: r.Word(), key: k})
	}
	if s.skippedKeys == nil {
		s.skippedKeys = map[key]Reason{}
	}
	s.skippedKeys[k] = r
	t := s.Skipped[r]
	if t == nil {
		t = &Tally{}
		s.Skipped[r] = t
	}
	t.add(b)
}

// Bytes sums the bytes of a candidate list.
func Bytes(cs []Candidate) uint64 {
	var n uint64
	for _, c := range cs {
		n += c.Bytes
	}
	return n
}

// Input is everything Select needs for one member of a tree.
type Input struct {
	// Member is the index of the member in Plan.Members.
	Member int
	// Base is prepended to the paths for matching the patterns ("" for
	// the root): the member's mountpoint relative to the root's, if it
	// lies below it.
	Base string
	// Show maps a path relative to the member to the one shown in tables
	// and logs; nil: unchanged.
	Show      func(rel string) string
	Inventory Placements
	// HDDOnly marks, by tree position, the files the inventory found
	// entirely on the HDDs and left out of Inventory (Member.placed).
	HDDOnly bitset
	// Embedded marks, by tree position, the files without blocks whose
	// data lies in block pointers (SkipInMetadata).
	Embedded bitset
	// Unparseable objects (zfs.Inventory.Unparseable) are skipped.
	// Objects of Tree not in Inventory have no blocks.
	Unparseable map[uint64]bool
	Tree        *scan.Tree
	Open        map[uint64]bool // inodes open for writing
	// OverQuota (may be nil) reports whether the owner or group of a
	// file is at its quota (Member.overQuota).
	OverQuota func(f *scan.File) bool
	Rules     config.Rules
	// Fold matches the patterns without regard to case
	// (casesensitivity=insensitive|mixed).
	Fold bool
	Now  time.Time
	// InventoryStart is when the inventory began. Files changed since then
	// may no longer match it (or the inode may have been reused) and wait
	// for the next run.
	InventoryStart time.Time
	// Record fills Selection.SkippedFiles.
	Record bool
	// Shared (may be nil) tells which blocks are shared with a clone
	// origin or a snapshot: never rewritten.
	Shared *Shared
	// SkipCloned: zfs rewrite runs with -C, block-cloned blocks stay
	// where they are (SkipBlockCloned).
	SkipCloned bool
	// Target (move runs): per tree position the index of the
	// target covering the file, -1 if none. Files outside the targets
	// are not looked at; those inside ignore min_age, the size rules
	// and the keep list. nil: a night run.
	Target []int32
	// ToSSD: the targets go to the SSD (their HDD blocks become
	// Correct candidates with Why WhyToSSD); else to the HDDs.
	ToSSD bool
	// Kept (night runs): per tree position the keep entry covering the
	// file, -1 if none; nil: no entry for this member. KeptPin reports
	// whether an entry is a pin (nil: none is).
	Kept    []int32
	KeptPin func(int) bool
	// Pin (night runs): per tree position the pin covering the file, -1
	// if none; nil: none.
	Pin []int32

	src *source // of the candidates
}

func (in *Input) show(rel string) string {
	if in.Show == nil {
		return rel
	}
	return in.Show(rel)
}

// patternPaths returns the paths of f as the patterns see them.
func (in *Input) patternPaths(f *scan.File) []string {
	if in.Base == "" {
		return f.Paths
	}
	ps := make([]string, len(f.Paths))
	for i, p := range f.Paths {
		ps[i] = path.Join(in.Base, p)
	}
	return ps
}

// candidate builds a candidate of the member of in from file f at
// position pos of in.Tree.
func (in *Input) candidate(f *scan.File, pos int, ext []zfs.Extent) Candidate {
	c := candidate(f, ext)
	c.Member = in.Member
	if in.src == nil || in.src.tree != in.Tree {
		in.src = &source{tree: in.Tree, show: in.Show}
	}
	c.Rel, c.src, c.pos = "", in.src, int32(pos)
	return c
}

// Select applies the selection rules to one member.
func Select(in Input) Selection {
	s := Selection{Skipped: map[Reason]*Tally{}}
	s.add(in)
	s.sort()
	return s
}

// add selects the files of one more member into s.
func (s *Selection) add(in Input) {
	minAge := time.Duration(in.Rules.MinAge)
	if s.PinnedCounts == nil {
		s.PinnedCounts = make([]int, len(in.Rules.Pinned))
	}
	future := in.Now.Add(FutureSlack)
	// Room for every file with blocks on the SSD: growing the list by
	// appending would copy it again and again.
	n := 0
	for _, fm := range in.Inventory {
		if slices.ContainsFunc(fm.Extents, func(e zfs.Extent) bool { return e.Class == zfs.ClassSSD }) {
			n++
		}
	}
	s.Move = slices.Grow(s.Move, n)
	for i, f := range in.Tree.All() {
		ino := f.Ino
		var tt *TargetTally
		if in.Target != nil {
			ti := in.Target[i]
			if ti < 0 {
				continue // not a target of this move
			}
			tt = s.target(int(ti))
			tt.Files++
		}
		if in.Unparseable[ino] {
			s.skip(SkipUnparseable, uint64(f.Size), f, &in)
			if tt != nil {
				tt.skipOther(SkipUnparseable)
			}
			continue
		}
		// Not in the inventory: no blocks (holes, embedded data, empty).
		fm, _ := in.Inventory.get(ino)
		if in.Embedded.has(i) {
			s.SSDBytes += uint64(max(f.Size, 0))
			s.inMetadata(&in, f, tt)
			continue
		}
		// A time in the future (the clock went back: RTC, NTP step,
		// restored VM; zfs receive from a host with a fast clock; touch
		// -d) says nothing: a ctime there is no change, an age there
		// is not young, or the file would never move.
		age, _ := f.Age()
		ageFuture := age.After(future)
		if ageFuture {
			s.FutureAge++
			if len(s.FutureFirst) < 3 {
				s.FutureFirst = append(s.FutureFirst, in.show(f.Paths[0]))
			}
		}
		changed := !f.Ctime.After(future) && !f.Ctime.Before(in.InventoryStart)
		// ssd: the SSD extents that may move; hdd: the HDD extents
		// that may come back. Blocks shared with a clone origin or a
		// snapshot stay where they are either way.
		var ssd, hdd []zfs.Extent
		var ssdBytes, allSSD, allHDD, unknown uint64
		anyHDD := in.HDDOnly.has(i)
		var shared map[Reason]uint64
		for _, e := range fm.Extents {
			why := in.Shared.why(e.Birth)
			if why == "" && e.Cloned && in.SkipCloned {
				why = SkipBlockCloned
			}
			if e.Class == zfs.ClassUnknown {
				unknown += e.Length
				continue
			}
			if e.Class == zfs.ClassSSD {
				allSSD += e.Length
				if why != "" {
					if shared == nil {
						shared = map[Reason]uint64{}
					}
					shared[why] += e.Length
					continue
				}
				ssd = append(ssd, e)
				ssdBytes += e.Length
				continue
			}
			anyHDD = true
			allHDD += e.Length
			if why == "" {
				hdd = append(hdd, e)
			}
		}
		if in.HDDOnly.has(i) {
			allHDD = uint64(max(f.Size, 0))
		}
		s.SSDBytes += allSSD
		s.HDDBytes += allHDD
		paths := in.patternPaths(f)
		pinned := countPinned(in.Rules.Pinned, in.Fold, paths, s.PinnedCounts)
		young := !ageFuture && minAge > 0 && in.Now.Sub(age) < minAge
		overQuota := in.OverQuota != nil && in.OverQuota(f)
		// zfs rewrite cannot write such a file: no correction either.
		stuck := f.Immutable || f.AppendOnly || overQuota
		if tt != nil {
			tt.SSD += allSSD + unknown
			if in.HDDOnly.has(i) {
				tt.HDD += uint64(max(f.Size, 0))
			} else {
				for _, e := range fm.Extents {
					if e.Class == zfs.ClassHDD {
						tt.HDD += e.Length
					}
				}
			}
			if in.ToSSD {
				s.addToSSD(&in, f, i, tt, hdd, fm.Extents, changed, unknown > 0, stuck, in.Open[ino])
				continue
			}
			// Only a file with something to move is "moved anyway".
			if young && len(ssd) > 0 {
				tt.Young++
			}
		}
		// A move run (to the HDDs) ignores min_age, the size rules and
		// the keep list for its targets.
		kept := -1
		if tt != nil {
			young = false
		} else if in.Kept != nil {
			kept = int(in.Kept[i])
		}
		if kept >= 0 {
			s.keptPlaced(kept, allSSD+unknown, allHDD)
		}

		// Correction: blocks of pinned files (rules.pinned or a pin) on
		// the HDDs. Also for files
		// open for writing (the correction needs no window) and files
		// changed since the inventory: the correction run reads their
		// placement again (Recheck), so a file written all the time does
		// not keep its HDD blocks for good.
		// Young files are not corrected here: every HDD block the
		// inventory sees was born before tonight's windows, and the
		// pre-night HDD blocks of a young file stay on the HDDs (the
		// correction run brings back only window blocks, by the rest of
		// the file).
		keepPin := in.Pin != nil && in.Pin[i] >= 0
		if (pinned || keepPin) && len(hdd) > 0 && !stuck && tt == nil {
			c := in.candidate(f, i, hdd)
			c.Why = SkipPinned
			c.Recheck = changed
			s.Correct = append(s.Correct, c)
		}

		if allSSD == 0 && unknown == 0 {
			if anyHDD {
				s.OnHDD.add(0)
				if tt != nil {
					tt.Already++
				}
			}
			continue
		}
		other := func(r Reason) {
			s.skip(r, allSSD, f, &in)
			if tt != nil {
				tt.skipOther(r)
			}
		}
		switch {
		case changed:
			other(SkipChanged)
		case in.Tree.LinkUnread(ino):
			other(SkipLinkUnread)
		case unknown > 0:
			s.Indirect.add(allSSD + unknown)
			other(SkipIndirect)
		case pinned:
			s.skip(SkipPinned, allSSD, f, &in)
			if tt != nil {
				tt.Pinned++
			}
		case f.Immutable:
			other(SkipImmutable)
		case f.AppendOnly:
			other(SkipAppendOnly)
		case overQuota:
			other(SkipQuota)
		case kept >= 0:
			r := SkipKept
			if in.KeptPin != nil && in.KeptPin(kept) {
				r = SkipPinnedOnSSD
			}
			s.skip(r, allSSD, f, &in)
			if s.Kept == nil {
				s.Kept = map[int]int{}
			}
			s.Kept[kept]++
		case young:
			s.skip(SkipYoung, allSSD, f, &in)
		case tt == nil && f.Size < int64(in.Rules.MinSize):
			s.skip(SkipSmall, allSSD, f, &in)
		case tt == nil && in.Rules.MaxSize > 0 && f.Size > int64(in.Rules.MaxSize):
			s.skip(SkipLarge, allSSD, f, &in)
		case in.Open[ino]:
			s.skip(SkipOpen, allSSD, f, &in)
			if tt != nil {
				tt.Open++
			}
			if f.Size >= OpenLargeSize {
				s.OpenLarge = append(s.OpenLarge, OpenFile{Member: in.Member, Ino: ino, Path: in.show(f.Paths[0]), Size: f.Size})
			}
		default:
			for _, r := range []Reason{SkipSharedClone, SkipSharedSnapshot, SkipBlockCloned} {
				if b := shared[r]; b > 0 {
					s.addShared(r, b)
				}
			}
			if tt != nil {
				for _, b := range shared {
					tt.Shared += b
				}
			}
			if ssdBytes == 0 {
				r := SkipSharedSnapshot
				switch {
				case shared[SkipSharedClone] > 0:
					r = SkipSharedClone
				case shared[SkipSharedSnapshot] == 0:
					r = SkipBlockCloned
				}
				if tt != nil {
					tt.skipOther(r)
				}
				s.skip(r, allSSD, f, &in)
				continue
			}
			// The whole file only if nothing of it must stay: with
			// shared blocks always by ranges (no -S). A
			// whole-file call only if the SSD extents cover the file
			// from 0 to its end (no holes, nothing on the HDDs), or
			// for too many scattered ranges of a file with nothing on
			// the HDDs (only holes between them): a whole-file call
			// would rewrite HDD blocks too – shared with a clone
			// origin or a snapshot, or block-cloned, they would be
			// stored a second time, and Growth would not count them
			// A sparse file is moved by its
			// extents, so it costs windows and counts by its data, not
			// by its size.
			var c Candidate
			switch {
			case len(shared) == 0 && !anyHDD && covers(ssd, f.Size):
				c = in.candidate(f, i, nil)
				c.Bytes = uint64(f.Size)
			case len(shared) == 0 && !anyHDD && len(ssd) > MaxRanges:
				c = in.candidate(f, i, nil)
				c.Data = dataRanges(fm.Extents, f.Size)
				c.Bytes = rangeBytes(c.Data)
			default:
				c = in.candidate(f, i, ssd)
			}
			c.OnSSD = allSSD
			c.Growth, c.Cloned = growth(ssd, f.Size, in.Shared.newestTxg())
			if tt != nil {
				tt.Move.add(c.Bytes)
				c.tgt = in.Target[i]
			}
			s.Move = append(s.Move, c)
		}
	}
}

// inMetadata counts file f, whose data lies in block pointers: on the
// SSD for good. A move to the SSD finds it there already; elsewhere it
// is a skip without SSD bytes, so the totals of blocks stay as they are.
func (s *Selection) inMetadata(in *Input, f *scan.File, tt *TargetTally) {
	switch {
	case tt == nil:
		s.skip(SkipInMetadata, 0, f, in)
	case in.ToSSD:
		tt.Already++
	default:
		tt.Metadata++
		s.skip(SkipInMetadata, 0, f, in)
	}
}

// addToSSD selects file f (position pos) of a target of move --to
// ssd: its HDD blocks that may move (hdd: not shared with a
// clone origin or, with snapshot_shared: skip, a snapshot) become a
// Correct candidate with Why WhyToSSD, rewritten without a window like
// a correction. Files changed since the inventory, with blocks on a
// removed vdev, that zfs rewrite can never write (stuck) or open for
// writing are skipped; pinned and young files are moved like any other.
func (s *Selection) addToSSD(in *Input, f *scan.File, pos int, tt *TargetTally, hdd, ext []zfs.Extent, changed, unknown, stuck, open bool) {
	var hddBytes, shared uint64
	for _, e := range ext {
		if e.Class == zfs.ClassHDD {
			hddBytes += e.Length
		}
	}
	for _, e := range hdd {
		hddBytes -= min(hddBytes, e.Length)
	}
	shared = hddBytes // HDD bytes that must stay
	tt.Shared += shared
	ssdOf := func() uint64 {
		var n uint64
		for _, e := range ext {
			if e.Class == zfs.ClassSSD {
				n += e.Length
			}
		}
		return n
	}
	switch {
	case len(hdd) == 0 && !in.HDDOnly.has(pos):
		if shared > 0 {
			tt.skipOther(SkipSharedSnapshot)
			s.skip(SkipSharedSnapshot, 0, f, in)
		} else if ssdOf() > 0 || unknown {
			tt.Already++
		}
		return
	case changed:
		tt.skipOther(SkipChanged)
		s.skip(SkipChanged, 0, f, in)
		return
	case unknown:
		tt.skipOther(SkipIndirect)
		s.Indirect.add(0)
		s.skip(SkipIndirect, 0, f, in)
		return
	case f.Immutable:
		tt.skipOther(SkipImmutable)
		s.skip(SkipImmutable, 0, f, in)
		return
	case f.AppendOnly:
		tt.skipOther(SkipAppendOnly)
		s.skip(SkipAppendOnly, 0, f, in)
		return
	case stuck:
		tt.skipOther(SkipQuota)
		s.skip(SkipQuota, 0, f, in)
		return
	case open:
		tt.Open++
		s.skip(SkipOpen, 0, f, in)
		return
	}
	c := in.candidate(f, pos, hdd)
	c.Why = WhyToSSD
	c.Growth, _ = growth(hdd, f.Size, in.Shared.newestTxg())
	if c.Bytes == 0 {
		// Only blocks beyond the end of the file: nothing to rewrite.
		tt.Already++
		return
	}
	tt.Move.add(c.Bytes)
	c.tgt = in.Target[pos]
	s.Correct = append(s.Correct, c)
}

// growth returns the bytes of the SSD extents to move (clamped to the
// file) that stay allocated after the move: born at or before the
// newest snapshot (snapTxg, 0: none) or block-cloned;
// and of those the cloned ones.
func growth(ssd []zfs.Extent, size int64, snapTxg uint64) (grow, cloned uint64) {
	for _, e := range ssd {
		if size <= 0 || e.Offset >= uint64(size) {
			continue
		}
		n := min(e.Length, uint64(size)-e.Offset)
		if e.Cloned {
			cloned += n
		}
		if e.Cloned || snapTxg > 0 && e.Birth <= snapTxg {
			grow += n
		}
	}
	return grow, cloned
}

// addShared counts a file with b shared bytes on the SSD.
func (s *Selection) addShared(r Reason, b uint64) {
	if s.Shared == nil {
		s.Shared = map[Reason]*Tally{}
	}
	t := s.Shared[r]
	if t == nil {
		t = &Tally{}
		s.Shared[r] = t
	}
	t.add(b)
}

// sort orders the lists: moves oldest mtime first, corrections by
// member and inode, skips by path.
func (s *Selection) sort() {
	sort.Slice(s.Move, func(i, j int) bool {
		a, b := &s.Move[i], &s.Move[j]
		if a.ageSec != b.ageSec || a.ageNs != b.ageNs {
			return a.ageSec < b.ageSec || a.ageSec == b.ageSec && a.ageNs < b.ageNs
		}
		if a.Member != b.Member {
			return a.Member < b.Member
		}
		return a.Ino < b.Ino
	})
	sort.Slice(s.Correct, func(i, j int) bool {
		if s.Correct[i].Member != s.Correct[j].Member {
			return s.Correct[i].Member < s.Correct[j].Member
		}
		return s.Correct[i].Ino < s.Correct[j].Ino
	})
	sort.Slice(s.SkippedFiles, func(i, j int) bool { return s.SkippedFiles[i].Rel < s.SkippedFiles[j].Rel })
}

// covers reports whether the extents (sorted by offset) cover [0, size)
// without a gap.
func covers(ext []zfs.Extent, size int64) bool {
	var end uint64
	for _, e := range ext {
		if e.Offset > end {
			return false
		}
		end = max(end, e.Offset+e.Length)
	}
	return end >= uint64(max(size, 0))
}

// dataRanges returns the extents (sorted by offset) as ranges, clamped
// to the file and merged where they touch: where a whole-file rewrite
// writes data (zfs rewrite skips holes).
func dataRanges(ext []zfs.Extent, size int64) []zfs.Range {
	var out []zfs.Range
	for _, e := range ext {
		if size <= 0 || e.Offset >= uint64(size) {
			continue
		}
		n := min(e.Length, uint64(size)-e.Offset)
		if k := len(out) - 1; k >= 0 && out[k].Offset+out[k].Length == e.Offset {
			out[k].Length += n
			continue
		}
		out = append(out, zfs.Range{Offset: e.Offset, Length: n})
	}
	return out
}

func rangeBytes(rs []zfs.Range) uint64 {
	var n uint64
	for _, r := range rs {
		n += r.Length
	}
	return n
}

func candidate(f *scan.File, ext []zfs.Extent) Candidate {
	c := Candidate{Ino: f.Ino, Rel: f.Paths[0], Size: f.Size, Blksize: f.Blksize}
	age, _ := f.Age()
	c.SetTimes(age, f.Ctime)
	for _, e := range ext {
		// Never past the end of the file: the last block may reach
		// beyond it. zfs rewrite extends a range to whole blocks anyway.
		if f.Size <= 0 || e.Offset >= uint64(f.Size) {
			continue
		}
		n := min(e.Length, uint64(f.Size)-e.Offset)
		c.Ranges = append(c.Ranges, zfs.Range{Offset: e.Offset, Length: n})
		c.Bytes += n
	}
	return c
}
