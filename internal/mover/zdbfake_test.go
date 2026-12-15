package mover

import (
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"testing"

	"zfs-tierd/internal/scan"
)

// fakeFS maps the filesystems of the fake pools to the directories that
// hold their files (registerFS): the fake `zfs list` of objsets and the
// fake `zdb -bbbbb -L` are made from it.
var fakeFS = map[string]string{}

// registerFS adds filesystem name with its files in dir for the rest of
// the test.
func registerFS(t *testing.T, name, dir string) {
	t.Helper()
	if len(fakeFS) == 0 {
		t.Cleanup(func() { clear(fakeFS) })
	}
	fakeFS[name] = dir
}

// objsetID is the fake objset ID of a filesystem.
func objsetID(name string) uint64 {
	h := fnv.New32a()
	h.Write([]byte(name))
	return 1000 + uint64(h.Sum32()%1000000)
}

// objsetCmd is the command zfs.Client.Objsets runs.
func objsetCmd(pool string) string {
	return "zfs list -H -p -t filesystem,volume,snapshot -r -o name,objsetid,createtxg,creation,origin " + pool
}

// objsetOut answers objsetCmd for pool: the registered filesystems.
func objsetOut(pool string) string {
	var b strings.Builder
	names := []string{}
	for n := range fakeFS {
		if n == pool || strings.HasPrefix(n, pool+"/") {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	for _, n := range names {
		fmt.Fprintf(&b, "%s\t%d\t1\t1\t-\n", n, objsetID(n))
	}
	return b.String()
}

// fakeBlock is one L0 block of a plain file in the fake zdb output.
type fakeBlock struct {
	fs           string
	obj, off     uint64
	vdev         int
	lsize, birth uint64
}

// bbbbbOut is `zdb -bbbbb -L` output with the given blocks.
func bbbbbOut(blocks ...fakeBlock) string {
	var b strings.Builder
	b.WriteString("\nTraversing all blocks ...\n\n")
	// zdb always lists the pool's own blocks (MOS).
	b.WriteString("objset 0 object 0 level 0 offset 0x0 DVA[0]=<0:2000:1000> [L0 DMU dnode] fletcher4 uncompressed unencrypted LE contiguous unique double size=4000L/1000P birth=1L/1P fill=32 cksum=0:0:0:0\n")
	for _, k := range blocks {
		fmt.Fprintf(&b, "objset %d object %d level 0 offset 0x%x DVA[0]=<%d:1000:%x> [L0 ZFS plain file] fletcher4 uncompressed unencrypted LE contiguous unique single size=%xL/%xP birth=%dL/%dP fill=1 cksum=0:0:0:0\n",
			objsetID(k.fs), k.obj, k.off, k.vdev, k.lsize, k.lsize, k.lsize, k.birth, k.birth)
	}
	fmt.Fprintf(&b, "\n\tbp count:            %d\n", len(blocks)+1)
	return b.String()
}

// walkOut is `zdb -bbbbb -L` output for the files in the registered
// directories as they are now: one block of lsize per file on vdev,
// born at birth (none for empty files).
func walkOut(vdev int, lsize, birth uint64) string {
	var blocks []fakeBlock
	for name, dir := range fakeFS {
		tree, err := scan.Walk(dir)
		if err != nil {
			continue
		}
		for ino, f := range tree.Files() {
			if f.Size > 0 {
				blocks = append(blocks, fakeBlock{name, ino, 0, vdev, lsize, birth})
			}
		}
	}
	return bbbbbOut(blocks...)
}

// isInventory reports whether cmd is the zdb run of the inventory.
func isInventory(cmd string) bool { return strings.HasPrefix(cmd, "zdb -bbbbb -L ") }
