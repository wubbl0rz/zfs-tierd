package mover

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

const M = 1 << 20

var (
	now      = time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC)
	invStart = now.Add(-time.Minute)
	old      = now.Add(-48 * time.Hour)
)

func ssd(off, n uint64) zfs.Extent { return zfs.Extent{Offset: off, Length: n, Class: zfs.ClassSSD} }
func hdd(off, n uint64) zfs.Extent { return zfs.Extent{Offset: off, Length: n, Class: zfs.ClassHDD} }

type fileSpec struct {
	paths []string
	size  int64
	mtime time.Time
	ctime time.Time
	// btime: zero is unknown (the age is the ctime).
	btime time.Time
	ext   []zfs.Extent
	noInv bool
	// embedded: no inventory entry, the data lies in a block pointer.
	embedded bool
	// Inode flags and owner.
	immutable, appendOnly bool
	uid, gid              uint32
}

func input(rules config.Rules, open map[uint64]bool, files map[uint64]fileSpec) Input {
	in := Input{
		Open: open, Rules: rules, Now: now, InventoryStart: invStart,
	}
	var fs []scan.File
	inv := map[uint64]zfs.FileMap{}
	for ino, f := range files {
		mt, ct := f.mtime, f.ctime
		if mt.IsZero() {
			mt = old
		}
		if ct.IsZero() {
			ct = mt
		}
		fs = append(fs, scan.File{Ino: ino, Paths: f.paths, Size: f.size, Mtime: mt, Ctime: ct, Btime: f.btime,
			Immutable: f.immutable, AppendOnly: f.appendOnly, Uid: f.uid, Gid: f.gid})
		if !f.noInv && !f.embedded {
			inv[ino] = zfs.FileMap{Obj: ino, Extents: f.ext}
		}
	}
	in.Tree = scan.TreeOf("", 0, fs...)
	for ino, f := range files {
		if i, ok := in.Tree.Index(ino); ok && f.embedded {
			in.Embedded.set(i)
		}
	}
	in.Inventory = PlacementsOf(inv)
	return in
}

func TestSelect(t *testing.T) {
	rules := config.Rules{
		MinAge:  config.Duration(24 * time.Hour),
		MinSize: 4096,
		MaxSize: 100 * M,
		Pinned:  []string{"keep/**"},
	}
	files := map[uint64]fileSpec{
		1:  {paths: []string{"a.bin"}, size: 2 * M, mtime: old.Add(time.Hour), ext: []zfs.Extent{ssd(0, 2*M)}},
		2:  {paths: []string{"b.bin"}, size: 3 * M, mtime: old, ext: []zfs.Extent{hdd(0, M), ssd(M, 2*M)}},
		3:  {paths: []string{"keep/p.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		4:  {paths: []string{"keep/q.bin"}, size: 2 * M, ext: []zfs.Extent{hdd(0, M), ssd(M, M)}},
		5:  {paths: []string{"sub/x.small"}, size: 1000, ext: []zfs.Extent{ssd(0, 4096)}},
		6:  {paths: []string{"young.bin"}, size: M, mtime: now.Add(-time.Hour), ext: []zfs.Extent{hdd(0, M)}},
		7:  {paths: []string{"open.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		8:  {paths: []string{"done.bin"}, size: M, ext: []zfs.Extent{hdd(0, M)}},
		9:  {paths: []string{"holes.bin"}, size: M, noInv: true}, // no blocks
		10: {paths: []string{"changed.bin"}, size: M, ctime: now, ext: []zfs.Extent{ssd(0, M)}},
		11: {paths: []string{"huge.bin"}, size: 200 * M, ext: []zfs.Extent{ssd(0, 200*M)}},
		12: {paths: []string{"link1", "keep/link2"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		13: {paths: []string{"tiny"}, size: 3},
		// mtime set back (rsync -a), ctime fresh: counts as young.
		14: {paths: []string{"rsynced.bin"}, size: M, mtime: old, ctime: now.Add(-2 * time.Hour), ext: []zfs.Extent{ssd(0, M)}},
	}
	s := Select(input(rules, map[uint64]bool{7: true}, files))

	var moveInos []uint64
	for _, c := range s.Move {
		moveInos = append(moveInos, c.Ino)
	}
	// Oldest mtime first: b.bin (old) before a.bin (old+1h).
	if !reflect.DeepEqual(moveInos, []uint64{2, 1}) {
		t.Fatalf("move %v", moveInos)
	}
	if !s.Move[1].Whole() || s.Move[1].Bytes != 2*M {
		t.Errorf("a.bin: %+v", s.Move[1])
	}
	if !reflect.DeepEqual(s.Move[0].Ranges, []zfs.Range{{Offset: M, Length: 2 * M}}) {
		t.Errorf("b.bin ranges %+v", s.Move[0].Ranges)
	}
	var correctInos []uint64
	for _, c := range s.Correct {
		correctInos = append(correctInos, c.Ino)
	}
	// Pinned q.bin has blocks on the HDDs; young.bin too, but a young
	// file's HDD blocks from before tonight stay there.
	if !reflect.DeepEqual(correctInos, []uint64{4}) {
		t.Fatalf("correct %v", correctInos)
	}
	if !reflect.DeepEqual(s.Correct[0].Ranges, []zfs.Range{{Offset: 0, Length: M}}) {
		t.Errorf("q.bin correct ranges %+v", s.Correct[0].Ranges)
	}
	for r, want := range map[Reason]int{
		SkipPinned: 3, // p.bin, q.bin, hardlink with one pinned path
		SkipSmall:  1, SkipOpen: 1, SkipChanged: 1, SkipLarge: 1, SkipYoung: 1,
	} {
		if got := s.SkippedTally(r).Files; got != want {
			t.Errorf("%s: %d, want %d", r, got, want)
		}
	}
	if s.OnHDD.Files != 2 { // young.bin, done.bin
		t.Errorf("on hdd %d", s.OnHDD.Files)
	}
}

// More than MaxRanges SSD ranges between blocks on the HDDs: still by
// ranges. A whole-file call would rewrite the HDD blocks too – a second
// copy of blocks shared with a clone origin or a snapshot, uncounted by
// Growth. Only holes in between: one whole call
// (TestSplitUnits).
func TestSelectManyRangesWithHDD(t *testing.T) {
	var ext []zfs.Extent
	for i := uint64(0); i < 2*(MaxRanges+1); i++ {
		if i%2 == 0 {
			ext = append(ext, ssd(i*M, M))
		} else {
			ext = append(ext, hdd(i*M, M))
		}
	}
	size := int64(len(ext)) * M
	s := Select(input(config.Rules{}, nil, map[uint64]fileSpec{1: {paths: []string{"f"}, size: size, ext: ext}}))
	if len(s.Move) != 1 || s.Move[0].Whole() || len(s.Move[0].Ranges) != MaxRanges+1 || s.Move[0].Bytes != (MaxRanges+1)*M {
		t.Fatalf("%+v", s.Move)
	}
	for _, r := range s.Move[0].Ranges {
		if r.Offset/M%2 != 0 || r.Length != M {
			t.Fatalf("range over an HDD block: %+v", r)
		}
	}
}

func TestMatchAny(t *testing.T) {
	for _, tc := range []struct {
		pattern, path string
		want          bool
	}{
		{"*.tmp", "a.tmp", true},
		{"*.tmp", "deep/dir/a.tmp", true}, // no slash: file name anywhere
		{"*.tmp", "a.tmpx", false},
		{"keep/**", "keep/a/b", true},
		{"keep/**", "other/keep/a", false},
		{"**/cache/**", "x/cache/y", true},
		{"projects/current/**", "projects/current/plan.odt", true},
	} {
		if got := matchAny([]string{tc.pattern}, false, []string{tc.path}); got != tc.want {
			t.Errorf("%q vs %q: %v", tc.pattern, tc.path, got)
		}
	}
}

func TestSplitUnits(t *testing.T) {
	cs := []Candidate{
		{Ino: 1, Size: 3 * M, Bytes: 3 * M},                                                      // small whole
		{Ino: 2, Size: 10 * M, Bytes: 10 * M},                                                    // big whole → chunks
		{Ino: 3, Size: 9 * M, Ranges: []zfs.Range{{Offset: 3 * M, Length: 6 * M}}, Bytes: 6 * M}, // range → aligned chunks
		// recordsize 16M, 3 MiB chunks: one unit per block, never a
		// boundary inside a block (each call would rewrite it).
		{Ino: 4, Size: 40 * M, Bytes: 40 * M, Blksize: 16 * M},
		{Ino: 5, Size: 9 * M, Bytes: 9 * M, Blksize: 2 * M}, // 3 MiB → 2 MiB chunks
	}
	us := splitUnits(cs[:3], 4*M)
	us = append(us, splitUnits(cs[3:], 3*M)...)
	type u struct {
		ino      uint64
		off, len uint64
		whole    bool
	}
	var got []u
	for _, x := range us {
		if x.r == nil {
			got = append(got, u{x.c.Ino, 0, 0, true})
		} else {
			got = append(got, u{x.c.Ino, x.r.Offset, x.r.Length, false})
		}
	}
	want := []u{
		{1, 0, 0, true},
		{2, 0, 4 * M, false}, {2, 4 * M, 4 * M, false}, {2, 8 * M, 2 * M, false},
		{3, 3 * M, M, false}, {3, 4 * M, 4 * M, false}, {3, 8 * M, M, false},
		{4, 0, 16 * M, false}, {4, 16 * M, 16 * M, false}, {4, 32 * M, 8 * M, false},
		{5, 0, 2 * M, false}, {5, 2 * M, 2 * M, false}, {5, 4 * M, 2 * M, false}, {5, 6 * M, 2 * M, false}, {5, 8 * M, M, false},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

// Every plan notes before the zdb run when dedup and block cloning in
// the pool make the inventory need more than 512 MiB extra;
// the cloned blocks are the ones just read (zdb -TTTT), the dedup table
// size comes from zpool status -D.
func TestZdbExtraNote(t *testing.T) {
	if got := ZdbExtra(1000000, 1000000); got != 1000000*(1331+154+16) {
		t.Errorf("ZdbExtra %d", got)
	}
	for _, tc := range []struct {
		dedup, cloned uint64
		want          string
	}{
		{0, 0, ""},
		{403000, 0, ""}, // just below 512 MiB
		{404000, 0, "zdb needs about 513M more RAM (dedup in tank)"},
		{0, 3150000, ""},
		{0, 6400000, "about 1.01G more RAM (block cloning in tank)"},
		{1, 4000000, "(dedup and block cloning in tank)"},
	} {
		f := zfstest.New(t)
		f.On("zpool status -D -j --json-int tank", fmt.Sprintf(`{"pools":{"tank":{"dedup_stats":{"obj_count":%d}}}}`, tc.dedup))
		var buf bytes.Buffer
		e := &Env{ZFS: &zfs.Client{R: f}, Log: slog.New(slog.NewTextHandler(&buf, nil))}
		e.noteZdbExtra(context.Background(), "tank", tc.cloned)
		got := buf.String()
		if tc.want == "" && got != "" || tc.want != "" && (!bytes.Contains(buf.Bytes(), []byte(tc.want)) || !bytes.Contains(buf.Bytes(), []byte("level=INFO")) ||
			!bytes.Contains(buf.Bytes(), []byte(fmt.Sprintf("pool=tank dedup_entries=%d cloned_blocks=%d fix=\"%s\"\n", tc.dedup, tc.cloned, ZdbExtraFix)))) {
			t.Errorf("%d/%d: %s", tc.dedup, tc.cloned, got)
		}
	}
	f := zfstest.New(t)
	f.Fail("zpool status -D -j --json-int tank", "boom")
	var buf bytes.Buffer
	e := &Env{ZFS: &zfs.Client{R: f}, Log: slog.New(slog.NewTextHandler(&buf, nil))}
	e.noteZdbExtra(context.Background(), "tank", 0)
	if !bytes.Contains(buf.Bytes(), []byte("level=WARN msg=\"cannot read the size of the dedup table\"")) {
		t.Errorf("no warning: %s", buf.String())
	}
}

// oneMember is the member list of a plan without child filesystems.
func oneMember(dir string, tree *scan.Tree) []*Member {
	return []*Member{{Name: "tank/d", Mountpoint: dir, Below: true, Tree: tree}}
}

// Files with block lines the inventory did not understand are never
// moved or corrected; a name with newlines is like any other;
// ranges never reach past the end of the file.
func TestSelectUnparseable(t *testing.T) {
	files := map[uint64]fileSpec{
		1: {paths: []string{"ok.bin"}, size: 2 * M, ext: []zfs.Extent{ssd(0, 2*M)}},
		2: {paths: []string{"a\nIndirect blocks:\nxx"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		3: {paths: []string{"victim.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		// The last block reaches beyond the end: clamped.
		7: {paths: []string{"partial.bin"}, size: 300000, ext: []zfs.Extent{hdd(0, 0x20000), ssd(0x20000, 0x40000)}},
	}
	in := input(config.Rules{Pinned: []string{"keep/**"}}, nil, files)
	in.Unparseable = map[uint64]bool{3: true}
	in.Record = true
	s := Select(in)
	if got := s.SkippedTally(SkipUnparseable); got.Files != 1 {
		t.Errorf("unparseable %+v", got)
	}
	if len(s.Correct) != 0 {
		t.Errorf("corrections %+v", s.Correct)
	}
	var moved []uint64
	for _, c := range s.Move {
		moved = append(moved, c.Ino)
		if c.Ino == 7 && (len(c.Ranges) != 1 || c.Ranges[0] != (zfs.Range{Offset: 0x20000, Length: 300000 - 0x20000})) {
			t.Errorf("partial.bin ranges %+v", c.Ranges)
		}
	}
	slices.Sort(moved)
	if !reflect.DeepEqual(moved, []uint64{1, 2, 7}) {
		t.Errorf("moved %v", moved)
	}
	for _, o := range s.SkippedFiles {
		if o.Rel == "victim.bin" && o.Reason != "unparseable" {
			t.Errorf("%q: %q", o.Rel, o.Reason)
		}
	}
}

// TestMain turns the mount identity check off: the unit tests use plain
// directories as mountpoints (TestMoveMountChanged turns it on). NewEnv
// gets an empty /proc (no zfs send runs), no kernel file servers and an
// open-file probe that finds nothing (the test trees are not on ZFS).
func TestMain(m *testing.M) {
	defaultMountInfo = ""
	defaultKstatDir = ""
	dir, err := os.MkdirTemp("", "mover-proc")
	if err != nil {
		panic(err)
	}
	systemProcRoot = dir
	systemPVERoot = ""
	systemKernelShares = func() []scan.KernelShare { return nil }
	// The test trees are not on ZFS: nothing is open unless a test says
	// so (Env.OpenProbe).
	defaultOpenProbe = func(*Plan, map[key]bool) (map[key]bool, error) { return map[key]bool{}, nil }
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// Files zfs rewrite can never process are skipped with
// their reason and never corrected; Member.Unmovable lists the ones the
// rules would move (pinned ones stay on the SSD anyway).
func TestSelectUnrewritable(t *testing.T) {
	files := map[uint64]fileSpec{
		1: {paths: []string{"ok.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		2: {paths: []string{"immutable.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}, immutable: true},
		3: {paths: []string{"append.log"}, size: M, ext: []zfs.Extent{ssd(0, M)}, appendOnly: true},
		4: {paths: []string{"quota-user.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}, uid: 4242},
		5: {paths: []string{"quota-group.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}, gid: 4343},
		// Pinned and immutable with a block on the HDD: pinned, no
		// correction (zfs rewrite can't write it).
		6: {paths: []string{"keep/i.bin"}, size: 2 * M, ext: []zfs.Extent{hdd(0, M), ssd(M, M)}, immutable: true},
	}
	in := input(config.Rules{Pinned: []string{"keep/**"}}, nil, files)
	m := &Member{Name: "tank/d", Below: true, Tree: in.Tree,
		OverQuota: []zfs.QuotaUse{{ID: 4242, Used: 2 * M, Quota: M}, {Group: true, ID: 4343, Used: M, Quota: M}}}
	in.OverQuota = m.overQuota
	s := Select(in)
	if len(s.Move) != 1 || s.Move[0].Ino != 1 || len(s.Correct) != 0 {
		t.Fatalf("move %+v correct %+v", s.Move, s.Correct)
	}
	for r, want := range map[Reason]int{SkipImmutable: 1, SkipAppendOnly: 1, SkipQuota: 2, SkipPinned: 1} {
		if got := s.SkippedTally(r).Files; got != want {
			t.Errorf("%s: %d, want %d", r, got, want)
		}
	}
	var got []string
	for _, u := range m.Unmovable(in.Rules) {
		got = append(got, fmt.Sprintf("%s %q", u.Reason, u.Files))
	}
	want := []string{`immutable ["immutable.bin"]`, `append_only ["append.log"]`, `quota_exceeded ["quota-group.bin" "quota-user.bin"]`}
	if !slices.Equal(got, want) {
		t.Errorf("unmovable %q", got)
	}
	u := m.Unmovable(in.Rules)[2]
	if txt := u.Text(m); txt != QuotaMsg+`: 2 in tank/d ("quota-group.bin", "quota-user.bin"); over_quota: user 4242 (2.0M of 1.0M), group 4343 (1.0M of 1.0M)` {
		t.Errorf("text %q", txt)
	}
}

// SSDBytes and HDDBytes count every file, moved or skipped: a file the
// inventory left out as all on the HDDs by its size, one inside block
// pointers on the SSD.
func TestSelectPlacedBytes(t *testing.T) {
	files := map[uint64]fileSpec{
		1: {paths: []string{"a"}, size: 2 * M, ext: []zfs.Extent{ssd(0, 2*M)}},
		2: {paths: []string{"b"}, size: 3 * M, ext: []zfs.Extent{hdd(0, M), ssd(M, 2*M)}},
		3: {paths: []string{"young"}, size: M, mtime: now, ext: []zfs.Extent{ssd(0, M)}},
		4: {paths: []string{"done"}, size: 5 * M, noInv: true},
		5: {paths: []string{"tiny"}, size: 60, embedded: true},
	}
	in := input(config.Rules{MinAge: config.Duration(time.Hour)}, nil, files)
	i, _ := in.Tree.Index(4)
	in.HDDOnly.set(i)
	s := Select(in)
	if s.SSDBytes != 5*M+60 || s.HDDBytes != 6*M {
		t.Errorf("SSD %d, HDD %d; want %d, %d", s.SSDBytes, s.HDDBytes, 5*M+60, 6*M)
	}
}

// A block reference table that cannot be read: a dataset with
// clone_shared skip does not know its cloned blocks and moving them would
// copy them apart, so it is skipped tonight without an inventory; one
// with move copies them apart anyway: a WARN, its inventory runs. In a
// pool with both only the skip dataset is skipped.
func TestBRTUnreadable(t *testing.T) {
	const (
		get  = "zpool get -Hp -o value bcloneused,bclonesaved tank"
		list = "zfs list -H -p -t filesystem,volume,snapshot -r -o name,objsetid,createtxg,creation,origin tank"
	)
	for _, warn := range []bool{true, false} {
		f := zfstest.New(t)
		f.Fail(get, "boom")
		var buf bytes.Buffer
		e := &Env{ZFS: &zfs.Client{R: f}, Log: slog.New(slog.NewTextHandler(&buf, nil))}
		_, _, _, err := e.clonedBlocks(context.Background(), "tank", warn)
		warned := strings.Contains(buf.String(), `level=WARN msg="`+BRTUnreadableMsg+`" pool=tank`)
		if err == nil || !strings.Contains(err.Error(), "block reference table unreadable") || warned != warn {
			t.Errorf("warn %v: err %v log %s", warn, err, buf.String())
		}
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.bin"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	tree, err := scan.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	const brtErr = "dataset skipped tonight: block reference table unreadable"
	for _, tc := range []struct {
		name  string
		modes []string // clone_shared of tank/d0, tank/d1, …
	}{
		{"skip", []string{config.CloneSkip}},
		{"move", []string{config.CloneMove}},
		{"mixed", []string{config.CloneSkip, config.CloneMove}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := zfstest.New(t)
			f.On("zpool sync tank", "")
			f.Fail(get, "boom")
			f.Fail("zpool status -D -j --json-int tank", "boom")
			// The inventory stops early: enough to see that it ran.
			f.Fail(list, "no list")
			var buf bytes.Buffer
			e := &Env{ZFS: &zfs.Client{R: f}, Log: slog.New(slog.NewTextHandler(&buf, nil)), Now: time.Now}
			var plans []*Plan
			for i, mode := range tc.modes {
				name := fmt.Sprintf("tank/d%d", i)
				plans = append(plans, &Plan{Dataset: config.Dataset{Name: name, Rules: config.Rules{CloneShared: mode}},
					Pool: "tank", Members: []*Member{{Name: name, Mountpoint: dir, Below: true, Tree: tree}}})
			}
			errs := e.planInventory(context.Background(), plans)
			anyMove := false
			for i, mode := range tc.modes {
				msg := fmt.Sprint(errs[i])
				if mode == config.CloneSkip && !strings.Contains(msg, "inventory of tank/d"+fmt.Sprint(i)+" failed, "+brtErr) ||
					mode == config.CloneMove && (strings.Contains(msg, "block reference table") || !strings.Contains(msg, "no list")) {
					t.Errorf("%s (%s): %v", plans[i].Dataset.Name, mode, errs[i])
				}
				anyMove = anyMove || mode == config.CloneMove
			}
			if ran := slices.Contains(f.Calls, list); ran != anyMove {
				t.Errorf("inventory ran %v: %q", ran, f.Calls)
			}
			if warned := strings.Contains(buf.String(), "level=WARN msg=\""+BRTUnreadableMsg+"\""); warned != anyMove {
				t.Errorf("warned %v: %s", warned, buf.String())
			}
		})
	}
}
