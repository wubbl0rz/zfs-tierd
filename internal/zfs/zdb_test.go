package zfs

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// scripted answers the commands of Client.Inventory: the objset list
// (objsets, one answer per call, the last one repeated) and zdb.
type scripted struct {
	objsets []string
	zdb     string
	calls   []string
}

func (s *scripted) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	s.calls = append(s.calls, cmd)
	if !strings.HasPrefix(cmd, "zfs list -H -p -t filesystem,volume,snapshot -r -o name,objsetid,createtxg,creation,origin ") {
		return nil, fmt.Errorf("unexpected command %s", cmd)
	}
	n := 0
	for _, c := range s.calls {
		if strings.HasPrefix(c, "zfs list") {
			n++
		}
	}
	return []byte(s.objsets[min(n, len(s.objsets))-1]), nil
}

func (s *scripted) Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error {
	cmd := strings.Join(append([]string{name}, args...), " ")
	s.calls = append(s.calls, cmd)
	if !strings.HasPrefix(cmd, "zdb -bbbbb -L ") {
		return fmt.Errorf("unexpected command %s", cmd)
	}
	return fn(strings.NewReader(s.zdb))
}

func testdata(t *testing.T, name string) string {
	t.Helper()
	f, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(name, ".gz") {
		if r, err = gzip.NewReader(f); err != nil {
			t.Fatal(err)
		}
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fxDataset is one filesystem of the recorded pool with its files and
// what zdb -dddddd showed for them (testdata/zdb-bbbbb-L-files.json).
type fxDataset struct {
	Name  string
	Cuts  []uint64
	Files []struct {
		Obj     uint64
		Path    string
		Size    uint64
		Btime   int64
		Blksize uint64
		Extents []Extent
	}
}

// The inventory of a recorded pool (2026-12-05, ZFS 2.4.4, special vdev
// 1) equals zdb -dddddd of every dataset, block for block (cuts at every
// birth). The pool: data (recordsize 128K) with snapshots s1 and s2 and
// between them an overwrite, a delete, a truncate, a punched hole, an
// append and new files, then a cp --reflink copy (block cloning) and a
// zfs rewrite -P; a file name with a newline; an embedded file and one of
// zeros only (holes); clone (of data@s1, an overwrite, a new and a
// deleted file); h (recordsize 4K, snapshot, then a whole indirect block
// punched and a truncate to 0 with a sparse write far out: holes of level
// 1 cover the snapshot's blocks); cp2 (copies=2); enc (encrypted with a
// snapshot, key unloaded while zdb ran).
func TestInventoryRecorded(t *testing.T) {
	var sets []fxDataset
	if err := json.Unmarshal([]byte(testdata(t, "zdb-bbbbb-L-files.json")), &sets); err != nil {
		t.Fatal(err)
	}
	r := &scripted{objsets: []string{testdata(t, "zfs-list-objsets.txt")}, zdb: testdata(t, "zdb-bbbbb-L.txt.gz")}
	var wants []Want
	for _, d := range sets {
		files := map[uint64]FileInfo{}
		for _, f := range d.Files {
			files[f.Obj] = FileInfo{Size: f.Size, Btime: time.Unix(f.Btime, 0), Blksize: f.Blksize}
		}
		wants = append(wants, Want{Name: d.Name, Lay: Layout{Cuts: d.Cuts}, File: func(o uint64) (FileInfo, bool) {
			fi, ok := files[o]
			return fi, ok
		}})
	}
	inv, err := (&Client{R: byName(r)}).Inventory(context.Background(), "tiertest-fx", Placement{Special: map[uint64]bool{1: true}}, wants)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{
		"zfs list -H -p -t filesystem,volume,snapshot -r -o name,objsetid,createtxg,creation,origin tiertest-fx",
		"zdb -bbbbb -L tiertest-fx",
		"zfs list -H -p -t filesystem,volume,snapshot -r -o name,objsetid,createtxg,creation,origin tiertest-fx",
	}; !reflect.DeepEqual(r.calls, want) {
		t.Errorf("calls %q", r.calls)
	}
	blocks := 0
	for i, d := range sets {
		if inv.Err[i] != nil || len(inv.Unparseable[i]) > 0 {
			t.Fatalf("%s: %v %v", d.Name, inv.Err[i], inv.Unparseable[i])
		}
		for _, f := range d.Files {
			got := inv.Files[i][f.Obj].Extents
			if len(got) == 0 && len(f.Extents) == 0 {
				continue
			}
			if !reflect.DeepEqual(got, f.Extents) {
				t.Errorf("%s %q (object %d):\n got  %v\n want %v", d.Name, f.Path, f.Obj, got, f.Extents)
			}
			blocks += len(got)
		}
	}
	if blocks < 20 || inv.MaxBirth == 0 || inv.Lines < 3000 {
		t.Errorf("%d extents, max birth %d, %d lines", blocks, inv.MaxBirth, inv.Lines)
	}
	// A few by hand: tiny.txt is embedded, zeros.bin all holes;
	// sparse.bin was rewritten with -P onto the HDD (logical birth
	// kept, physical birth new); the punched indirect block of h/l1.bin
	// hides the snapshot's blocks there.
	byPath := map[string][]Extent{}
	for i, d := range sets {
		for _, f := range d.Files {
			byPath[d.Name+"/"+f.Path] = inv.Files[i][f.Obj].Extents
		}
	}
	// Only tiny.txt has its data in a block pointer (the clone through
	// its origin); zeros.bin is all holes.
	for i, d := range sets {
		var got []string
		for _, f := range d.Files {
			if inv.Embedded[i][f.Obj] {
				got = append(got, f.Path)
			}
		}
		want := "[]"
		if d.Name == "tiertest-fx/data" || d.Name == "tiertest-fx/clone" {
			want = "[tiny.txt]"
		}
		if fmt.Sprint(got) != want {
			t.Errorf("%s: embedded %v, want %s", d.Name, got, want)
		}
	}
	for p, want := range map[string]string{
		"tiertest-fx/data/tiny.txt":   "[]",
		"tiertest-fx/data/zeros.bin":  "[]",
		"tiertest-fx/data/sparse.bin": "[{524288 131072 hdd 22}]",
		"tiertest-fx/h/l1.bin":        "[{0 4194304 ssd 26}]",
	} {
		if got := fmt.Sprint(byPath[p]); got != want {
			t.Errorf("%s: %s, want %s", p, got, want)
		}
	}
}

// Gang blocks (recorded 2026-12-05 on a fragmented throwaway pool,
// trimmed to the file's lines): the DVAs point at the gang header, the
// word "gang" replaces "contiguous"; they count like any other block.
func TestInventoryGang(t *testing.T) {
	r := &scripted{objsets: []string{testdata(t, "zfs-list-objsets-gang.txt")}, zdb: testdata(t, "zdb-bbbbb-gang.txt")}
	inv, err := (&Client{R: byName(r)}).Inventory(context.Background(), "tiertest-gang", Placement{Special: map[uint64]bool{}}, []Want{{
		Name: "tiertest-gang/big", File: func(o uint64) (FileInfo, bool) { return FileInfo{Size: 7864320, Blksize: 131072}, o == 2 }}})
	if err != nil || inv.Err[0] != nil {
		t.Fatal(err, inv.Err)
	}
	if got := inv.Files[0][2].Extents; len(got) != 1 || got[0].Length != 7864320 || got[0].Class != ClassHDD {
		t.Errorf("got %v", got)
	}
}

// line is a block line of `zdb -bbbbb -L`.
func line(objset, obj uint64, lvl int, off uint64, body string) string {
	return fmt.Sprintf("objset %d object %d level %d offset 0x%x %s\n", objset, obj, lvl, off, body)
}

func l0(vdev int, size, birth uint64) string {
	return fmt.Sprintf("DVA[0]=<%d:1000:%x> [L0 ZFS plain file] fletcher4 uncompressed unencrypted LE contiguous unique single size=%xL/%xP birth=%dL/%dP fill=1 cksum=0:0:0:0", vdev, size, size, size, birth, birth)
}

func hole(lvl int, size, birth uint64) string {
	return fmt.Sprintf("HOLE [L%d ZFS plain file] size=%xL birth=%dL", lvl, size, birth)
}

func bbbbb(lines ...string) string {
	return "\nTraversing all blocks ...\n\n" + strings.Join(lines, "") + "\n\tbp count:                  1\n\tganged count:                0\n"
}

const objsetHead = "tank\t54\t1\t1000\t-\n"

func inventoryOf(t *testing.T, objsets []string, zdb string, files map[uint64]FileInfo) (*Inventory, error) {
	t.Helper()
	r := &scripted{objsets: objsets, zdb: zdb}
	return (&Client{R: byName(r)}).Inventory(context.Background(), "tank", Placement{Special: map[uint64]bool{1: true}}, []Want{{
		Name: "tank/fs",
		File: func(o uint64) (FileInfo, bool) { fi, ok := files[o]; return fi, ok },
	}})
}

func embedded(size, birth uint64) string {
	return fmt.Sprintf("EMBEDDED [L0 ZFS plain file] et=0 lz4 size=%xL/15P birth=%dL", size, birth)
}

// Files whose data lies in an embedded block pointer are reported as
// such; empty files, files of holes only, blocks beyond the end of the
// file and embedded blocks the head has overwritten with a hole are not.
// A file with a placed block as well is placed as usual.
func TestInventoryEmbedded(t *testing.T) {
	objsets := []string{objsetHead + "tank/fs\t100\t5\t1000\t-\ntank/fs@s1\t101\t10\t2000\t-\n"}
	zdb := bbbbb(
		line(101, 2, 0, 0, embedded(0x200, 8)), // only in the snapshot, head unchanged
		line(100, 3, 0, 0, hole(0, 0x20000, 12)),
		line(100, 4, 0, 0, embedded(0x200, 12)), // truncated to 0 since
		line(101, 5, 0, 0, embedded(0x200, 8)),
		line(100, 5, 0, 0, hole(0, 0x200, 12)), // the head's hole wins
		line(100, 6, 0, 0, embedded(0x20000, 12)),
		line(100, 6, 0, 0x20000, l0(1, 0x20000, 12)),
		line(100, 8, 0, 0, embedded(0x200, 12)),
	)
	files := map[uint64]FileInfo{
		2: {Size: 4, Blksize: 0x200},
		3: {Size: 0x20000, Blksize: 0x20000},
		4: {Size: 0, Blksize: 0x200},
		5: {Size: 19, Blksize: 0x200},
		6: {Size: 0x40000, Blksize: 0x20000},
		7: {Size: 0}, // no block at all
		8: {Size: 19, Blksize: 0x200},
	}
	inv, err := inventoryOf(t, objsets, zdb, files)
	if err != nil || inv.Err[0] != nil {
		t.Fatal(err, inv.Err)
	}
	if got := fmt.Sprint(slices.Sorted(maps.Keys(inv.Embedded[0]))); got != "[2 8]" {
		t.Errorf("embedded %s, want [2 8]", got)
	}
	if got := fmt.Sprint(slices.Sorted(maps.Keys(inv.Files[0]))); got != "[6]" {
		t.Errorf("placed %s, want [6]", got)
	}
	if got := fmt.Sprint(inv.Files[0][6].Extents); got != "[{131072 131072 ssd 12}]" {
		t.Errorf("object 6: %s", got)
	}

	// With Want.Embedded the objects go there, in ascending order.
	var got []uint64
	r := &scripted{objsets: objsets, zdb: zdb}
	inv, err = (&Client{R: byName(r)}).Inventory(context.Background(), "tank", Placement{Special: map[uint64]bool{1: true}}, []Want{{
		Name:     "tank/fs",
		File:     func(o uint64) (FileInfo, bool) { fi, ok := files[o]; return fi, ok },
		Embedded: func(o uint64) { got = append(got, o) },
	}})
	if err != nil || inv.Err[0] != nil {
		t.Fatal(err, inv.Err)
	}
	if fmt.Sprint(got) != "[2 8]" || inv.Embedded[0] != nil {
		t.Errorf("callback %v, map %v", got, inv.Embedded[0])
	}
}

// The block reference table of a pool with block-cloned data (recorded
// 2026-12-05 on ZFS 2.4.4: an 8 MiB file copied twice with cp, 64
// entries on the special mirror, vdev 2).
func TestParseBRT(t *testing.T) {
	b, err := os.ReadFile("testdata/zdb-TTTT.txt")
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseBRT(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 64 || !m.Has(DVA{2, 0x101000}) || m.Has(DVA{2, 0x1000}) || !slices.IsSortedFunc(m, cmpDVA) {
		t.Fatalf("%d entries: %v", len(m), m)
	}
	// Every entry is found, nothing next to one.
	for _, l := range strings.Split(string(b), "\n") {
		var v, o, n uint64
		if _, err := fmt.Sscanf(l, "%d:%x %d", &v, &o, &n); err != nil {
			continue
		}
		if !m.Has(DVA{v, o}) || m.Has(DVA{v, o + 1}) || m.Has(DVA{v + 1, o}) {
			t.Errorf("lookup of %d:%x wrong", v, o)
		}
	}
	if (BRT)(nil).Has(DVA{2, 0x101000}) {
		t.Error("nil table has an entry")
	}
	for _, empty := range []string{"BRT: empty\n", "BRT: unsupported on this pool\n", ""} {
		if m, err := ParseBRT(strings.NewReader(empty)); err != nil || len(m) != 0 {
			t.Errorf("%q: %v %v", empty, m, err)
		}
	}
	for _, bad := range []string{"2:1000 1\n", "BRT: x\n\nDVA REFCNT\n2:zz 1\n", "DVA REFCNT\nsomething else\n"} {
		if _, err := ParseBRT(strings.NewReader(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Blocks whose first DVA is in the block reference table are cloned;
// blocks on a removed (indirect) vdev and on no special vdev are of
// unknown class.
func TestInventoryClonedIndirect(t *testing.T) {
	objsets := []string{objsetHead + "tank/fs\t100\t5\t1000\t-\n"}
	blk := func(dvas string) string {
		return dvas + " [L0 ZFS plain file] fletcher4 uncompressed unencrypted LE contiguous unique single size=20000L/20000P birth=8L/8P fill=1 cksum=0:0:0:0"
	}
	zdb := bbbbb(
		line(100, 2, 0, 0, blk("DVA[0]=<1:40000:20000>")),
		line(100, 2, 0, 0x20000, blk("DVA[0]=<1:60000:20000>")), // cloned
		line(100, 2, 0, 0x40000, blk("DVA[0]=<1:80000:20000>")),
		line(100, 2, 0, 0x60000, blk("DVA[0]=<3:80000:20000>")),                        // indirect
		line(100, 2, 0, 0x80000, blk("DVA[0]=<3:a0000:20000> DVA[1]=<1:a0000:20000>")), // indirect + special: SSD
		line(100, 2, 0, 0xa0000, blk("DVA[0]=<0:a0000:20000>")),
	)
	r := &scripted{objsets: objsets, zdb: zdb}
	inv, err := (&Client{R: byName(r)}).Inventory(context.Background(), "tank",
		Placement{Special: map[uint64]bool{1: true}, Indirect: map[uint64]bool{3: true}, Cloned: BRT{{1, 0x60000}, {1, 0xa0000}}},
		[]Want{{Name: "tank/fs", File: func(o uint64) (FileInfo, bool) { return FileInfo{Size: 0xc0000, Blksize: 0x20000}, o == 2 }}})
	if err != nil || inv.Err[0] != nil {
		t.Fatal(err, inv.Err)
	}
	want := "[{0 131072 ssd 8} {131072 131072 ssd 8 cloned} {262144 131072 ssd 8} {393216 131072 unknown 8} {524288 131072 ssd 8} {655360 131072 hdd 8}]"
	if got := fmt.Sprint(inv.Files[0][2].Extents); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// A snapshot taken before a file was created cannot hold it: its blocks
// under the same object number belong to an earlier file (object number
// reuse, measured 2026-12-05: after about 131072 freed dnodes). The
// creation time (btime) decides, not the generation number: zfs receive
// copies that from the source (measured: gen 224 against a block birth
// of 9 on the target).
func TestInventoryBtime(t *testing.T) {
	objsets := []string{objsetHead + "tank/fs\t100\t5\t1000\t-\ntank/fs@s1\t101\t10\t2000\t-\n"}
	// Snapshot s1: object 2 with 2 blocks on the SSD; head: block 1
	// rewritten on the HDD.
	zdb := bbbbb(line(101, 2, 0, 0, l0(1, 0x20000, 8)), line(101, 2, 0, 0x20000, l0(1, 0x20000, 8)),
		line(100, 2, 0, 0x20000, l0(0, 0x20000, 20)))
	for _, tc := range []struct {
		btime int64
		want  string
	}{
		{1500, "[{0 131072 ssd 8} {131072 131072 hdd 20}]"}, // created before s1
		{2000, "[{0 131072 ssd 8} {131072 131072 hdd 20}]"}, // the same second: kept
		{2001, "[{131072 131072 hdd 20}]"},                  // created after s1: a new file
		{0, "[{0 131072 ssd 8} {131072 131072 hdd 20}]"},    // unknown: kept
	} {
		fi := FileInfo{Size: 0x40000, Blksize: 0x20000}
		if tc.btime != 0 {
			fi.Btime = time.Unix(tc.btime, 0)
		}
		inv, err := inventoryOf(t, objsets, zdb, map[uint64]FileInfo{2: fi})
		if err != nil || inv.Err[0] != nil {
			t.Fatal(err, inv.Err)
		}
		if got := fmt.Sprint(inv.Files[0][2].Extents); got != tc.want {
			t.Errorf("btime %d: %s, want %s", tc.btime, got, tc.want)
		}
	}
}

// A hole of an indirect block covers (lsize/128)^level data blocks:
// whole ranges of the snapshot's blocks are gone. Without the data
// block size its range is unknown: the file is unparseable.
func TestInventoryIndirectHole(t *testing.T) {
	objsets := []string{objsetHead + "tank/fs\t100\t5\t1000\t-\ntank/fs@s1\t101\t10\t2000\t-\n"}
	var lines []string
	for i := range uint64(4) {
		lines = append(lines, line(101, 2, 0, i*0x1000, l0(1, 0x1000, 8)))
		lines = append(lines, line(101, 2, 0, 0x400000+i*0x1000, l0(1, 0x1000, 8)))
	}
	// 128K indirect blocks: 1024 pointers, 4M of 4K blocks.
	lines = append(lines, line(100, 2, 1, 0x400000, hole(1, 0x20000, 20)))
	zdb := bbbbb(lines...)
	inv, err := inventoryOf(t, objsets, zdb, map[uint64]FileInfo{2: {Size: 0x800000, Blksize: 0x1000}})
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(inv.Files[0][2].Extents); got != "[{0 16384 ssd 8}]" {
		t.Errorf("got %s", got)
	}
	inv, err = inventoryOf(t, objsets, zdb, map[uint64]FileInfo{2: {Size: 0x800000}})
	if err != nil {
		t.Fatal(err)
	}
	if !inv.Unparseable[0][2] {
		t.Errorf("no block size: %v %v", inv.Files[0], inv.Unparseable[0])
	}
}

// Blocks at or beyond the end of the file (written before it shrank and
// still in a snapshot) are dropped; the last one keeps its whole size.
func TestInventoryClamp(t *testing.T) {
	objsets := []string{objsetHead + "tank/fs\t100\t5\t1000\t-\ntank/fs@s1\t101\t10\t2000\t-\n"}
	zdb := bbbbb(line(101, 2, 0, 0, l0(1, 0x20000, 8)), line(101, 2, 0, 0x20000, l0(1, 0x20000, 8)),
		line(101, 2, 0, 0x40000, l0(1, 0x20000, 8)))
	inv, err := inventoryOf(t, objsets, zdb, map[uint64]FileInfo{2: {Size: 0x20001, Blksize: 0x20000}})
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(inv.Files[0][2].Extents); got != "[{0 262144 ssd 8}]" {
		t.Errorf("got %s", got)
	}
}

// Lines the parser does not understand: up to BadLineLimit mark their
// objects unparseable, more fail the inventory. Lines of other types and
// objects nobody asked for are not looked at.
func TestInventoryBadLines(t *testing.T) {
	objsets := []string{objsetHead + "tank/fs\t100\t5\t1000\t-\n"}
	good := line(100, 2, 0, 0, l0(1, 0x20000, 8))
	weird := line(100, 3, 0, 0, strings.Replace(l0(1, 0x20000, 8), "DVA[0]=", "XVA[0]=", 1))
	other := line(100, 1, 0, 0, "DVA[0]=<1:1000:1000> [L0 ZFS directory] who knows")
	notAsked := line(100, 9, 0, 0, "[L0 ZFS plain file] what is this")
	files := map[uint64]FileInfo{2: {Size: 0x20000, Blksize: 0x20000}, 3: {Size: 0x20000, Blksize: 0x20000}}
	inv, err := inventoryOf(t, objsets, bbbbb(good, weird, other, notAsked), files)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(inv.Unparseable[0], map[uint64]bool{3: true}) || inv.Files[0][2].SSDBytes() != 0x20000 {
		t.Errorf("unparseable %v files %v", inv.Unparseable[0], inv.Files[0])
	}
	many := []string{good}
	for range BadLineLimit + 1 {
		many = append(many, weird)
	}
	var fe *FormatError
	if _, err := inventoryOf(t, objsets, bbbbb(many...), files); !errors.As(err, &fe) {
		t.Errorf("too many bad lines: %v", err)
	}
}

// zdb's own complaints between the block lines, block lines after the
// statistics, output cut short: the inventory fails.
func TestInventoryRejects(t *testing.T) {
	objsets := []string{objsetHead + "tank/fs\t100\t5\t1000\t-\n"}
	good := line(100, 2, 0, 0, l0(1, 0x20000, 8))
	for name, out := range map[string]string{
		"empty":         "",
		"other output":  "something completely different\n",
		"error line":    "\nTraversing all blocks ...\n\n" + good + "zdb_blkptr_cb: Got error 52 reading <100, 2, 0, 1>  -- skipping\n" + good + "\n\tbp count: 2\n",
		"no trailer":    "\nTraversing all blocks ...\n\n" + good,
		"after trailer": bbbbb(good) + good,
	} {
		var fe *FormatError
		if _, err := inventoryOf(t, objsets, out, map[uint64]FileInfo{2: {Size: 1}}); !errors.As(err, &fe) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// zdb -bbbbb lists the blocks of the pool's free lists as "[deferred
// free] <blkptr>" before the traversal (zdb.c count_block_cb): skipped,
// they belong to no file. Recorded 2026-12-05 on ZFS 2.4.4 right after
// "zfs destroy" of a dataset with 262,144 dedup'd 4K blocks (async
// destroy: 122,302 such lines; the snippet keeps the first 5 and the
// last 20, with placed, embedded and plain-file blocks).
func TestInventoryDeferredFree(t *testing.T) {
	out := testdata(t, "zdb-bbbbb-deferred.txt.gz")
	st, err := readBlocks(strings.NewReader(out), Placement{Special: map[uint64]bool{1: true}}, func(uint64, uint64) bool { return true }, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if st.lines != 1645 || st.badLines != 0 {
		t.Errorf("lines %d, bad %d", st.lines, st.badLines)
	}
	// A deferred plain-file block of a wanted object is not its block.
	objsets := []string{objsetHead + "tank/fs\t100\t5\t1000\t-\n"}
	zdb := "\nTraversing all blocks ...\n\n[deferred free] " + l0(1, 0x20000, 7) + "\n" +
		strings.TrimPrefix(bbbbb(line(100, 2, 0, 0, l0(0, 0x20000, 8))), "\nTraversing all blocks ...\n\n")
	inv, err := inventoryOf(t, objsets, zdb, map[uint64]FileInfo{2: {Size: 0x20000, Blksize: 0x20000}})
	if err != nil || inv.Err[0] != nil {
		t.Fatal(err, inv.Err)
	}
	if got := fmt.Sprint(inv.Files[0][2].Extents); got != "[{0 131072 hdd 8}]" {
		t.Errorf("got %s", got)
	}
	// Only before the block list.
	bad := bbbbb(line(100, 2, 0, 0, l0(0, 0x20000, 8)), "[deferred free] "+l0(1, 0x20000, 7)+"\n")
	var fe *FormatError
	if _, err := inventoryOf(t, objsets, bad, map[uint64]FileInfo{2: {Size: 1}}); !errors.As(err, &fe) {
		t.Errorf("deferred free line after a block line: %v", err)
	}
}

// Snapshots created or destroyed while zdb ran are in only one of the
// two lists: the chains are united, their blocks count. A change the
// merge cannot follow (another origin, a reused objset ID) sets Err of
// that filesystem only.
func TestInventoryRace(t *testing.T) {
	fs := objsetHead + "tank/fs\t100\t5\t1000\t-\ntank/other\t200\t5\t1000\t-\n"
	// s1 destroyed after the first list, s2 created before the second.
	before := fs + "tank/fs@s1\t101\t10\t2000\t-\n"
	after := fs + "tank/fs@s2\t102\t12\t2500\t-\n"
	zdb := bbbbb(line(101, 2, 0, 0, l0(1, 0x20000, 8)), line(102, 2, 0, 0x20000, l0(1, 0x20000, 11)),
		line(200, 2, 0, 0, l0(1, 0x20000, 8)))
	files := map[uint64]FileInfo{2: {Size: 0x40000, Blksize: 0x20000}}
	r := &scripted{objsets: []string{before, after}, zdb: zdb}
	want := func(o uint64) (FileInfo, bool) { fi, ok := files[o]; return fi, ok }
	inv, err := (&Client{R: byName(r)}).Inventory(context.Background(), "tank", Placement{Special: map[uint64]bool{1: true}},
		[]Want{{Name: "tank/fs", File: want, Lay: Layout{Cuts: []uint64{8}}}, {Name: "tank/other", File: want}})
	if err != nil || inv.Err[0] != nil {
		t.Fatal(err, inv.Err)
	}
	if got := fmt.Sprint(inv.Files[0][2].Extents); got != "[{0 131072 ssd 8} {131072 131072 ssd 11}]" {
		t.Errorf("got %s", got)
	}
	for name, after := range map[string]string{
		"reused ID":  fs + "tank/fs@s3\t101\t30\t3000\t-\n",
		"new origin": objsetHead + "tank/fs\t100\t5\t1000\ttank/x@y\ntank/other\t200\t5\t1000\t-\ntank/x\t300\t1\t1\t-\ntank/x@y\t301\t2\t1\t-\n",
		"gone":       objsetHead + "tank/other\t200\t5\t1000\t-\n",
	} {
		r := &scripted{objsets: []string{before, after}, zdb: zdb}
		inv, err := (&Client{R: byName(r)}).Inventory(context.Background(), "tank", Placement{Special: map[uint64]bool{1: true}},
			[]Want{{Name: "tank/fs", File: want}, {Name: "tank/other", File: want}})
		if err != nil || inv.Err[0] == nil || inv.Err[1] != nil || inv.Files[1][2].SSDBytes() != 0x20000 {
			t.Errorf("%s: %v %v %v", name, err, inv.Err, inv.Files)
		}
	}
}

// A clone: its own blocks first, then the origin snapshot and the
// origin's older snapshots; the origin's head and newer snapshots never.
func TestInventoryClone(t *testing.T) {
	objsets := []string{objsetHead +
		"tank/base\t100\t5\t1000\t-\ntank/base@old\t101\t8\t1500\t-\ntank/base@o\t102\t10\t2000\t-\ntank/base@new\t103\t20\t3000\t-\n" +
		"tank/fs\t200\t11\t2000\ttank/base@o\n"}
	zdb := bbbbb(
		line(101, 2, 0, 0, l0(1, 0x20000, 6)),        // in the clone
		line(102, 2, 0, 0x20000, l0(1, 0x20000, 9)),  // in the clone
		line(103, 2, 0, 0x40000, l0(0, 0x20000, 15)), // the origin after the clone: not
		line(100, 2, 0, 0x60000, l0(0, 0x20000, 25)), // the origin's head: not
		line(200, 2, 0, 0x20000, l0(0, 0x20000, 30)), // the clone's own
	)
	inv, err := inventoryOf(t, objsets, zdb, map[uint64]FileInfo{2: {Size: 0x80000, Blksize: 0x20000}})
	if err != nil || inv.Err[0] != nil {
		t.Fatal(err, inv.Err)
	}
	if got := fmt.Sprint(inv.Files[0][2].Extents); got != "[{0 131072 ssd 6} {131072 131072 hdd 30}]" {
		t.Errorf("got %s", got)
	}
}

// check's probe: the first plain-file data blocks of the pool parse.
func TestInventoryProbe(t *testing.T) {
	r := &scripted{zdb: testdata(t, "zdb-bbbbb-L.txt.gz")}
	res, err := (&Client{R: byName(r)}).InventoryProbe(context.Background(), "tiertest-fx", map[uint64]bool{1: true})
	if err != nil || res.FileBlocks != probeBlocks || res.SSDBlocks == 0 {
		t.Fatalf("%+v %v", res, err)
	}
	r.zdb = bbbbb(line(100, 2, 0, 0, strings.Replace(l0(1, 0x20000, 8), "birth=", "born=", 1)))
	if _, err := (&Client{R: byName(r)}).InventoryProbe(context.Background(), "tank", nil); err == nil {
		t.Error("bad line accepted")
	}
}

// Lines of objsets in no wanted chain are skipped after the objset number
// (most lines of a pool with untiered zvols): not parsed, so not even a
// line that would not parse counts. Lines of objsets not in the list
// (created during the run) are still parsed.
func TestInventorySkipsOtherObjsets(t *testing.T) {
	objsets := []string{objsetHead + "tank/fs\t100\t5\t1000\t-\n" + "tank/vm\t200\t6\t1000\t-\n"}
	good := line(100, 2, 0, 0, l0(1, 0x20000, 8))
	zvol := line(200, 1, 0, 0, "DVA[0]=<0:1000:200> [L0 zvol object] fletcher4 lz4 unencrypted LE contiguous unique single size=4000L/200P birth=9L/9P fill=1 cksum=0:0:0:0")
	weird := line(200, 2, 0, 0, "[L0 ZFS plain file] what is this")
	lines := []string{good}
	for range BadLineLimit + 1 {
		lines = append(lines, zvol, weird)
	}
	// Created during the run: parsed, its plain-file lines kept for any
	// wanted object.
	lines = append(lines, line(300, 2, 0, 0x20000, l0(0, 0x20000, 9)))
	files := map[uint64]FileInfo{2: {Size: 0x40000, Blksize: 0x20000}}
	inv, err := inventoryOf(t, objsets, bbbbb(lines...), files)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Err[0] != nil || len(inv.Unparseable[0]) != 0 || inv.Lines != len(lines) {
		t.Fatalf("err %v unparseable %v lines %d", inv.Err[0], inv.Unparseable[0], inv.Lines)
	}
	if got := fmt.Sprint(inv.Files[0][2].Extents); got != "[{0 131072 ssd 8}]" {
		t.Errorf("got %s", got)
	}
	// Without the fast path the same lines fail the inventory.
	var fe *FormatError
	if _, err := readBlocks(strings.NewReader(bbbbb(lines...)), Placement{}, func(objset, _ uint64) bool { return objset == 300 }, nil, 0); !errors.As(err, &fe) {
		t.Errorf("without skip: %v", err)
	}
}

// The skip fast path changes nothing for the objsets read: the same runs
// and bad objects with and without it (recorded output).
func TestReadBlocksSkipSame(t *testing.T) {
	out := testdata(t, "zdb-bbbbb-L.txt.gz")
	keep := func(objset, _ uint64) bool { return objset == 151 || objset == 157 || objset == 162 }
	pl := Placement{Special: map[uint64]bool{1: true}}
	all, err := readBlocks(strings.NewReader(out), pl, keep, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	fast, err := readBlocks(strings.NewReader(out), pl, keep, func(objset uint64) bool { return !keep(objset, 0) }, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all.runs) != 3 || fast.lines != all.lines || fast.maxBirth != all.maxBirth || !reflect.DeepEqual(fast.bad, all.bad) {
		t.Fatalf("runs %d lines %d/%d birth %d/%d", len(all.runs), fast.lines, all.lines, fast.maxBirth, all.maxBirth)
	}
	for id, rs := range all.runs {
		var a, b []packedRun
		for i := range rs.n {
			a = append(a, *rs.at(i))
		}
		for i := range fast.runs[id].n {
			b = append(b, *fast.runs[id].at(i))
		}
		if !reflect.DeepEqual(a, b) {
			t.Errorf("objset %d differs", id)
		}
	}
}

func TestLeadingObjset(t *testing.T) {
	for in, want := range map[string]int64{
		"objset 0 object 0":            0,
		"objset 2322 object 1 level 0": 2322,
		"objset 18446744073 x":         18446744073,
		"objset  1":                    -1,
		"objset 12a object":            -1,
		"objset 123":                   -1,
		"objset 12345678901234567890 ": -1, // too long for uint64
		"objset ":                      -1,
	} {
		id, ok := leadingObjset([]byte(in))
		if ok != (want >= 0) || ok && id != uint64(want) {
			t.Errorf("%q: %d %v", in, id, ok)
		}
	}
}

// byName wraps the runner of a test written against `zdb <opts> <pool>`
// (zfstest.Plain, which this package cannot import): it answers zpool
// status -j for zdbPool and hands zdb -e calls on by pool name.
func byName(r Runner) Runner { return &nameRunner{r: r} }

type nameRunner struct {
	r    Runner
	pool string
}

const nameGUID = 4242

func (n *nameRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "zpool" && len(args) == 4 && args[0] == "status" {
		n.pool = args[3]
		return fmt.Appendf(nil, `{"pools":{%[1]q:{"pool_guid":%[2]d,"vdevs":{%[1]q:{"vdevs":{"d":{"path":"/dev/d"}}}}}}}`, n.pool, nameGUID), nil
	}
	return n.r.Run(ctx, name, n.args(name, args)...)
}

func (n *nameRunner) Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error {
	return n.r.Stream(ctx, fn, name, n.args(name, args)...)
}

func (n *nameRunner) args(name string, args []string) []string {
	z := zdbPool{GUID: nameGUID, Leaves: []string{"/dev/d"}}
	if name != "zdb" || len(args) < 4 || !slices.Equal(args[:3], z.args(nil)[:3]) {
		return args
	}
	for i, a := range args {
		if a == fmt.Sprint(nameGUID) {
			return append(append(slices.Clone(args[3:i]), n.pool), args[i+1:]...)
		}
	}
	return args
}
