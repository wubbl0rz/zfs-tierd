package mover

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/pve"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// Env is what the mover talks to.
type Env struct {
	ZFS *zfs.Client
	// Rewriter runs the rewrite ioctls (nil: rewrite.Runner, a child
	// process of our own binary).
	Rewriter Rewriter
	Log      *slog.Logger
	ProcRoot string // "/proc": running zfs send processes (scan.Sends)
	// PVERoot is where the Proxmox config is read (pve.Read, "/";
	// "": none), read once per Env.
	PVERoot string
	// SendExe is the zfs binary whose processes count as zfs send ("":
	// the one zfs commands run, zfs.Path).
	SendExe string
	// OpenProbe finds the files open for writing (nil: a read-lease
	// probe of each file, leaseProbe).
	OpenProbe OpenProbe
	// KernelShares lists the paths kernel file servers export whose
	// writers are invisible (scan.KernelShares; nil: none). Every plan
	// logs a note for those in its tree.
	KernelShares func() []scan.KernelShare
	Now          func() time.Time
	// Sleep waits d or until ctx is done.
	Sleep func(ctx context.Context, d time.Duration) error
	// RecordFiles keeps a per-file record: the skipped files of a plan
	// (Selection.SkippedFiles) and the outcome of every file of a run
	// (Result.Files). Off by default to keep memory low on big datasets.
	RecordFiles bool
	// Safety: filesystems where zfs rewrite has no effect, or that are
	// encrypted while -P is forced, are refused; encrypted ones never get
	// -P.
	Safety Safety
	// MountInfo is the mount table the mountpoint of every member is
	// checked against (scan.CheckMount); "" skips the
	// check (unit tests on plain directories).
	MountInfo string
	// ModuleParam reads a zfs module parameter (SysModuleParam); nil:
	// defaults (unit tests).
	ModuleParam func(name string) (string, error)
	// KstatDir holds the per-pool txg history (zfs.SyncedTxg) read for
	// the night start txg; "" uses the highest birth txg of the
	// inventory instead (unit tests).
	KstatDir string
	// Datasets are the enabled datasets of the run. The inventory reads
	// a whole pool (zdb -bbbbb), so MakePlan plans every dataset of the
	// pool of its dataset at once and hands out the others' plans when
	// they are asked for. Empty: one dataset at a time.
	Datasets []config.Dataset
	// StateDir holds the state of large files open for writing over the
	// nights; "" keeps nothing. SaveOpen stores it (run,
	// daemon; a dry run only reads it).
	StateDir string
	SaveOpen bool
	// Emergency makes the run an emergency run: oldest files
	// first, up to a budget; nil for every other run.
	Emergency *Emergency
	// Target makes the run a move (zfs-tierd move): only the
	// files of its targets are selected, to the HDDs or to the SSD.
	Target *Target
	// explain marks the files of an explain run (Explain): its items
	// only name files, the plan is a night's; nil otherwise.
	explain *Target
	// walk scans a member (nil: scan.WalkChanged); explain of one file
	// scans only that file.
	walk func(m *Member, since time.Time) (*scan.Tree, error)
	// keep is the keep list (StateDir, read once per Env).
	keep     []KeepEntry
	keepRead bool
	// PruneKeep: the run holds the mover lock and applies the keep list
	// (runs, the daemon): RefreshKeep removes the entries whose target is
	// gone and records where the files of the others are.
	PruneKeep bool
	// keepPlaces maps the dataset GUIDs of a pool's filesystems to where
	// they are (nil: KeepPlaces).
	keepPlaces func(ctx context.Context, pool string) (map[uint64]KeepPlace, error)
	pveConf    *pve.Config
	pveRead    bool
	// pending holds the plans made ahead (or why they failed), by
	// dataset; planned the datasets planned in this run; committed what
	// the plans of each pool will use (space guard).
	pending   map[string]pendingPlan
	planned   map[string]bool
	committed map[string]*spaceUse
	// estimated is what the estimates of each pool's plans took
	// (Estimate), apart from committed.
	estimated map[string]*spaceUse
}

// pendingPlan is a plan made with another dataset of the same pool,
// waiting for its turn (Env.Datasets).
type pendingPlan struct {
	p   *Plan
	err error
}

// defaultMountInfo is Env.MountInfo of NewEnv; unit tests clear it.
var defaultMountInfo = scan.MountInfo

// defaultKstatDir is Env.KstatDir of NewEnv; unit tests clear it.
var defaultKstatDir = zfs.KstatDir

// NewEnv returns an Env for the real system.
// Rewriter rewrites files (rewrite.Runner): one outcome per file of req,
// Done false for those not reached; cancelling ctx kills the rewrite.
type Rewriter interface {
	Run(ctx context.Context, req rewrite.Request) ([]rewrite.Outcome, error)
}

func NewEnv(c *zfs.Client, log *slog.Logger) *Env {
	return &Env{ZFS: c, Log: log, ProcRoot: systemProcRoot, PVERoot: systemPVERoot, OpenProbe: defaultOpenProbe, Now: time.Now, Sleep: sleepCtx, MountInfo: defaultMountInfo, KstatDir: defaultKstatDir,
		ModuleParam: SysModuleParam, KernelShares: systemKernelShares}
}

// systemProcRoot and systemKernelShares are NewEnv's defaults; unit
// tests replace them (TestMain), so they never see the real processes.
var (
	systemProcRoot     = "/proc"
	systemPVERoot      = "/"
	systemKernelShares = func() []scan.KernelShare { return scan.KernelShares(scan.SystemKernelPaths) }
)

// pve returns the Proxmox config (nil: none), read once.
func (e *Env) pve() *pve.Config {
	if !e.pveRead {
		e.pveRead = true
		e.pveConf = pve.Read(e.PVERoot)
	}
	return e.pveConf
}

// CheckMount verifies that the mountpoint of member shows member (a
// filesystem mounted over it would be rewritten in its place); nil if it
// does or Env.MountInfo is empty.
func (e *Env) CheckMount(member, mountpoint string) error {
	if e.MountInfo == "" {
		return nil
	}
	return MountCheck(e.MountInfo, member, mountpoint)
}

// MountCheck is scan.CheckMount with an error that reads as the reason
// of a skipped member.
func MountCheck(mountinfo, member, mountpoint string) error {
	err := scan.CheckMount(mountinfo, mountpoint, member)
	var me *scan.MountError
	if err == nil || errors.As(err, &me) {
		return err
	}
	return fmt.Errorf("cannot verify what is mounted on %s: %w", mountpoint, err)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// SkipError means a dataset is skipped for this run; not a failure of the
// tool (locked, not mounted, ...).
type SkipError struct {
	Status string // one word for a status column: locked, unmounted, skipped
	Reason string
	Fix    string // suggested command, "" if none
	// Members are the members the plan skipped, each with its reason.
	Members []SkippedMember
}

func (e *SkipError) Error() string { return "skipped: " + e.Reason }

// Member is one filesystem of a dataset's tree that the
// mover processes: the configured dataset itself or a descendant that
// inherits its special_small_blocks.
type Member struct {
	Name       string
	GUID       uint64 // dataset GUID, 0 if unknown
	Mountpoint string
	// Base is the mountpoint relative to the root's mountpoint ("" for
	// the root); Below is false if the member is mounted elsewhere. Rule
	// patterns see the paths of a member below the root as Base/path, the
	// paths of other members relative to their own mountpoint.
	Base  string
	Below bool
	// Fold: the filesystem matches names without regard to case
	// (casesensitivity=insensitive|mixed); so do the patterns.
	Fold bool
	Tree *scan.Tree
	// NoPhysical: rewrite without -P although the run uses it (encrypted,
	// Safety.NoPhysical).
	NoPhysical bool
	// Unparseable holds the objects with a block line zdb printed that
	// the inventory did not understand (zfs.Inventory): never moved,
	// never corrected.
	Unparseable map[uint64]bool
	// Shared says which blocks are shared with clone origins or
	// snapshots and must not be rewritten; nil: none.
	Shared *Shared

	// OverQuota lists the users and groups at their quota on the member
	// (zfs.Client.OverQuota): zfs rewrite fails on their files.
	OverQuota []zfs.QuotaUse
	// Room is what the member can grow by (space guard).
	Room Room

	// inv is the placement of the member's files from the inventory
	// until the selection took it: only files with blocks off the HDDs
	// and pinned files (placed); hddOnly marks the others, by
	// tree position.
	inv       Placements
	invSorted bool
	hddOnly   bitset
	// embedded marks, by tree position, the files whose data lies in
	// block pointers (zfs.Want.Embedded); nil if none.
	embedded bitset
	// target (move runs): per tree position the target covering the
	// file, -1 if none; toSSD keeps the placement of every target file
	// (also those entirely on the HDDs). kept (night runs): per tree
	// position the keep entry covering it, -1 if none; pin the pin
	// covering it (Pinned), -1 if none. nil: none.
	target []int32
	toSSD  bool
	kept   []int32
	pin    []int32
	// explain (explain runs): per tree position the item covering the
	// file, -1 if none; explained keeps the placement of those files.
	explain   []int32
	explained []zfs.FileMap
}

// Placements is the inventory of a member's files, sorted by object: a
// slice, not a map.
type Placements []zfs.FileMap

// PlacementsOf sorts the placements of m.
func PlacementsOf(m map[uint64]zfs.FileMap) Placements {
	p := make(Placements, 0, len(m))
	for _, f := range m {
		p = append(p, f)
	}
	slices.SortFunc(p, func(a, b zfs.FileMap) int { return cmpObj(a.Obj, b.Obj) })
	return p
}

func cmpObj(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// get returns the placement of object obj.
func (p Placements) get(obj uint64) (zfs.FileMap, bool) {
	i, ok := slices.BinarySearchFunc(p, obj, func(f zfs.FileMap, o uint64) int { return cmpObj(f.Obj, o) })
	if !ok {
		return zfs.FileMap{}, false
	}
	return p[i], true
}

// bitset is a set of small non-negative integers.
type bitset []uint64

func (b bitset) has(i int) bool { return i/64 < len(b) && b[i/64]&(1<<(i%64)) != 0 }

func (b *bitset) set(i int) {
	for i/64 >= len(*b) {
		*b = append(*b, 0)
	}
	(*b)[i/64] |= 1 << (i % 64)
}

// placed stores the placement f of a file from the inventory (zfs.Want
// Placed). A file entirely on the HDDs only counts as such (hddOnly),
// unless it is pinned (rules.pinned or a pin): the correction run brings
// its blocks back.
// Holding the placement of every file would cost some 100 bytes
// per file.
func (m *Member) placed(f zfs.FileMap, pinned []string) {
	onHDD := true
	for _, e := range f.Extents {
		onHDD = onHDD && e.Class == zfs.ClassHDD
	}
	i, ok := m.Tree.Index(f.Obj)
	if !ok {
		return
	}
	if m.explain != nil && m.explain[i] >= 0 {
		m.explained = append(m.explained, f)
	}
	if onHDD && m.toSSD && m.target != nil && m.target[i] >= 0 {
		onHDD = false // move --to ssd needs its HDD blocks
	}
	if onHDD && m.pin != nil && m.pin[i] >= 0 {
		onHDD = false
	}
	if onHDD && len(pinned) > 0 {
		if file, ok := m.Tree.Lookup(f.Obj); ok && matchAny(pinned, m.Fold, m.patternPaths(file.Paths)) {
			onHDD = false
		}
	}
	if onHDD {
		m.hddOnly.set(i)
		return
	}
	// The inventory hands the objects out in ascending order.
	if n := len(m.inv); n > 0 && m.inv[n-1].Obj >= f.Obj {
		m.invSorted = false
	}
	m.inv = append(m.inv, f)
}

// NewMember returns the member name mounted on mountpoint of a tree
// whose root is mounted on rootMountpoint.
func NewMember(rootMountpoint, name, mountpoint string) *Member {
	m := &Member{Name: name, Mountpoint: mountpoint}
	m.Base, m.Below = below(rootMountpoint, mountpoint)
	return m
}

// overQuota reports whether the owner or group of f is at its quota.
func (m *Member) overQuota(f *scan.File) bool {
	for _, q := range m.OverQuota {
		if q.Group && q.ID == f.Gid || !q.Group && q.ID == f.Uid {
			return true
		}
	}
	return false
}

// Unmovable is a group of files of a member that zfs rewrite can never
// process. check reports them, the plan logs them (same
// message).
type Unmovable struct {
	Reason Reason
	Msg    string
	Files  []string // as shown (Member.Show), sorted
	Fix    string
	Detail []any // more slog attributes
}

// Messages of Unmovable.
const (
	ImmutableMsg  = "immutable files (chattr +i), never moved"
	AppendOnlyMsg = "append-only files (chattr +a), never moved"
	QuotaMsg      = "files of owners at their quota, never moved"
)

// Unmovable lists the files of the member's tree that zfs rewrite can
// never process although the rules would move them (pinned files stay
// on the SSD anyway and are not listed): immutable, append-only, owner
// or group at its quota (OverQuota).
func (m *Member) Unmovable(rules config.Rules) []Unmovable {
	byReason := map[Reason][]string{}
	for _, f := range m.Tree.All() {
		var r Reason
		switch {
		case f.Immutable:
			r = SkipImmutable
		case f.AppendOnly:
			r = SkipAppendOnly
		case m.overQuota(f):
			r = SkipQuota
		default:
			continue
		}
		if matchAny(rules.Pinned, m.Fold, m.patternPaths(f.Paths)) {
			continue
		}
		byReason[r] = append(byReason[r], m.Show(f.Paths[0]))
	}
	var out []Unmovable
	for _, r := range []Reason{SkipImmutable, SkipAppendOnly, SkipQuota} {
		files := byReason[r]
		if len(files) == 0 {
			continue
		}
		slices.Sort(files)
		u := Unmovable{Reason: r, Files: files}
		switch r {
		case SkipImmutable:
			u.Msg, u.Fix = ImmutableMsg, "chattr -i FILE"
		case SkipAppendOnly:
			u.Msg, u.Fix = AppendOnlyMsg, "chattr -a FILE"
		case SkipQuota:
			over := make([]string, len(m.OverQuota))
			for i, q := range m.OverQuota {
				over[i] = q.String()
			}
			u.Msg, u.Detail = QuotaMsg, []any{"over_quota", strings.Join(over, ", ")}
		}
		out = append(out, u)
	}
	return out
}

// Attrs are the slog attributes of u for member m of dataset (without
// the fix).
func (u Unmovable) Attrs(dataset string, m *Member) []any {
	attrs := []any{"dataset", dataset, "member", m.Name, "files", len(u.Files), "first", u.Files[:min(len(u.Files), 3)]}
	return append(attrs, u.Detail...)
}

// Text is the message of u with the member, the number of files and
// the first ones, for check's human output.
func (u Unmovable) Text(m *Member) string {
	first := make([]string, 0, 3)
	for _, f := range u.Files[:min(len(u.Files), 3)] {
		first = append(first, strconv.Quote(f))
	}
	more := ""
	if len(u.Files) > 3 {
		more = ", ..."
	}
	s := fmt.Sprintf("%s: %d in %s (%s%s)", u.Msg, len(u.Files), m.Name, strings.Join(first, ", "), more)
	for i := 0; i+1 < len(u.Detail); i += 2 {
		s += fmt.Sprintf("; %v: %v", u.Detail[i], u.Detail[i+1])
	}
	return s
}

// want asks the inventory for the files of the member's tree (cuts:
// zfs.Layout).
func (m *Member) want(cuts []uint64) zfs.Want {
	return zfs.Want{Name: m.Name, Lay: zfs.Layout{Cuts: cuts}, File: func(o uint64) (zfs.FileInfo, bool) {
		size, btime, blksize, ok := m.Tree.Info(o)
		if !ok {
			return zfs.FileInfo{}, false
		}
		return fileInfo(size, btime, blksize), true
	}}
}

// fileInfo is what the inventory needs to know about a file.
func fileInfo(size int64, btime time.Time, blksize uint32) zfs.FileInfo {
	return zfs.FileInfo{Size: uint64(max(size, 0)), Btime: btime, Blksize: uint64(blksize)}
}

// Show returns the path of a file of the member for tables and logs:
// relative to the root's mountpoint if the member is mounted below it,
// "<member>:<path>" otherwise.
func (m *Member) Show(rel string) string {
	if m.Below {
		return path.Join(m.Base, rel)
	}
	return m.Name + ":" + rel
}

// SkippedMember is a filesystem of the tree the mover leaves alone this
// run (locked, not mounted, no usable mountpoint).
type SkippedMember struct {
	Name   string
	GUID   uint64 // dataset GUID, 0 if unknown
	Status string // locked, unmounted, readonly, replication_target, skipped, refused, pending
	Reason string
	// Quiet: nothing can be there to move (canmount=off), not worth a
	// warning.
	Quiet bool
	// Info: away on purpose and nothing lost: canmount=noauto (the
	// pending marker covers it) or a replication target (never written
	// between receives); logged as INFO, not as a warning.
	Info bool
	// Fix is the suggested command, "" if none (logged as "fix").
	Fix string
}

// Plan is the inventory and selection of one dataset (tree).
type Plan struct {
	Dataset        config.Dataset
	GUID           uint64 // of the root, 0 if unknown
	Pool           string
	Mountpoint     string // of the root
	Members        []*Member
	SkippedMembers []SkippedMember
	// Volumes are the zvols of the tree with special_small_blocks > 0:
	// they stay on the SSD for good, zfs rewrite works on files only.
	Volumes []string
	// Guests are the Proxmox storages for guests in the tree.
	Guests  []GuestStore
	Special map[uint64]bool
	// Indirect are the removed (indirect) top-level vdevs.
	Indirect map[uint64]bool
	// HDDFree is the free space of the normal class after the slop
	// space, -1 if unknown (space guard).
	HDDFree int64
	// HDDSize is the size of the normal class (deflated), 0 if unknown:
	// the HDD margin of small pools (hddMargin).
	HDDSize uint64
	// BcloneUsed and BcloneSaved are the pool's block cloning numbers.
	BcloneUsed, BcloneSaved uint64
	// SpecialSpace is the special class at the plan.
	SpecialSpace   Special
	Selection      Selection
	InventoryStart time.Time
	InventoryTime  time.Duration
	ScanTime       time.Duration
	// MaxBirth is the highest birth txg the inventory saw (the night
	// start txg if the txg history is unavailable).
	MaxBirth uint64
	// rescanned: the members' trees were scanned for a correction-only
	// pass, the correction run need not scan them again.
	rescanned bool
	// spaceNotes are the SpaceNote of the members.
	spaceNotes []Note
	// Probed is how many files the open-file probe looked at, ProbeTime
	// how long it took (leaseProbe).
	Probed    int
	ProbeTime time.Duration
	// keep is the keep list the selection used (KeptMsg).
	keep []KeepEntry
	// keepFound is what the scan found of the entries of keep of this
	// dataset, by index (PruneKeep only; nil: not looked).
	keepFound map[int]keepFound
	// PinnedTargets are the targets of move --to hdd that meet a pin
	// (pinnedTargets); the move refuses them.
	PinnedTargets []PinnedTarget
}

// placement is what a re-inventory of the plan's pool needs (the block
// reference table is read by the plan's inventory only).
func (p *Plan) placement() zfs.Placement {
	return zfs.Placement{Special: p.Special, Indirect: p.Indirect}
}

// Abs returns the absolute path of a candidate.
func (p *Plan) Abs(c *Candidate) string {
	return filepath.Join(p.Members[c.Member].Mountpoint, filepath.FromSlash(c.rel()))
}

// stat re-reads the file of c beneath its member's mountpoint, never
// through a symlink or into another filesystem (scan.Stat): a
// path swapped for a symlink must not lead the mover elsewhere.
func (p *Plan) stat(c *Candidate) (ctime time.Time, size int64, ok bool) {
	m := p.Members[c.Member]
	return scan.Stat(m.Mountpoint, m.Tree.Dev, c.rel(), c.Ino)
}

var planProps = []string{"type", zfs.PropSpecialSmallBlocks, "mountpoint", zfs.PropWindow}

// RefusedStatus is the skip status of a tree member Safety refuses.
const RefusedStatus = "refused"

// UnparseableMsg is the warning about files with a block line zdb
// printed that the inventory did not understand.
const UnparseableMsg = "zdb block lines not understood: those files stay where they are"

// MemberSkip says why a filesystem of the tree cannot be processed, nil
// if it can. sh (nil: unknown) are its snapshots, for the replication
// target rules.
func MemberSkip(n zfs.TreeNode, sh *Shared) *SkippedMember {
	p := n.Props
	switch {
	case p["keystatus"].Value == "unavailable":
		// A raw (zfs send -w) backup target stays locked: it is never
		// written between receives, so no pending marker.
		if r := ReplicationTarget(n, sh); r != "" {
			return &SkippedMember{Name: n.Name, Status: ReplicationStatus, Reason: r, Fix: ReplicationFix(n.Name), Info: true}
		}
		return &SkippedMember{Name: n.Name, Status: "locked", Reason: "locked"}
	case p["mountpoint"].Value == "legacy":
		// Mounted ones got their path from ResolveLegacy.
		return &SkippedMember{Name: n.Name, Status: "unmounted", Reason: LegacyReason}
	case p["mounted"].Value != "yes":
		if p["canmount"].Value == "off" {
			return &SkippedMember{Name: n.Name, Status: "unmounted", Reason: "not mounted (canmount=off)", Quiet: true}
		}
		if r := ReplicationTarget(n, sh); r != "" {
			return &SkippedMember{Name: n.Name, Status: ReplicationStatus, Reason: r, Fix: ReplicationFix(n.Name), Info: true}
		}
		if p["canmount"].Value == "noauto" {
			return &SkippedMember{Name: n.Name, Status: "unmounted", Reason: "not mounted (canmount=noauto)", Fix: MountFix(n.Name), Info: true}
		}
		return &SkippedMember{Name: n.Name, Status: "unmounted", Reason: "not mounted", Fix: MountFix(n.Name)}
	case !filepath.IsAbs(p["mountpoint"].Value):
		return &SkippedMember{Name: n.Name, Status: "skipped", Reason: fmt.Sprintf("mountpoint %q not supported", p["mountpoint"].Value)}
	case p["readonly"].Value == "on":
		return &SkippedMember{Name: n.Name, Status: "readonly", Reason: ReadonlyReason}
	}
	if r := ReplicationTarget(n, sh); r != "" {
		return &SkippedMember{Name: n.Name, Status: ReplicationStatus, Reason: r, Fix: ReplicationFix(n.Name), Info: true}
	}
	return nil
}

// HeldReason: a member with a pending marker correction is not moved.
const HeldReason = "waits for its correction (away during a night)"

// NodeGUID is the dataset GUID of n, 0 if unknown.
func NodeGUID(n zfs.TreeNode) uint64 {
	g, _ := strconv.ParseUint(n.Props["guid"].Value, 10, 64)
	return g
}

// held returns the dataset GUIDs recorded for a pending marker
// correction (night.AwayStore in StateDir).
func (e *Env) held() map[uint64]bool {
	as, err := night.AwayStore{Dir: e.StateDir}.Load()
	if err != nil {
		e.Log.Debug("cannot read the correction record", "err", err)
	}
	m := map[uint64]bool{}
	for _, a := range as {
		m[a.GUID] = true
	}
	return m
}

// MountedElsewhereFix is the fix for member name whose mountpoint mp
// shows something else: mount it on mp again if it is mounted elsewhere
// (`zfs rename -u`, a mount by hand), "" if not.
func MountedElsewhereFix(mountinfo, name, mp string) string {
	if mountinfo == "" {
		return ""
	}
	at, ok, err := scan.MountOf(mountinfo, name)
	if err != nil || !ok || at == filepath.Clean(mp) {
		return ""
	}
	return RemountFix(name)
}

// MountFix mounts an unmounted filesystem; the comment names the case
// of a `zpool export` refused as busy (a tiering window was open and the
// mover held the member roots), which leaves datasets unmounted and unshared.
func MountFix(name string) string {
	return "zfs mount " + shell.Quote(name)
}

// LegacyReason is why a mountpoint=legacy member that is mounted nowhere
// is skipped.
const LegacyReason = "mountpoint=legacy and not mounted anywhere"

// ResolveLegacy gives every filesystem of t with mountpoint=legacy that
// is mounted somewhere (scan.MountOf: the first mount of the dataset in
// mountinfo) that path as its mountpoint, so it is processed like any
// member (fstab mounts, Docker's zfs storage driver). The
// mount identity check (scan.CheckMount) then verifies the path like for
// any other member. mountinfo "" changes nothing.
func ResolveLegacy(mountinfo string, t *zfs.Tree) error {
	if mountinfo == "" {
		return nil
	}
	for i, n := range t.Filesystems {
		if n.Props["mountpoint"].Value != "legacy" {
			continue
		}
		path, ok, err := scan.MountOf(mountinfo, n.Name)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		props := maps.Clone(n.Props)
		props["mountpoint"] = zfs.Prop{Value: path, Source: "legacy mount"}
		props["mounted"] = zfs.Prop{Value: "yes", Source: "-"}
		t.Filesystems[i].Props = props
	}
	return nil
}

// ReadonlyReason is why a readonly=on member is skipped:
// zfs rewrite can't open its files for writing, and a replication target
// (zfs receive) must not be rewritten anyway: the next incremental
// receive would fail.
const ReadonlyReason = "readonly=on"

// OverlapError lists configured datasets whose trees overlap with the
// planned one; the mover refuses such a dataset.
func OverlapError(name string, inner, outer []string) error {
	var parts []string
	if len(inner) > 0 {
		parts = append(parts, fmt.Sprintf("%s in the tree of %s", strings.Join(inner, ", "), name))
	}
	if len(outer) > 0 {
		parts = append(parts, fmt.Sprintf("%s in the tree of %s", name, strings.Join(outer, ", ")))
	}
	if len(parts) == 0 {
		return nil
	}
	return fmt.Errorf("overlapping datasets: %s", strings.Join(parts, "; "))
}

// MakePlan runs the directory scan and the inventory (zdb) for one
// dataset and all filesystems of its tree and selects the files. It
// changes nothing. configured lists all configured
// datasets, to refuse overlapping trees.
//
// The inventory reads the whole pool (zdb -bbbbb -L): the
// other datasets of the pool in Env.Datasets are scanned and
// inventoried in the same go, their plans wait until MakePlan is called
// for them (the selection then, so open files and min_age are current).
// Prefetch does the same for a pool ahead of the first MakePlan.
func (e *Env) MakePlan(ctx context.Context, d config.Dataset, configured []string) (*Plan, error) {
	if pp, ok := e.pending[d.Name]; ok {
		delete(e.pending, d.Name)
		if pp.err != nil {
			return nil, pp.err
		}
		return pp.p, e.planSelect(pp.p)
	}
	if e.planned == nil || e.planned[d.Name] {
		e.newRound()
	}
	group := []config.Dataset{d}
	for _, o := range e.Datasets {
		if o.Name != d.Name && o.Pool() == d.Pool() && o.IsEnabled() && !e.planned[o.Name] {
			group = append(group, o)
		}
	}
	e.planGroup(ctx, group, configured)
	pp := e.pending[d.Name]
	delete(e.pending, d.Name)
	if pp.err != nil {
		return nil, pp.err
	}
	return pp.p, e.planSelect(pp.p)
}

// newRound starts a new round over the datasets (the first call, or the
// next run with the same Env): plans made ahead are stale.
func (e *Env) newRound() {
	e.planned, e.pending, e.committed = map[string]bool{}, map[string]pendingPlan{}, map[string]*spaceUse{}
	e.estimated = map[string]*spaceUse{}
}

// Prefetch scans and inventories the enabled datasets of pool in
// Env.Datasets ahead of their MakePlan calls, with one zdb run; MakePlan
// then only selects (open files and min_age stay current). A run calls
// it for every pool before the first move, so the total to move can be
// estimated (Estimate). It changes nothing; errors wait for MakePlan.
func (e *Env) Prefetch(ctx context.Context, pool string, configured []string) {
	var group []config.Dataset
	again := e.planned == nil
	for _, o := range e.Datasets {
		if o.Pool() == pool && o.IsEnabled() {
			group = append(group, o)
			again = again || e.planned[o.Name]
		}
	}
	if len(group) == 0 {
		return
	}
	if again {
		e.newRound()
	}
	e.planGroup(ctx, group, configured)
}

// planGroup scans the datasets of group, all of one pool, and runs
// their inventory with one zdb run; their plans (or why they failed)
// wait in e.pending for the selection.
func (e *Env) planGroup(ctx context.Context, group []config.Dataset, configured []string) {
	var plans []*Plan
	for _, g := range group {
		e.planned[g.Name] = true
		p, err := e.planMembers(ctx, g, configured, time.Time{}, nil)
		if err != nil {
			e.pending[g.Name] = pendingPlan{err: err}
			continue
		}
		plans = append(plans, p)
	}
	errs := e.planInventory(ctx, plans)
	for i, p := range plans {
		e.pending[p.Dataset.Name] = pendingPlan{p: p, err: errs[i]}
	}
}

// Estimate returns the bytes the plan of dataset name, made ahead
// (Prefetch) and not selected yet, would move if it were selected now;
// ok is false without such a plan. Files open for writing are not
// looked for (they count as moving), the space guard counts the
// estimates of the pool's datasets before; nothing of the selection is
// kept, MakePlan selects again.
func (e *Env) Estimate(name string) (bytes uint64, ok bool) {
	pp, ok := e.pending[name]
	if !ok || pp.err != nil {
		return 0, false
	}
	q := *pp.p
	use := e.estimated[q.Pool]
	if use == nil {
		use = &spaceUse{}
		e.estimated[q.Pool] = use
	}
	e.choose(&q, nil, use, false, false)
	if e.Target != nil && e.Target.To == ToSSD {
		return Bytes(q.Selection.Correct), true
	}
	return Bytes(q.Selection.Move), true
}

// planMembers reads the tree of d, its usable members with their
// shared-block limits and the special vdevs, and scans the
// members; a non-zero
// since keeps only the files with a ctime not before it
// (scan.WalkChanged, the correction-only pass). A non-nil only keeps
// just those filesystems of the tree.
func (e *Env) planMembers(ctx context.Context, d config.Dataset, configured []string, since time.Time, only map[string]bool) (*Plan, error) {
	p := &Plan{Dataset: d, Pool: d.Pool()}
	props, err := e.ZFS.DatasetProps(ctx, d.Name, planProps...)
	if err != nil {
		return nil, err
	}
	if t := props["type"].Value; t != "filesystem" {
		return nil, fmt.Errorf("%s is a %s, not a filesystem", d.Name, t)
	}
	if props[zfs.PropWindow].Source == "local" {
		return nil, &WindowOpenError{Journal: props[zfs.PropWindow].Value}
	}
	tree, err := e.ZFS.DatasetTree(ctx, d.Name)
	if err != nil {
		return nil, err
	}
	if err := ResolveLegacy(e.MountInfo, tree); err != nil {
		return nil, fmt.Errorf("mountpoint=legacy members: %w", err)
	}
	if err := OverlapError(d.Name, tree.Overlap(configured),
		zfs.InsideOf(d.Name, props[zfs.PropSpecialSmallBlocks].Source, configured)); err != nil {
		return nil, err
	}
	p.Volumes = SSDVolumes(tree)
	p.Guests = GuestStores(tree, e.pve(), e.MountInfo)
	p.Mountpoint = props["mountpoint"].Value
	// Blocks shared with clone origins (always) and snapshots
	// (snapshot_shared: skip) are never rewritten; without knowing them
	// the mover could store a template once per clone.
	// The snapshots also tell replication targets.
	shared, err := LoadShared(ctx, e.ZFS, tree, d.Rules)
	if err != nil {
		return nil, err
	}
	p.GUID = NodeGUID(tree.Filesystems[0])
	// A plan that moves leaves the members with a pending marker
	// correction alone until it finished: the correction would pull
	// back what is moved now.
	var held map[uint64]bool
	if since.IsZero() {
		held = e.held()
	}
	var rootSkip *SkippedMember
	for _, n := range tree.Filesystems {
		if only != nil && !only[n.Name] {
			continue
		}
		guid := NodeGUID(n)
		if sk := MemberSkip(n, shared[n.Name]); sk != nil {
			sk.GUID = guid
			if n.Name == d.Name {
				rootSkip = sk
			}
			p.SkippedMembers = append(p.SkippedMembers, *sk)
			continue
		}
		if held[guid] {
			sk := SkippedMember{Name: n.Name, GUID: guid, Status: "pending", Reason: HeldReason, Info: true}
			if n.Name == d.Name {
				rootSkip = &sk
			}
			p.SkippedMembers = append(p.SkippedMembers, sk)
			continue
		}
		// A refused root fails the dataset (check reports it as an
		// error); a refused member is left out like a locked one.
		if rf := e.Safety.Refuse(n.Name, n.Props); rf != nil {
			if n.Name == d.Name {
				return nil, errors.New(rf.Msg)
			}
			p.SkippedMembers = append(p.SkippedMembers, SkippedMember{Name: n.Name, GUID: guid, Status: RefusedStatus, Reason: rf.Short})
			continue
		}
		// Something mounted over the member would be scanned and
		// rewritten in its place.
		if err := e.CheckMount(n.Name, n.Props["mountpoint"].Value); err != nil {
			sk := SkippedMember{Name: n.Name, GUID: guid, Status: "skipped", Reason: err.Error(),
				Fix: MountedElsewhereFix(e.MountInfo, n.Name, n.Props["mountpoint"].Value)}
			if n.Name == d.Name {
				rootSkip = &sk
			}
			p.SkippedMembers = append(p.SkippedMembers, sk)
			continue
		}
		m := NewMember(p.Mountpoint, n.Name, n.Props["mountpoint"].Value)
		m.GUID = guid
		m.NoPhysical = e.Safety.NoPhysical(n.Props)
		m.Fold = Fold(n.Props)
		p.Members = append(p.Members, m)
	}
	if len(p.Members) == 0 {
		if rootSkip != nil && d.Name == tree.Root && tree.Filesystems[0].Props["mountpoint"].Value == "legacy" {
			rootSkip.Fix = "mount -t zfs " + shell.Quote(d.Name) + " DIR"
		}
		if rootSkip != nil {
			return nil, &SkipError{Status: rootSkip.Status, Reason: rootSkip.Reason, Fix: rootSkip.Fix, Members: p.SkippedMembers}
		}
		return nil, &SkipError{Status: "skipped", Reason: "no usable filesystem in the tree", Members: p.SkippedMembers}
	}
	for _, m := range p.Members {
		m.Shared = shared[m.Name]
		m.Room = RoomOf(tree, m.Name)
		if n := SpaceNote(tree, m.Name, m.Shared); n != nil {
			p.spaceNotes = append(p.spaceNotes, *n)
		}
	}

	vs, err := e.ZFS.TopVdevs(ctx, p.Pool)
	if err != nil {
		return nil, err
	}
	p.Special = zfs.SpecialIDs(vs)
	p.Indirect = zfs.IndirectIDs(vs)
	p.HDDFree = hddFree(vs, e.ModuleParam)
	p.HDDSize = hddSize(vs)
	p.SpecialSpace = SpecialOf(vs, ReservePct(e.ModuleParam))
	if !slices.ContainsFunc(vs, func(v zfs.TopVdev) bool { return v.Class == "special" }) {
		return nil, fmt.Errorf("pool %s has no special vdev", p.Pool)
	}

	// Directory scan first: the inventory looks up the files it found
	// (object number = inode, size, creation time). Files changed since
	// the scan started may not match the inventory and wait for the next
	// run (InventoryStart).
	p.InventoryStart = e.Now()
	devs := map[uint64]string{}
	members := p.Members[:0]
	var scanErr error
	for _, m := range p.Members {
		if e.walk != nil {
			m.Tree, err = e.walk(m, since)
		} else {
			m.Tree, err = scan.WalkChanged(m.Mountpoint, since)
		}
		if err != nil {
			// Only this member is left out: one unreadable filesystem
			// (a container's) does not stop the rest of the tree.
			scanErr = cmp.Or(scanErr, fmt.Errorf("directory scan of %s: %w", m.Name, err))
			p.SkippedMembers = append(p.SkippedMembers, SkippedMember{Name: m.Name, GUID: m.GUID, Status: "skipped",
				Reason: "directory scan failed: " + err.Error()})
			continue
		}
		// Something else mounted over the mountpoint, or two members on
		// one path: never mix up the files of two filesystems.
		if other, dup := devs[m.Tree.Dev]; dup {
			p.SkippedMembers = append(p.SkippedMembers, SkippedMember{Name: m.Name, GUID: m.GUID, Status: "skipped",
				Reason: fmt.Sprintf("mountpoint %s shows the files of %s", m.Mountpoint, other)})
			continue
		}
		devs[m.Tree.Dev] = m.Name
		members = append(members, m)
		// Users and groups at their quota: zfs rewrite fails on their
		// files.
		if m.OverQuota, err = e.ZFS.OverQuota(ctx, m.Name); err != nil {
			e.Log.Warn("cannot read user and group quotas", "member", m.Name, "err", err)
		}
	}
	p.Members = members
	if len(members) == 0 && scanErr != nil {
		return nil, scanErr
	}
	if since.IsZero() {
		e.markMembers(p)
	} else {
		// The correction-only passes need the pins (correctionCandidates).
		e.keepOf(p)
	}
	p.ScanTime = e.Now().Sub(p.InventoryStart)
	return p, nil
}

// markMembers finds the files of p's members covered by a target of a
// move run (Env.Target) or, in a night run, by an entry of the keep list.
func (e *Env) markMembers(p *Plan) {
	if e.explain != nil {
		for _, m := range p.Members {
			ms, whole := e.explain.marks(p.Dataset.Name, m.Name)
			if len(ms) > 0 || whole >= 0 {
				m.explain = cover(m.Tree, ms, whole)
			}
		}
	}
	if e.Target != nil {
		for _, m := range p.Members {
			ms, whole := e.Target.marks(p.Dataset.Name, m.Name)
			m.target = cover(m.Tree, ms, whole)
			m.toSSD = e.Target.To == ToSSD
		}
		if e.Target.To == ToHDD {
			e.keepOf(p)
			p.PinnedTargets = pinnedTargets(p, e.Target)
		}
		return
	}
	at := e.keepOf(p)
	// Before the marks: a replaced pinned file is pinned tonight.
	found := e.findKept(p, at)
	rebindReplaced(p, found)
	for _, m := range p.Members {
		ms, whole := keepMarks(p.keep, p.Dataset.Name, m.Name, e.Now())
		if len(ms) > 0 || whole >= 0 {
			m.kept = cover(m.Tree, ms, whole)
		}
		m.pin = pinCover(p.keep, p.Dataset.Name, m.Name, m.Tree)
	}
	if e.PruneKeep {
		p.keepFound = found
	}
}

// keepOf sets p.keep to the keep list (read once per Env) as it applies
// to p's tree and returns the filesystems of the tree by GUID.
func (e *Env) keepOf(p *Plan) map[uint64]KeepPlace {
	if !e.keepRead {
		e.keepRead = true
		var err error
		if e.keep, err = LoadKeep(e.StateDir); err != nil {
			e.Log.Warn(KeepUnreadableMsg, "err", err, "fix", "rm "+filepath.Join(e.StateDir, KeepFile)+"   # drops all keep entries")
		}
	}
	at := map[uint64]KeepPlace{}
	for _, sk := range p.SkippedMembers {
		if sk.GUID != 0 {
			at[sk.GUID] = KeepPlace{Name: sk.Name}
		}
	}
	for _, m := range p.Members {
		if m.GUID != 0 {
			at[m.GUID] = KeepPlace{Name: m.Name, Mountpoint: m.Mountpoint}
		}
	}
	p.keep = keepIn(e.keep, p.Dataset.Name, at)
	return at
}

// planInventory runs the inventory of the members of plans, all of one
// pool, with one zdb run and returns the error of each plan.
// Without it the mover does nothing for a dataset (no database,
// no fallback).
func (e *Env) planInventory(ctx context.Context, plans []*Plan) []error {
	errs := make([]error, len(plans))
	if len(plans) == 0 {
		return errs
	}
	fail := func(err error) []error {
		for i, p := range plans {
			errs[i] = fmt.Errorf("inventory of %s failed, dataset skipped tonight: %w", p.Dataset.Name, err)
		}
		return errs
	}
	pool := plans[0].Pool
	t0 := e.Now()
	if err := e.ZFS.Sync(ctx, pool); err != nil {
		return fail(err)
	}
	pl := plans[0].placement()
	var used, saved uint64
	var err error
	pl.Cloned, used, saved, err = e.clonedBlocks(ctx, pool, !all(plans, (*Plan).skipClones))
	// Without the table a dataset with clone_shared skip would copy its
	// clones apart: skipped. The others move them anyway.
	run := make([]bool, len(plans))
	for i, p := range plans {
		p.BcloneUsed, p.BcloneSaved = used, saved
		if err != nil && p.skipClones() {
			errs[i] = fmt.Errorf("inventory of %s failed, dataset skipped tonight: %w", p.Dataset.Name, err)
			continue
		}
		run[i] = true
	}
	if !slices.Contains(run, true) {
		return errs
	}
	var wants []zfs.Want
	for i, p := range plans {
		if !run[i] {
			continue
		}
		for _, m := range p.Members {
			w := m.want(m.Shared.cuts())
			pinned := p.Dataset.Rules.Pinned
			m.inv, m.invSorted, m.hddOnly, m.embedded = nil, true, make(bitset, (m.Tree.Len()+63)/64), nil
			w.Placed = func(f zfs.FileMap) { m.placed(f, pinned) }
			w.Embedded = func(obj uint64) {
				if i, ok := m.Tree.Index(obj); ok {
					m.embedded.set(i)
				}
			}
			wants = append(wants, w)
		}
	}
	e.noteZdbExtra(ctx, pool, uint64(len(pl.Cloned)))
	inv, err := e.ZFS.Inventory(ctx, pool, pl, wants)
	if err != nil {
		for i, p := range plans {
			if run[i] {
				errs[i] = fmt.Errorf("inventory of %s failed, dataset skipped tonight: %w", p.Dataset.Name, err)
			}
		}
		return errs
	}
	took := e.Now().Sub(t0)
	w := 0
	for i, p := range plans {
		if !run[i] {
			continue
		}
		p.InventoryTime, p.MaxBirth = took, inv.MaxBirth
		for _, m := range p.Members {
			if err := inv.Err[w]; err != nil && errs[i] == nil {
				errs[i] = fmt.Errorf("inventory of %s failed, dataset skipped tonight: %w", p.Dataset.Name, err)
			}
			m.Unparseable = inv.Unparseable[w]
			if !m.invSorted {
				slices.SortFunc(m.inv, func(a, b zfs.FileMap) int { return cmpObj(a.Obj, b.Obj) })
			}
			if n := len(m.Unparseable); n > 0 {
				objs := slices.Sorted(maps.Keys(m.Unparseable))
				e.Log.Warn(UnparseableMsg, "dataset", p.Dataset.Name, "member", m.Name, "objects", n,
					"first", objs[:min(n, 5)], "fix", "find "+shell.Quote(m.Mountpoint)+" -xdev -inum OBJECT")
			}
			w++
		}
	}
	return errs
}

// BRTUnreadableMsg is logged when the block reference table cannot be
// read for a dataset with clone_shared move.
const BRTUnreadableMsg = "block reference table unreadable: cloned blocks count as plain tonight"

// clonedBlocks reads the block reference table of pool, only if the pool
// has cloned data. A table that cannot be read is an error for a
// dataset with clone_shared skip: its cloned blocks are unknown, and
// moving them would copy them apart (zfs rewrite -C is not passed).
// With move they are copied apart anyway: warn logs a WARN, they count
// as plain blocks (no growth for the space guard).
func (e *Env) clonedBlocks(ctx context.Context, pool string, warn bool) (zfs.BRT, uint64, uint64, error) {
	b, used, saved, err := e.ZFS.ClonedBlocks(ctx, pool)
	if err == nil {
		return b, used, saved, nil
	}
	if warn {
		e.Log.Warn(BRTUnreadableMsg, "pool", pool, "err", err)
	}
	return nil, used, saved, fmt.Errorf("block reference table unreadable: %w", err)
}

// all reports whether f holds for every plan of ps.
func all(ps []*Plan, f func(*Plan) bool) bool {
	return !slices.ContainsFunc(ps, func(p *Plan) bool { return !f(p) })
}

// skipClones reports whether p keeps block-cloned blocks on the SSD
// (rules.clone_shared skip).
func (p *Plan) skipClones() bool { return p.Dataset.Rules.SkipClones() }

// noteZdbExtra logs ZdbExtraNote for pool before its zdb run (the dedup
// table size from zpool status, the cloned blocks just read).
func (e *Env) noteZdbExtra(ctx context.Context, pool string, cloned uint64) {
	dedup, err := e.ZFS.DedupEntries(ctx, pool)
	if err != nil {
		e.Log.Warn("cannot read the size of the dedup table", "pool", pool, "err", err)
	}
	if msg, attrs, ok := ZdbExtraNote(pool, dedup, cloned); ok {
		e.Log.Info(msg, append(append([]any{"pool", pool}, attrs...), "fix", ZdbExtraFix)...)
	}
}

// planSelect finds the open files of p's members and selects the files.
func (e *Env) planSelect(p *Plan) error {
	t0 := e.Now()
	// Only files with blocks off the HDDs can be skipped as open
	// (Selection.add): no set of every file.
	want := map[key]bool{}
	for i, m := range p.Members {
		for _, fm := range m.inv {
			for _, x := range fm.Extents {
				if x.Class != zfs.ClassHDD {
					want[key{i, fm.Obj}] = true
					break
				}
			}
		}
	}
	open, err := e.openProbe()(p, want)
	if err != nil {
		return fmt.Errorf("open files: %w", err)
	}
	p.ScanTime += e.Now().Sub(t0)
	p.ProbeTime, p.Probed = e.Now().Sub(t0), len(want)

	if e.committed == nil {
		e.committed = map[string]*spaceUse{}
	}
	use := e.committed[p.Pool]
	if use == nil {
		use = &spaceUse{}
		e.committed[p.Pool] = use
	}
	e.choose(p, open, use, e.RecordFiles, true)
	return nil
}

// choose fills p.Selection from the inventory of p's members, with the
// files open for writing in open, then applies the space guard (use:
// what the pool's plans before took) and the cuts of the run. free drops
// each member's inventory once selected; without it the inventory is
// only read (Estimate runs it on a copy of a plan).
func (e *Env) choose(p *Plan, open map[key]bool, use *spaceUse, record, free bool) {
	d := p.Dataset
	p.Selection = Selection{Skipped: map[Reason]*Tally{}}
	for i, m := range p.Members {
		mOpen := map[uint64]bool{}
		for k := range open {
			if k.m == i {
				mOpen[k.ino] = true
			}
		}
		in := Input{
			Member:         i,
			Inventory:      m.inv,
			HDDOnly:        m.hddOnly,
			Embedded:       m.embedded,
			Unparseable:    m.Unparseable,
			Tree:           m.Tree,
			Open:           mOpen,
			Rules:          d.Rules,
			Fold:           m.Fold,
			Now:            e.Now(),
			InventoryStart: p.InventoryStart,
			Record:         record,
			Shared:         m.Shared,
			Target:         m.target,
			ToSSD:          m.toSSD,
			Kept:           m.kept,
			KeptPin:        p.keptPin,
			Pin:            m.pin,
		}
		if m.Below {
			in.Base = m.Base
		}
		if i > 0 {
			in.Show = m.Show
		}
		if len(m.OverQuota) > 0 {
			in.OverQuota = m.overQuota
		}
		p.Selection.add(in)
		if free {
			m.inv, m.hddOnly, m.embedded = nil, nil, nil
		}
	}
	p.Selection.sort()
	p.guardSpace(use, record)
	if e.Target != nil && e.Target.To == ToSSD {
		p.guardSSD(use, record)
	}
	if e.Emergency != nil {
		p.emergencyCut(e.Emergency, record)
	}
}

// ZvolMsg is the warning about zvols of a tree with special_small_blocks
// > 0: they live on the SSD and the mover can never move them.
const ZvolMsg = "zvols stay on the SSD"

// MaxZvolFixes caps the fix commands listed for zvols.
const MaxZvolFixes = 5

// SSDVolumes returns the zvols of t whose special_small_blocks is > 0.
func SSDVolumes(t *zfs.Tree) []string {
	var out []string
	for _, v := range t.Volumes {
		if n, err := strconv.ParseUint(v.Props[zfs.PropSpecialSmallBlocks].Value, 10, 64); err == nil && n > 0 {
			out = append(out, v.Name)
		}
	}
	return out
}

// ZvolFixes are the suggested commands for zvols, at most MaxZvolFixes
// and a hint for the rest.
func ZvolFixes(zvols []string) []string {
	var fix []string
	for i, z := range zvols {
		if i == MaxZvolFixes {
			fix = append(fix, fmt.Sprintf("... and %d more zvols", len(zvols)-i))
			break
		}
		fix = append(fix, "zfs set special_small_blocks=0 "+shell.Quote(z)+"   # new writes only")
	}
	return fix
}

// ZvolAttrs are the slog attributes of the zvol warning.
func ZvolAttrs(dataset string, zvols []string) []any {
	list := strings.Join(zvols, ",")
	if len(zvols) > MaxZvolFixes {
		list = strings.Join(zvols[:MaxZvolFixes], ",") + ",..."
	}
	attrs := []any{"dataset", dataset, "count", len(zvols), "zvols", list}
	for _, f := range ZvolFixes(zvols) {
		attrs = append(attrs, "fix", f)
	}
	return attrs
}

// below returns mp relative to root ("" if equal) and whether it lies at
// or below root.
func below(root, mp string) (string, bool) {
	if !filepath.IsAbs(root) {
		return "", false
	}
	rel, err := filepath.Rel(root, mp)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	if rel == "." {
		return "", true
	}
	return filepath.ToSlash(rel), true
}

// openProbe returns e.OpenProbe or the default.
func (e *Env) openProbe() OpenProbe {
	if e.OpenProbe != nil {
		return e.OpenProbe
	}
	return defaultOpenProbe
}

// LogPlan writes the plan summary (and with debug every file).
func (e *Env) LogPlan(ctx context.Context, p *Plan) {
	s := &p.Selection
	whole, partial := 0, 0
	for _, c := range s.Move {
		if c.Whole() {
			whole++
		} else {
			partial++
		}
	}
	var skipped []any
	for _, r := range []Reason{SkipPinned, SkipImmutable, SkipAppendOnly, SkipQuota, SkipYoung, SkipSmall, SkipLarge, SkipOpen, SkipChanged,
		SkipUnparseable, SkipIndirect, SkipLinkUnread, SkipSpace, SkipSharedClone, SkipSharedSnapshot, SkipBlockCloned, SkipKept, SkipPinnedOnSSD, SkipBudget} {
		if t := s.SkippedTally(r); t.Files > 0 {
			skipped = append(skipped, string(r), fmt.Sprintf("%d (%s)", t.Files, ui.Bytes(t.Bytes)))
		}
	}
	if n := p.unreadable(); n > 0 {
		skipped = append(skipped, "unreadable", n)
	}
	// No bytes: the data has no block of its own.
	if t := s.SkippedTally(SkipInMetadata); t.Files > 0 {
		skipped = append(skipped, string(SkipInMetadata), t.Files)
	}
	// Blocks left on the SSD because they are shared, also of files
	// moved in part.
	var shared []any
	for _, r := range []Reason{SkipSharedClone, SkipSharedSnapshot, SkipBlockCloned} {
		if t := s.Shared[r]; t != nil && t.Files > 0 {
			shared = append(shared, string(r), fmt.Sprintf("%d files (%s)", t.Files, ui.Bytes(t.Bytes)))
		}
	}
	// Groups: one line each on a terminal, move.files=… in text and JSON.
	attrs := []any{
		"dataset", p.Dataset.Name,
		"members", len(p.Members),
		"already_on_hdd", s.OnHDD.Files,
		slog.Group("move", "files", len(s.Move), "bytes", ui.Bytes(Bytes(s.Move)), "whole", whole, "partial", partial),
		slog.Group("to_ssd", "files", len(s.Correct), "bytes", ui.Bytes(Bytes(s.Correct))),
		slog.Group("skipped", skipped...),
		slog.Group("kept_shared", shared...),
		slog.Group("durations", "inventory", p.InventoryTime.Round(time.Millisecond), "scan", p.ScanTime.Round(time.Millisecond)),
	}
	if g := growthOf(s.Move); g > 0 {
		attrs = append(attrs, "stored_twice", ui.Bytes(g))
	}
	if e.Target != nil {
		attrs = append(attrs, "move_to", string(e.Target.To))
	}
	e.Log.Info("plan", attrs...)
	e.logCut(p)
	for _, i := range slices.Sorted(maps.Keys(s.Kept)) {
		k := p.keep[i]
		if k.Pinned {
			e.Log.Info(PinnedMsg, "dataset", p.Dataset.Name, "target", k.Path, "member", k.Member, "files", s.Kept[i])
			continue
		}
		e.Log.Info(KeptMsg, "dataset", p.Dataset.Name, "target", k.Path, "member", k.Member, "until", k.Until.Local().Format(logx.Second),
			"files", s.Kept[i])
	}
	for _, n := range p.spaceNotes {
		e.Log.Info(n.Msg, append([]any{"dataset", p.Dataset.Name}, n.Attrs...)...)
	}
	if p.BcloneUsed > 0 {
		e.Log.Info(BcloneNote(p.skipClones()), append([]any{"pool", p.Pool, "dataset", p.Dataset.Name}, BcloneAttrs(p.BcloneUsed, p.BcloneSaved)...)...)
	}
	if len(p.Indirect) > 0 {
		e.Log.Info(IndirectPoolMsg, "pool", p.Pool, "indirect_vdevs", len(p.Indirect))
	}
	if c := clonedOf(s.Move); c > 0 {
		e.Log.Info(ClonedPlanMsg, "dataset", p.Dataset.Name, "bytes", ui.Bytes(c))
	}
	if s.Indirect.Files > 0 {
		e.Log.Warn(IndirectMsg, "dataset", p.Dataset.Name, "files", s.Indirect.Files, "bytes", ui.Bytes(s.Indirect.Bytes),
			"fix", IndirectFix)
	}
	e.trackOpen(p)
	e.Log.Debug("open files probed", "dataset", p.Dataset.Name, "files", p.Probed, "duration", p.ProbeTime.Round(time.Millisecond).String())
	e.logKernelShares(p)
	if len(p.Volumes) > 0 {
		e.Log.Warn(ZvolMsg, ZvolAttrs(p.Dataset.Name, p.Volumes)...)
	}
	for _, g := range p.Guests {
		e.Log.Warn(GuestStorageMsg, GuestAttrs(p.Dataset.Name, g)...)
	}
	e.logNotes(ctx, p)
	// A move counts the patterns over its targets only.
	for _, m := range PinnedReport(p.Dataset.Name, p.Mountpoint, p.Dataset.Rules.Pinned, s.PinnedCounts) {
		if e.Target == nil {
			e.logMsg(ctx, m)
		}
	}
	// Pinned data, by rules.pinned and by pins: on the SSD (skipped as
	// pinned) and on the HDDs (to be brought back).
	pinnedBytes := s.SkippedTally(SkipPinned).Bytes + s.SkippedTally(SkipPinnedOnSSD).Bytes + pinnedHDD(s.Correct)
	if m := PinnedFit(p.Dataset.Name, pinnedBytes, p.SpecialSpace); m != nil {
		e.logMsg(ctx, *m)
	}
	if s.FutureAge > 0 {
		e.Log.Warn(FutureAgeMsg, "dataset", p.Dataset.Name, "files", s.FutureAge, "first", s.FutureFirst)
	}
	for _, sk := range p.SkippedMembers {
		lvl := slog.LevelWarn
		switch {
		case sk.Quiet || sk.Info:
			lvl = slog.LevelInfo
		case sk.Status == RefusedStatus: // an error in check
			lvl = slog.LevelError
		}
		attrs := []any{"dataset", p.Dataset.Name, "member", sk.Name, "reason", sk.Reason}
		if sk.Fix != "" {
			attrs = append(attrs, "fix", sk.Fix)
		}
		e.Log.Log(ctx, lvl, "tree member skipped", attrs...)
	}
	for _, m := range p.Members {
		for _, msg := range UnreadableReport(p.Dataset.Name, p.Pool, m, m.Tree.Unreadable) {
			e.logMsg(ctx, msg)
		}
	}
	for _, m := range p.Members {
		for _, u := range m.Unmovable(p.Dataset.Rules) {
			attrs := u.Attrs(p.Dataset.Name, m)
			if u.Fix != "" {
				attrs = append(attrs, "fix", u.Fix)
			}
			e.Log.Warn(u.Msg, attrs...)
		}
	}
	for _, m := range p.Members {
		if len(p.Members) > 1 {
			e.Log.Debug("tree member", "dataset", p.Dataset.Name, "member", m.Name, "mountpoint", m.Mountpoint, "files", m.Tree.Len())
		}
	}
	if !e.Log.Enabled(ctx, slog.LevelDebug) {
		return
	}
	for i := range s.Move {
		c := &s.Move[i]
		e.Log.Debug("would move", "path", p.Abs(c), "bytes", ui.Bytes(c.Bytes), "whole", c.Whole(), "ranges", len(c.Ranges))
	}
	for i := range s.Correct {
		c := &s.Correct[i]
		e.Log.Debug("would bring back to SSD", "path", p.Abs(c), "bytes", ui.Bytes(c.Bytes))
	}
}

// Messages about block-cloned data and removed vdevs.
const (
	BcloneMsg       = "block clones in the pool: moves copy them apart on the HDDs"
	BcloneKeptMsg   = "block clones in the pool: kept on the SSD"
	IndirectPoolMsg = "removed vdevs of unknown class: their files are never moved"
	ClonedPlanMsg   = "block clones will be copied apart"
	ClonedMovedMsg  = "block clones copied apart"
	IndirectMsg     = "files on a removed vdev of unknown class, never moved"
	IndirectFix     = "zfs rewrite FILE   # once, by hand"
)

// Extra memory of the nightly inventory per dedup table entry and per
// cloned block (measured 2026-12-05 with
// test/bench/zdb-memory.sh): zdb keeps an in-memory DDT entry per dedup'd
// block (0.3–1.3 KiB, the high end here) and a BRT tree entry per cloned
// block; zfs-tierd keeps the cloned block's DVA (zfs.BRT).
const (
	ZdbBytesPerDedupEntry  = 1331 // 1.3 KiB
	ZdbBytesPerClonedBlock = 154  // 0.15 KiB
	OwnBytesPerClonedBlock = 16
	// ZdbExtraNoteAt: below this the extra memory is not worth a note.
	ZdbExtraNoteAt = 512 << 20
)

// ZdbExtra estimates the extra memory of the nightly inventory for
// dedup table entries and cloned blocks of a pool.
func ZdbExtra(dedupEntries, clonedBlocks uint64) uint64 {
	return dedupEntries*ZdbBytesPerDedupEntry + clonedBlocks*(ZdbBytesPerClonedBlock+OwnBytesPerClonedBlock)
}

// ZdbExtraNote returns the INFO note about the extra memory of the nightly
// inventory of pool and its attributes (without the pool; check, every
// plan), ok false if it is below ZdbExtraNoteAt. The counts are of the
// whole pool: zdb reads every dataset.
func ZdbExtraNote(pool string, dedupEntries, clonedBlocks uint64) (msg string, attrs []any, ok bool) {
	extra := ZdbExtra(dedupEntries, clonedBlocks)
	if extra < ZdbExtraNoteAt {
		return "", nil, false
	}
	var why string
	switch {
	case dedupEntries > 0 && clonedBlocks > 0:
		why = "dedup and block cloning"
	case dedupEntries > 0:
		why = "dedup"
	default:
		why = "block cloning"
	}
	msg = fmt.Sprintf("zdb needs about %s more RAM (%s in %s)", ui.Bytes(extra), why, pool)
	return msg, []any{"dedup_entries", dedupEntries, "cloned_blocks", clonedBlocks}, true
}

// ZdbExtraFix is the fix of ZdbExtraNote.
const ZdbExtraFix = "systemctl edit zfs-tierd   # raise MemoryMax= if set"

// BcloneNote is the note on a pool with block clones for its datasets
// with clone_shared skip (BcloneKeptMsg) or move (BcloneMsg).
func BcloneNote(skip bool) string {
	if skip {
		return BcloneKeptMsg
	}
	return BcloneMsg
}

// BcloneAttrs are the log attributes of BcloneNote.
func BcloneAttrs(used, saved uint64) []any {
	return []any{"bcloneused", ui.Bytes(used), "bclonesaved", ui.Bytes(saved)}
}

// growthOf sums the growth of cs (space guard).
func growthOf(cs []Candidate) uint64 {
	var n uint64
	for _, c := range cs {
		n += c.Growth
	}
	return n
}

// clonedOf sums the block-cloned bytes of cs.
func clonedOf(cs []Candidate) uint64 {
	var n uint64
	for _, c := range cs {
		n += c.Cloned
	}
	return n
}

// WindowOpenError: the dataset still has a tiering window open (left by
// a crash); recover closes it.
type WindowOpenError struct{ Journal string }

func (e *WindowOpenError) Error() string { return WindowOpenMsg }

// WindowOpenMsg and WindowOpenFix report a WindowOpenError.
const (
	WindowOpenMsg = "window still open"
	WindowOpenFix = "zfs-tierd recover"
)

// IsSkip reports whether err only means "skip this dataset".
func IsSkip(err error) bool {
	var s *SkipError
	return errors.As(err, &s)
}

// SkipStatus returns the status word of a SkipError in err ("" if none).
func SkipStatus(err error) string {
	var s *SkipError
	if errors.As(err, &s) {
		return s.Status
	}
	return ""
}

// SkipAttrs are the log attributes of a skipped dataset: reason and,
// if there is one, fix.
func SkipAttrs(dataset string, err error) []any {
	attrs := []any{"dataset", dataset, "reason", err}
	var s *SkipError
	if errors.As(err, &s) && s.Fix != "" {
		attrs = append(attrs, "fix", s.Fix)
	}
	return attrs
}

// Outcomes lists every file of the plan for a file table (needs
// Env.RecordFiles for the skipped files): moves, corrections, skips.
func (p *Plan) Outcomes() []FileOutcome {
	s := &p.Selection
	out := make([]FileOutcome, 0, len(s.Move)+len(s.Correct)+len(s.SkippedFiles))
	for i := range s.Move {
		out = append(out, moveOutcome(&s.Move[i], ActMove))
	}
	for i := range s.Correct {
		out = append(out, correctOutcome(&s.Correct[i], ActToSSD))
	}
	return append(out, s.SkippedFiles...)
}
