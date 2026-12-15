//go:build integration

// The zdb -bbbbb inventory against zdb -dddddd: the
// merge of the snapshot and clone chain must give the same placement,
// block for block, as zdb's dump of each dataset.
package test

import (
	"bufio"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

// block is one L0 data block of a file: where (class), when (physical
// birth) and how big (logical size).
type block struct {
	class zfs.Class
	birth uint64
	lsize uint64
}

var (
	// "        257    2   128K     4K   132K     512     8M  100.00  ZFS plain file (K=inherit) (Z=inherit=lz4)"
	dumpRowRe = regexp.MustCompile(`^\s*(\d+)\s+\d+\s+\S+\s+\S+\s+\S+\s+\S+\s+\S+\s+[\d.]+\s+ZFS plain file`)
	// "            1000   L0 1:8022000:1000 1000L/1000P F=1 B=11/11 cksum=…"
	dumpL0Re = regexp.MustCompile(`^\s*([0-9a-f]+)\s+L0 (.*)$`)
	dumpDVA  = regexp.MustCompile(`^(\d+):[0-9a-f]+:[0-9a-f]+G?$`)
)

// dumpBlocks parses `zdb -dddddd <ds> 0:-1:f` (the names are the
// test's own, no newlines): object → offset → block. Holes and embedded
// blocks have no placement and are left out.
func dumpBlocks(t *testing.T, ds string, special map[uint64]bool) map[uint64]map[uint64]block {
	t.Helper()
	out, err := exec.Command("zdb", "-dddddd", ds, "0:-1:f").Output()
	if err != nil {
		t.Fatalf("zdb -dddddd %s: %v", ds, err)
	}
	res := map[uint64]map[uint64]block{}
	var obj uint64
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if m := dumpRowRe.FindStringSubmatch(sc.Text()); m != nil {
			obj, _ = strconv.ParseUint(m[1], 10, 64)
			continue
		}
		m := dumpL0Re.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		off, _ := strconv.ParseUint(m[1], 16, 64)
		b := block{class: zfs.ClassHDD}
		ndva := 0
		for _, tok := range strings.Fields(m[2]) {
			if d := dumpDVA.FindStringSubmatch(tok); d != nil {
				ndva++
				if id, _ := strconv.ParseUint(d[1], 10, 64); special[id] {
					b.class = zfs.ClassSSD
				}
			} else if l, ok := strings.CutSuffix(tok, "P"); ok && strings.Contains(l, "L/") && b.lsize == 0 {
				b.lsize, _ = strconv.ParseUint(strings.Split(l, "L/")[0], 16, 64)
			} else if bt, ok := strings.CutPrefix(tok, "B="); ok {
				_, p, _ := strings.Cut(bt, "/")
				b.birth, _ = strconv.ParseUint(p, 10, 64)
			}
		}
		if ndva == 0 {
			continue // a hole or an embedded block
		}
		if b.birth == 0 || b.lsize == 0 {
			t.Fatalf("zdb -dddddd %s: %q", ds, sc.Text())
		}
		if res[obj] == nil {
			res[obj] = map[uint64]block{}
		}
		res[obj][off] = b
	}
	return res
}

// truthExtents merges the blocks of one file like the inventory with a
// cut at every birth: contiguous, same class, same birth.
func truthExtents(bs map[uint64]block) []zfs.Extent {
	var out []zfs.Extent
	for _, o := range slices.Sorted(mapKeys(bs)) {
		b := bs[o]
		if n := len(out); n > 0 {
			last := &out[n-1]
			if last.Class == b.class && last.Birth == b.birth && last.Offset+last.Length == o {
				last.Length += b.lsize
				continue
			}
		}
		out = append(out, zfs.Extent{Offset: o, Length: b.lsize, Class: b.class, Birth: b.birth})
	}
	return out
}

func mapKeys[V any](m map[uint64]V) func(func(uint64) bool) {
	return func(yield func(uint64) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// fileInfo is what the inventory needs from the scan.
func fileInfo(f *scan.File) zfs.FileInfo {
	return zfs.FileInfo{Size: uint64(f.Size), Btime: f.Btime, Blksize: uint64(f.Blksize)}
}

// compareInventory runs one -bbbbb inventory for the given filesystems
// of pool p and compares every file with zdb -dddddd of its dataset.
// It returns the number of blocks compared.
func compareInventory(t *testing.T, p string, datasets ...string) int {
	t.Helper()
	ctx := context.Background()
	c := zfs.New()
	run(t, "zpool", "sync", p)
	vs, err := c.TopVdevs(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	special := zfs.SpecialIDs(vs)
	trees := make([]*scan.Tree, len(datasets))
	truth := make([]map[uint64]map[uint64]block, len(datasets))
	wants := make([]zfs.Want, len(datasets))
	for i, ds := range datasets {
		mp := strings.TrimSpace(run(t, "zfs", "get", "-H", "-o", "value", "mountpoint", ds))
		if trees[i], err = scan.Walk(mp); err != nil {
			t.Fatal(err)
		}
		truth[i] = dumpBlocks(t, ds, special)
		// A cut at every birth: extents then merge equal births only.
		var cuts []uint64
		for _, bs := range truth[i] {
			for _, b := range bs {
				cuts = append(cuts, b.birth)
			}
		}
		slices.Sort(cuts)
		tree := trees[i]
		wants[i] = zfs.Want{Name: ds, Lay: zfs.Layout{Cuts: slices.Compact(cuts)}, File: func(o uint64) (zfs.FileInfo, bool) {
			size, btime, blksize, ok := tree.Info(o)
			if !ok {
				return zfs.FileInfo{}, false
			}
			return zfs.FileInfo{Size: uint64(size), Btime: btime, Blksize: uint64(blksize)}, true
		}}
	}
	inv, err := c.Inventory(ctx, p, zfs.Placement{Special: special}, wants)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for i, ds := range datasets {
		if inv.Err[i] != nil || len(inv.Unparseable[i]) > 0 {
			t.Fatalf("%s: err %v unparseable %v", ds, inv.Err[i], inv.Unparseable[i])
		}
		diffs := 0
		for ino, f := range trees[i].Files() {
			want := truthExtents(truth[i][ino])
			got := inv.Files[i][ino].Extents
			n += len(truth[i][ino])
			if !slices.Equal(got, want) {
				diffs++
				if diffs <= 5 {
					t.Errorf("%s %s (object %d, size %d):\n got  %v\n want %v", ds, f.Paths[0], ino, f.Size, got, want)
				}
			}
		}
		if diffs > 0 {
			t.Errorf("%s: %d of %d files differ", ds, diffs, trees[i].Len())
		}
	}
	return n
}

func writeAt(t *testing.T, path string, off int64, n int) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, n)
	rand.Read(buf)
	if _, err := f.WriteAt(buf, off); err != nil {
		t.Fatal(err)
	}
}

func punch(t *testing.T, path string, off, n int64) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, n); err != nil {
		t.Fatal(err)
	}
}

// TestInventoryOnPool compares the inventory with zdb -dddddd on an
// existing pool (ZFS_TIERD_COMPARE="<pool> <fs>..."); skipped without.
// Used for measurements on big throwaway pools.
func TestInventoryOnPool(t *testing.T) {
	spec := strings.Fields(os.Getenv("ZFS_TIERD_COMPARE"))
	if len(spec) < 2 {
		t.Skip("ZFS_TIERD_COMPARE not set")
	}
	assertThrowaway(t, spec[0])
	t.Logf("%d blocks compared", compareInventory(t, spec[0], spec[1:]...))
}

// The inventory equals zdb -dddddd of every filesystem on a throwaway
// pool with what makes the merge hard: snapshots between
// overwrites, deletes, truncates, punched holes (also of a whole
// indirect block) and appends; a clone; block cloning (cp --reflink);
// zfs rewrite -P; copies=2; an encrypted filesystem with a snapshot;
// received data (its creation times and generation numbers come from
// the source) with a local snapshot; a file name with a newline; object
// numbers reused after a snapshot (btime rule). Then the encryption key
// is unloaded: zdb -bbbbb still reads the pool.
func TestInventoryMatchesDump(t *testing.T) {
	t.Parallel()
	slow(t)
	p := testPool(t, "inv", 12, "h1", "special", "s1")
	mnt := "/var/tmp/" + p + "/mnt"
	data := mkds(t, p+"/data", "recordsize=128K", "special_small_blocks=128K")
	d := mnt + "/data"
	writeAt(t, d+"/a.bin", 0, 512<<10)
	writeAt(t, d+"/del.bin", 0, 256<<10)
	writeAt(t, d+"/trunc.bin", 0, 512<<10)
	writeAt(t, d+"/punch.bin", 0, 512<<10)
	writeAt(t, d+"/new\nline", 0, 128<<10)
	writeAt(t, d+"/sparse.bin", 4*128<<10, 128<<10)
	if err := os.WriteFile(d+"/tiny.txt", []byte("tiny\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, "zpool", "sync", p)
	run(t, "zfs", "snapshot", data+"@s1")
	writeAt(t, d+"/a.bin", 128<<10, 128<<10)
	os.Remove(d + "/del.bin")
	if err := os.Truncate(d+"/trunc.bin", 100000); err != nil {
		t.Fatal(err)
	}
	punch(t, d+"/punch.bin", 128<<10, 128<<10)
	writeAt(t, d+"/b.bin", 0, 384<<10)
	run(t, "zpool", "sync", p)
	run(t, "zfs", "snapshot", data+"@s2")
	writeAt(t, d+"/a.bin", 3*128<<10, 128<<10)
	writeAt(t, d+"/b.bin", 384<<10, 100000)
	run(t, "cp", "--reflink=always", d+"/b.bin", d+"/b-clone.bin")
	run(t, "zfs", "set", "special_small_blocks=0", data)
	run(t, "zfs", "rewrite", "-P", d+"/sparse.bin")
	run(t, "zfs", "set", "special_small_blocks=128K", data)

	run(t, "zfs", "clone", data+"@s1", p+"/clone")
	writeAt(t, mnt+"/clone/a.bin", 2*128<<10, 128<<10)
	writeAt(t, mnt+"/clone/c.bin", 0, 256<<10)
	os.Remove(mnt + "/clone/punch.bin")

	// One indirect block of 128K holds 1024 pointers: 4M of 4K blocks.
	h := mkds(t, p+"/h", "recordsize=4K", "special_small_blocks=4K")
	writeAt(t, mnt+"/h/l1.bin", 0, 8<<20)
	writeAt(t, mnt+"/h/zero.bin", 0, 4<<20+4096)
	run(t, "zpool", "sync", p)
	run(t, "zfs", "snapshot", h+"@s1")
	punch(t, mnt+"/h/l1.bin", 4<<20, 4<<20)
	if err := os.Truncate(mnt+"/h/zero.bin", 0); err != nil {
		t.Fatal(err)
	}
	writeAt(t, mnt+"/h/zero.bin", 1500*4096, 8192)

	mkds(t, p+"/cp2", "copies=2", "recordsize=4K", "special_small_blocks=4K")
	writeAt(t, mnt+"/cp2/f", 0, 9000)

	key := filepath.Join(t.TempDir(), "key")
	writeAt(t, key, 0, 32)
	enc := mkds(t, p+"/enc", "encryption=on", "keyformat=raw", "keylocation=file://"+key, "recordsize=4K", "special_small_blocks=4K")
	writeAt(t, mnt+"/enc/f", 0, 20000)
	run(t, "zpool", "sync", p)
	run(t, "zfs", "snapshot", enc+"@s1")
	writeAt(t, mnt+"/enc/g", 0, 8192)

	// Received: a stream from another dataset of the pool, then local
	// changes after a local snapshot.
	src := mkds(t, p+"/src", "recordsize=16K", "special_small_blocks=16K")
	for i := range 5 {
		writeAt(t, fmt.Sprintf("%s/src/r%d", mnt, i), 0, 64<<10)
	}
	run(t, "zfs", "snapshot", src+"@x")
	run(t, "sh", "-c", fmt.Sprintf("zfs send %s@x | zfs receive %s/recv", src, p))
	run(t, "zfs", "snapshot", p+"/recv@local")
	writeAt(t, mnt+"/recv/r1", 16<<10, 16<<10)
	os.Remove(mnt + "/recv/r2")
	writeAt(t, mnt+"/recv/n", 0, 32<<10)

	// Object numbers of files deleted after a snapshot come back after
	// about 131072 freed dnodes (and a new block of dnodes).
	reuse := mkds(t, p+"/reuse", "recordsize=4K", "special_small_blocks=4K")
	old := map[uint64]bool{}
	for i := range 50 {
		f := fmt.Sprintf("%s/reuse/a%d", mnt, i)
		writeAt(t, f, 0, 12288)
		old[inode(t, f)] = true
	}
	run(t, "zpool", "sync", p)
	run(t, "zfs", "snapshot", reuse+"@s1")
	for i := range 50 {
		os.Remove(fmt.Sprintf("%s/reuse/a%d", mnt, i))
	}
	for i := range 140000 {
		f, err := os.Create(fmt.Sprintf("%s/reuse/e%d", mnt, i))
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	for i := range 140000 {
		os.Remove(fmt.Sprintf("%s/reuse/e%d", mnt, i))
	}
	run(t, "zpool", "sync", p)
	run(t, "zpool", "sync", p)
	hits := 0
	for i := 0; i < 40000 && hits < 10; i++ {
		f := fmt.Sprintf("%s/reuse/n%d", mnt, i)
		fd, err := os.Create(f)
		if err != nil {
			t.Fatal(err)
		}
		fd.Close()
		if !old[inode(t, f)] {
			os.Remove(f)
			continue
		}
		hits++
		writeAt(t, f, 8192, 4096) // blocks 0 and 1: never written
	}
	if hits == 0 {
		t.Log("no object number reused: the btime case is not covered")
	}

	n := compareInventory(t, p, data, p+"/clone", h, p+"/cp2", enc, p+"/recv", reuse)
	t.Logf("%d blocks compared, %d reused objects", n, hits)

	// The key unloaded: zdb -bbbbb reads the pool all the same.
	run(t, "zfs", "unmount", enc)
	run(t, "zfs", "unload-key", enc)
	c := zfs.New()
	vs, err := c.TopVdevs(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InventoryProbe(context.Background(), p, zfs.SpecialIDs(vs)); err != nil {
		t.Errorf("probe with a locked dataset: %v", err)
	}
	tree, err := scan.Walk(d)
	if err != nil {
		t.Fatal(err)
	}
	if files := inventoryOf(t, p, data, zfs.SpecialIDs(vs), tree); len(files) == 0 {
		t.Error("no files with a locked dataset in the pool")
	}
}

// prefixCounter counts the lines written to it that start with prefix.
type prefixCounter struct {
	prefix string
	head   []byte // start of the current line, up to len(prefix)
	n      int
}

func (c *prefixCounter) Write(p []byte) (int, error) {
	for _, b := range p {
		if b == '\n' {
			c.head = c.head[:0]
			continue
		}
		if len(c.head) < len(c.prefix) {
			c.head = append(c.head, b)
			if string(c.head) == c.prefix {
				c.n++
			}
		}
	}
	return len(p), nil
}

// teeRunner counts the "[deferred free]" lines of the zdb stream.
type teeRunner struct {
	zfs.Runner
	deferred prefixCounter
}

func (r *teeRunner) Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error {
	return r.Runner.Stream(ctx, func(rd io.Reader) error { return fn(io.TeeReader(rd, &r.deferred)) }, name, args...)
}

// Right after "zfs destroy" of a dataset with many dedup'd blocks, zdb
// -bbbbb lists the blocks still to be freed as "[deferred free] <blkptr>"
// before the traversal (async destroy frees at most 100,000 dedup'd
// blocks per txg): the inventory skips them (measured on ZFS
// 2.4.4). Also the table sizes behind the memory sizing: the
// dedup entries from zpool status -D, the cloned blocks from zdb -P -TT
// (equal to the entries of zdb -TTTT).
func TestInventoryDeferredFree(t *testing.T) {
	t.Parallel()
	slow(t)
	p := testPool(t, "dfree", 12, "h1", "h2", "h3", "h4", "h5", "h6", "h7", "h8")
	mnt := "/var/tmp/" + p + "/mnt"
	data := mkds(t, p+"/data", "recordsize=128K", "special_small_blocks=0")
	writeAt(t, mnt+"/data/a.bin", 0, 8<<20)
	run(t, "cp", "--reflink=always", mnt+"/data/a.bin", mnt+"/data/b.bin")
	dd := mkds(t, p+"/dd", "dedup=on", "recordsize=4K", "compression=off", "special_small_blocks=0")
	f, err := os.Create(mnt + "/dd/f")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(f, rand.Reader, 1<<30); err != nil { // 262,144 dedup'd blocks
		t.Fatal(err)
	}
	f.Close()
	run(t, "zpool", "sync", p)

	ctx := context.Background()
	c := zfs.New()
	if n, err := c.DedupEntries(ctx, p); err != nil || n < 262144 {
		t.Errorf("dedup entries %d, %v", n, err)
	}
	brt, used, _, err := c.ClonedBlocks(ctx, p)
	if err != nil || len(brt) != 64 || used != 8<<20 {
		t.Errorf("block reference table: %d entries, bcloneused %d, %v", len(brt), used, err)
	}
	if n, err := c.ClonedCount(ctx, p); err != nil || n != 64 {
		t.Errorf("zdb -P -TT: %d, %v", n, err)
	}

	tree, err := scan.Walk(mnt + "/data")
	if err != nil {
		t.Fatal(err)
	}
	run(t, "zfs", "destroy", dd)
	tr := &teeRunner{Runner: c.R, deferred: prefixCounter{prefix: "[deferred free] "}}
	inv, err := (&zfs.Client{R: tr}).Inventory(ctx, p, zfs.Placement{Cloned: brt}, []zfs.Want{{Name: data, File: func(o uint64) (zfs.FileInfo, bool) {
		f, ok := tree.Lookup(o)
		if !ok {
			return zfs.FileInfo{}, false
		}
		return fileInfo(f), true
	}}})
	if err != nil {
		t.Fatalf("inventory after %d deferred-free lines: %v", tr.deferred.n, err)
	}
	if inv.Err[0] != nil {
		t.Fatal(inv.Err[0])
	}
	cloned := 0
	for _, fm := range inv.Files[0] {
		for _, e := range fm.Extents {
			if e.Cloned {
				cloned += int(e.Length)
			}
		}
	}
	if len(inv.Files[0]) != 2 || cloned != 2*8<<20 {
		t.Errorf("%d files, %d cloned bytes", len(inv.Files[0]), cloned)
	}
	t.Logf("%d deferred-free lines skipped", tr.deferred.n)
	if tr.deferred.n == 0 {
		t.Skip("the pool freed everything before zdb read it: no deferred-free lines this time")
	}
}
