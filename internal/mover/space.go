package mover

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/zfs"
)

// The space guard: a move frees the
// SSD copy of a block only if nothing else holds it. Blocks shared with
// a snapshot (born at or before the newest one) or block-cloned (without
// -C) stay allocated, the HDD copy comes on top. That growth counts
// against the quota of the member and of every ancestor (`available`,
// applications get EDQUOT once it is used up) and against the pool. And
// every moved byte needs room on the HDDs. The plan keeps the moves in
// their order (oldest first) as long as they fit and leaves the rest on
// the SSD (skip reason no_space) – a cut, not a skip of the whole
// member: what fits still moves, smaller files later in the list may
// still fit.

// SlopShiftParam is the module parameter of the pool's slop space
// (spa_slop_shift, default 5: 1/32 of the pool).
const SlopShiftParam = "spa_slop_shift"

// Margins the space guard keeps free: 5 % of the room, at least
// minDatasetMargin under a quota (applications must still be able to
// write) and hddMargin on the HDDs.
const (
	marginPct        = 5
	minDatasetMargin = 16 << 20
	minHDDMargin     = 1 << 30
)

// margin returns what the guard keeps free of room bytes.
func margin(room, minimum uint64) uint64 {
	return max(room*marginPct/100, minimum)
}

// hddMargin returns what the guard keeps free of free bytes on HDDs of
// size bytes (the normal class): 5 %, at least 1 GiB, but on HDDs below
// 32 GiB at least 1/32 of their size only (a
// fixed 1 GiB left a pool of 2 × 700 MiB HDDs nothing to move at all;
// 1/32 is the default slop space ZFS keeps on top, so a small pool keeps
// about twice its slop free). Size 0 (unknown): the 5 % alone.
func hddMargin(free, size uint64) uint64 {
	return margin(free, min(minHDDMargin, size>>5))
}

// slop returns the pool's slop space for a normal class of size bytes
// (spa_get_slop_space, 2.4.4: size >> shift, at most 128 GiB, at least
// min(size/2, 128 MiB)).
func slop(size uint64, shift uint) uint64 {
	s := min(size>>shift, 128<<30)
	return max(s, min(size>>1, 128<<20))
}

// slopShift reads SlopShiftParam (default 5).
func slopShift(read func(string) (string, error)) uint {
	if read != nil {
		if s, err := read(SlopShiftParam); err == nil {
			if v, err := strconv.ParseUint(s, 10, 8); err == nil && v > 0 && v < 63 {
				return uint(v)
			}
		}
	}
	return 5
}

// Room is the space a member of a tree can grow by (Member.Room).
type Room struct {
	// Avail is `available` without a refquota that binds: a refquota
	// limits `referenced`, which a move does not change (measured
	// on ZFS 2.4.4); -1 if unknown.
	Avail int64
	// Why names the limit: "quota of tank/a (45.0 MiB)", or "pool".
	Why string
}

// propInt parses a numeric property (zfs get -p); ok is false for "-"
// and garbage.
func propInt(p map[string]zfs.Prop, name string) (int64, bool) {
	v, err := strconv.ParseInt(p[name].Value, 10, 64)
	return v, err == nil
}

// RoomOf returns the room of the filesystem name of tree t: its
// `available`, or, if its own refquota is what limits that, the room
// of its parent (if in the tree) bounded by its own quota. Unknown
// (Avail -1) if the properties are missing.
func RoomOf(t *zfs.Tree, name string) Room {
	byName := map[string]map[string]zfs.Prop{}
	for _, n := range t.Filesystems {
		byName[n.Name] = n.Props
	}
	var room func(name string) Room
	room = func(name string) Room {
		p := byName[name]
		avail, ok := propInt(p, "available")
		if !ok {
			return Room{Avail: -1}
		}
		r := Room{Avail: avail, Why: "available space of " + name}
		if q, ok := propInt(p, "quota"); ok && q > 0 {
			if used, ok := propInt(p, "used"); ok && q-used <= avail {
				r.Why = fmt.Sprintf("quota of %s (%s)", name, HumanBytes(uint64(q)))
			}
		}
		rq, _ := propInt(p, "refquota")
		ref, _ := propInt(p, "referenced")
		if rq <= 0 || rq-ref > avail {
			return r
		}
		// The refquota binds: the room for growth is what the quotas
		// above allow.
		i := strings.LastIndexByte(name, '/')
		if i < 0 || byName[name[:i]] == nil {
			return r // the parent is not known: the lower value, safe
		}
		pr := room(name[:i])
		if pr.Avail < 0 {
			return r
		}
		if q, ok := propInt(p, "quota"); ok && q > 0 {
			if used, ok := propInt(p, "used"); ok && q-used < pr.Avail {
				return Room{Avail: max(q-used, 0), Why: fmt.Sprintf("quota of %s (%s)", name, HumanBytes(uint64(q)))}
			}
		}
		return pr
	}
	return room(name)
}

// Cut is what the space guard left on the SSD.
type Cut struct {
	Files int
	Bytes uint64 // SSD bytes of the files left out
	// Need is the growth the files left out would have added, HDD the
	// bytes they would have written to the HDDs.
	Need, HDD uint64
	// Limits name the limits that were reached, with their numbers.
	Limits []string
	// HDDLimit: the free HDD space was a limit; GrowthLimit: the room of
	// a member (quota, available) was one – reached only by data stored
	// a second time (snapshots, block clones). The warning and its fixes
	// follow the limits reached.
	HDDLimit, GrowthLimit bool
	// ToSSD: the cut of a move --target ssd (guardSSD); Bytes are then
	// the HDD bytes left there.
	ToSSD bool
}

// SpaceCutMsg is the warning about a cut by the room of a member: data
// shared with snapshots or block clones grows the dataset.
const SpaceCutMsg = "not enough space to move everything: moving data shared with snapshots or block clones stores it a " +
	"second time (the old copy stays until the snapshots are destroyed); files that do not fit stay on the SSD tonight"

// HDDCutMsg is the warning about a cut by the free HDD space alone.
const HDDCutMsg = "not enough free space on the HDDs to move everything: files that do not fit stay on the SSD tonight"

// SpaceCutFix returns the suggested commands for a cut of dataset.
func SpaceCutFix(dataset string) []string {
	return []string{
		"zfs list -t snapshot -o name,used,creation -s creation -r " + shell.Quote(dataset) + "   # destroy old snapshots (zfs destroy <snapshot>)",
		"zfs set quota=<more> <dataset>   # or raise the quota that is reached",
		"rules.snapshot_shared: skip   # in the config: leave data shared with snapshots on the SSD",
	}
}

// HDDCutFix returns the suggested command for a cut by the HDD space of
// pool.
func HDDCutFix(pool string) string {
	return "zpool list -v " + shell.Quote(pool) + "   # free space on the HDDs: delete data or old snapshots, or add HDDs"
}

// guardSpace cuts p.Selection.Move to what fits (see above).
// p.HDDFree is the free space of the pool's normal class after the slop
// space (-1: unknown), committed what earlier plans of the pool in this
// run will use (HDD bytes and growth); it is updated.
func (p *Plan) guardSpace(committed *spaceUse, record bool) {
	s := &p.Selection
	if len(s.Move) == 0 {
		return
	}
	type budget struct {
		left  int64
		known bool
		why   string
	}
	budgets := make([]budget, len(p.Members))
	for i, m := range p.Members {
		if m.Room.Avail < 0 {
			continue
		}
		room := max(m.Room.Avail-int64(committed.growth), 0)
		budgets[i] = budget{left: room - int64(margin(uint64(room), minDatasetMargin)), known: true,
			why: fmt.Sprintf("%s: %s available, %s kept free", m.Room.Why, HumanBytes(uint64(room)),
				HumanBytes(margin(uint64(room), minDatasetMargin)))}
	}
	// The members whose quota a move in member i counts against: i and
	// its ancestors in the tree.
	chain := make([][]int, len(p.Members))
	for i, m := range p.Members {
		for j, a := range p.Members {
			if j == i || strings.HasPrefix(m.Name, a.Name+"/") {
				chain[i] = append(chain[i], j)
			}
		}
	}
	hddLeft := int64(-1)
	hddWhy := ""
	if p.HDDFree >= 0 {
		free := max(p.HDDFree-int64(committed.hdd), 0)
		m := hddMargin(uint64(free), p.HDDSize)
		hddLeft = free - int64(m)
		hddWhy = fmt.Sprintf("HDD space of pool %s: %s free after the slop space, %s kept free", p.Pool,
			HumanBytes(uint64(free)), HumanBytes(m))
	}
	cut := &Cut{}
	limits := map[string]bool{}
	keep := s.Move[:0]
	for _, c := range s.Move {
		fits := true
		if hddLeft >= 0 && int64(c.Bytes) > hddLeft {
			fits = false
			limits[hddWhy] = true
			cut.HDDLimit = true
		}
		if c.Growth > 0 {
			for _, j := range chain[c.Member] {
				if b := budgets[j]; b.known && int64(c.Growth) > b.left {
					fits = false
					limits[b.why] = true
					cut.GrowthLimit = true
				}
			}
		}
		if !fits {
			cut.Files++
			cut.Bytes += c.OnSSD
			cut.Need += c.Growth
			cut.HDD += c.Bytes
			s.skipCandidate(&c, SkipSpace, record)
			continue
		}
		if hddLeft >= 0 {
			hddLeft -= int64(c.Bytes)
		}
		for _, j := range chain[c.Member] {
			budgets[j].left -= int64(c.Growth)
		}
		committed.hdd += c.Bytes
		committed.growth += c.Growth
		keep = append(keep, c)
	}
	s.Move = keep
	if cut.Files > 0 {
		for l := range limits {
			cut.Limits = append(cut.Limits, l)
		}
		slices.Sort(cut.Limits)
		s.Cut = cut
	}
}

// spaceUse is what the plans of one pool in this run will use: bytes
// written to the HDDs and growth (Env.committed).
type spaceUse struct {
	hdd, growth uint64
	ssd         uint64 // bytes move --target ssd writes to the special class
}

// minSSDMargin is what guardSSD keeps free below the special class's
// data limit at least.
const minSSDMargin = 16 << 20

// SSDCutMsg is the warning when move --target ssd does not fit:
// above the data limit of the special class the rewrites
// would land on the HDDs again.
const SSDCutMsg = "not enough room on the SSD for everything: above the special vdev's data limit zfs rewrite writes to the HDDs; " +
	"files that do not fit are not moved"

// guardSSD cuts the candidates of move --target ssd (Selection.Correct,
// Why WhyToSSD) to what fits: below the data limit of the
// special class (size × (100 − reserve) %) less a margin
// (5 %, at least 16 MiB), and, for data shared with a snapshot (stored a
// second time), the room of the member and its ancestors like
// guardSpace. The list keeps its order; what does not fit is skipped
// with no_space and Selection.Cut names the limits with their numbers.
func (p *Plan) guardSSD(committed *spaceUse, record bool) {
	s := &p.Selection
	if len(s.Correct) == 0 {
		return
	}
	sp := p.SpecialSpace
	ssdLeft := int64(-1)
	ssdWhy := ""
	if sp.Size > 0 {
		room := int64(sp.DataLimit()) - int64(sp.Alloc) - int64(committed.ssd)
		room = max(room, 0)
		m := margin(uint64(room), minSSDMargin)
		ssdLeft = room - int64(m)
		ssdWhy = fmt.Sprintf("special vdev of pool %s: %s used of %s, data limit %s (%s=%g), %s kept free", p.Pool,
			HumanBytes(sp.Alloc), HumanBytes(sp.Size), HumanBytes(sp.DataLimit()), ReserveParam, sp.ReservePct, HumanBytes(m))
	}
	budgets := make([]int64, len(p.Members))
	known := make([]bool, len(p.Members))
	whys := make([]string, len(p.Members))
	for i, m := range p.Members {
		if m.Room.Avail < 0 {
			continue
		}
		room := max(m.Room.Avail-int64(committed.growth), 0)
		budgets[i], known[i] = room-int64(margin(uint64(room), minDatasetMargin)), true
		whys[i] = fmt.Sprintf("%s: %s available, %s kept free", m.Room.Why, HumanBytes(uint64(room)),
			HumanBytes(margin(uint64(room), minDatasetMargin)))
	}
	cut := &Cut{}
	limits := map[string]bool{}
	keep := s.Correct[:0]
	for _, c := range s.Correct {
		if c.Why != WhyToSSD {
			keep = append(keep, c)
			continue
		}
		fits := true
		if ssdLeft >= 0 && int64(c.Bytes) > ssdLeft {
			fits = false
			limits[ssdWhy] = true
		}
		var chain []int
		for j, a := range p.Members {
			if j == c.Member || strings.HasPrefix(p.Members[c.Member].Name, a.Name+"/") {
				chain = append(chain, j)
			}
		}
		if c.Growth > 0 {
			for _, j := range chain {
				if known[j] && int64(c.Growth) > budgets[j] {
					fits = false
					limits[whys[j]] = true
				}
			}
		}
		if !fits {
			cut.Files++
			cut.Bytes += c.Bytes
			cut.Need += c.Growth
			s.skipCandidate(&c, SkipSpace, record)
			continue
		}
		if ssdLeft >= 0 {
			ssdLeft -= int64(c.Bytes)
		}
		for _, j := range chain {
			budgets[j] -= int64(c.Growth)
		}
		committed.ssd += c.Bytes
		committed.growth += c.Growth
		keep = append(keep, c)
	}
	s.Correct = keep
	if cut.Files > 0 {
		for l := range limits {
			cut.Limits = append(cut.Limits, l)
		}
		slices.Sort(cut.Limits)
		cut.ToSSD = true
		s.Cut = cut
	}
}

// skipCandidate counts a planned move as skipped for r.
func (s *Selection) skipCandidate(c *Candidate, r Reason, record bool) {
	if tt := s.Targets[int(c.tgt)]; tt != nil {
		// The overview of a move counts it as left out, not moved.
		tt.Move.Files--
		tt.Move.Bytes -= c.Bytes
		tt.NoSpace++
	}
	k := c.key()
	if record {
		s.SkippedFiles = append(s.SkippedFiles, FileOutcome{Rel: c.shown(), Size: c.Size, SSD: c.OnSSD, Action: ActSkip, Reason: r.Word(), key: k})
	}
	if s.skippedKeys == nil {
		s.skippedKeys = map[key]bool{}
	}
	s.skippedKeys[k] = true
	t := s.Skipped[r]
	if t == nil {
		t = &Tally{}
		s.Skipped[r] = t
	}
	t.add(c.OnSSD)
}

// logCut writes the warning about the cut of p, if any.
func (e *Env) logCut(p *Plan) {
	c := p.Selection.Cut
	if c == nil {
		return
	}
	if c.ToSSD {
		e.Log.Warn(SSDCutMsg, "dataset", p.Dataset.Name, "files", c.Files, "hdd_bytes", HumanBytes(c.Bytes),
			"limits", strings.Join(c.Limits, "; "), "fix", PinnedFixes[0])
		return
	}
	// The message and the fixes follow the limits reached: the HDD space
	// alone has nothing to do with snapshots.
	msg := HDDCutMsg
	attrs := []any{"dataset", p.Dataset.Name, "files", c.Files, "ssd_bytes", HumanBytes(c.Bytes)}
	if c.GrowthLimit {
		msg = SpaceCutMsg
		attrs = append(attrs, "needed", HumanBytes(c.Need))
	}
	attrs = append(attrs, "limits", strings.Join(c.Limits, "; "))
	if c.HDDLimit {
		attrs = append(attrs, "fix", HDDCutFix(p.Pool))
	}
	if c.GrowthLimit {
		for _, f := range SpaceCutFix(p.Dataset.Name) {
			attrs = append(attrs, "fix", f)
		}
	}
	e.Log.Warn(msg, attrs...)
}

// SpaceNoteMsg is the note of check and the plan about a member with
// snapshots and little room.
const SpaceNoteMsg = "space guard: moving data shared with snapshots stores it a second time, and this tree member has " +
	"less room than it references; the mover moves only what fits and warns when it leaves files on the SSD"

// SpaceNote returns the note about member m of a tree if it has
// snapshots and its room (less the margin) is below what it references
// (the most a move could add), nil otherwise. check (fast, without the
// inventory) and every plan report it.
func SpaceNote(t *zfs.Tree, member string, sh *Shared) *Note {
	if sh == nil || sh.Snapshots == 0 || sh.Mode == config.SnapshotSkip {
		return nil
	}
	room := RoomOf(t, member)
	var props map[string]zfs.Prop
	for _, n := range t.Filesystems {
		if n.Name == member {
			props = n.Props
		}
	}
	ref, ok := propInt(props, "referenced")
	if room.Avail < 0 || !ok || ref <= 0 {
		return nil
	}
	free := room.Avail - int64(margin(uint64(room.Avail), minDatasetMargin))
	if free >= ref {
		return nil
	}
	return &Note{SpaceNoteMsg, []any{"member", member, "referenced", HumanBytes(uint64(ref)),
		"room", HumanBytes(uint64(room.Avail)), "limit", room.Why}}
}

// hddSize returns the size of the normal class of vs (deflated, like
// hddFree), 0 if unknown.
func hddSize(vs []zfs.TopVdev) uint64 {
	_, size := zfs.NormalSpace(vs)
	return size
}

// hddFree returns the free space of the normal class of vs after the
// slop space, -1 if vs has no normal vdev with a size.
func hddFree(vs []zfs.TopVdev, read func(string) (string, error)) int64 {
	alloc, size := zfs.NormalSpace(vs)
	if size == 0 {
		return -1
	}
	return max(int64(size)-int64(alloc)-int64(slop(size, slopShift(read))), 0)
}
