package mover

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
)

// probeMember finds the files open for writing among many (more than one
// chunk of paths, several workers): here every 7th file held open by
// the test, and every 11th listed as leased (rewrite.Leased) counts as
// open without a probe.
func TestProbeMember(t *testing.T) {
	dir := t.TempDir()
	var held []string
	var leasedNames []string
	for i := range probeChunk + 100 {
		n := filepath.Join(dir, "d"+string(rune('a'+i%5)), "f"+itoa(uint64(i)))
		if i%11 == 0 && i%7 != 0 {
			leasedNames = append(leasedNames, n)
		}
		if err := os.MkdirAll(filepath.Dir(n), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(n, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if i%7 == 0 {
			f, err := os.OpenFile(n, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { f.Close() })
			held = append(held, n)
		}
	}
	tree, err := scan.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	var inos []uint64
	for ino := range tree.Files() {
		inos = append(inos, ino)
	}
	root, err := rewrite.OpenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	leased := map[uint64]bool{}
	for _, n := range leasedNames {
		st, err := os.Stat(n)
		if err != nil {
			t.Fatal(err)
		}
		leased[st.Sys().(*syscall.Stat_t).Ino] = true
	}
	held = append(held, leasedNames...)
	var found []string
	if err := probeMember(root, tree, inos, leased, func(ino uint64) {
		i, _ := tree.Index(ino)
		found = append(found, filepath.Join(dir, tree.Path(i)))
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(found)
	slices.Sort(held)
	if !slices.Equal(found, held) {
		t.Errorf("found %d, held %d", len(found), len(held))
	}
}

// A member whose root is not on ZFS (gone) is skipped.
func TestLeaseProbeSkips(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "a"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tree, err := scan.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	var ino uint64
	for i := range tree.Files() {
		ino = i
	}
	p := &Plan{Members: []*Member{{Name: "tank/d", Mountpoint: dir, Tree: tree}}}
	open, err := leaseProbe(p, map[key]bool{{0, ino}: true})
	// Not ZFS (tmpfs): OpenRoot refuses, the member is skipped.
	if err != nil || len(open) != 0 {
		t.Errorf("%v %v", open, err)
	}
}
