package mover

import (
	"context"
	"fmt"
	"strings"
	"syscall"
	"testing"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

// A file with a hard link below an unreadable directory is not moved:
// the rules might keep it on the SSD by that path. The other files are.
func TestSelectLinkUnread(t *testing.T) {
	tree := scan.NewTree("", 0)
	for _, f := range []struct {
		name  string
		ino   uint64
		nlink uint32
	}{{"ok.bin", 1, 1}, {"shared.bin", 2, 2}, {"both-a.bin", 3, 2}, {"both-b.bin", 3, 2}} {
		tree.AddFile(scan.RootDir, f.name, &scan.File{Ino: f.ino, Size: M, Mtime: old, Ctime: old}, f.nlink)
	}
	tree.Unreadable = []scan.Unreadable{{Rel: "pinned", Err: syscall.EIO}}
	in := input(config.Rules{Pinned: []string{"pinned/**"}}, nil, nil)
	in.Tree = tree
	in.Inventory = PlacementsOf(map[uint64]zfs.FileMap{
		1: {Obj: 1, Extents: []zfs.Extent{ssd(0, M)}},
		2: {Obj: 2, Extents: []zfs.Extent{ssd(0, M)}},
		3: {Obj: 3, Extents: []zfs.Extent{ssd(0, M)}},
	})
	s := Select(in)
	var moved []uint64
	for _, c := range s.Move {
		moved = append(moved, c.Ino)
	}
	if len(moved) != 2 || moved[0]+moved[1] != 4 {
		t.Errorf("moved %v", moved)
	}
	if got := s.SkippedTally(SkipLinkUnread); got.Files != 1 || got.Bytes != M {
		t.Errorf("skipped %+v", got)
	}
}

// Every plan logs the paths the directory scan could not read (a WARN
// each, the rest counted) and counts them in the plan line.
func TestLogPlanUnreadable(t *testing.T) {
	dir := t.TempDir()
	p := scriptPlan(t, 4096, 1, dir)
	for i := range 12 {
		p.Members[0].Tree.Unreadable = append(p.Members[0].Tree.Unreadable,
			scan.Unreadable{Rel: fmt.Sprintf("d%02d", i), Err: syscall.EIO})
	}
	env, logs := scriptEnv(&scriptRunner{})
	env.LogPlan(context.Background(), p)
	l := logs.String()
	for _, w := range []string{
		`level=WARN msg="cannot read a directory or file, skipped with everything below it: nothing there is moved or corrected" dataset=tank/d member=tank/d path=` + dir + `/d00 err="input/output error" fix="zpool status -v tank   # lists damaged files; restore them from a backup"`,
		`path=` + dir + `/d09 `,
		`level=WARN msg="more unreadable directories or files skipped" dataset=tank/d member=tank/d count=2 `,
		` skipped.unreadable=12 `,
	} {
		if !strings.Contains(l, w) {
			t.Errorf("log lacks %q:\n%s", w, l)
		}
	}
	if strings.Contains(l, "/d10 ") {
		t.Errorf("more than 10 paths logged:\n%s", l)
	}
}
