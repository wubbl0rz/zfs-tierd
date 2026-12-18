package mover

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// identTree builds a tree whose directories have inodes (100 + index)
// and creation times (1000 + index): what the walk records.
func identTree(t *testing.T, files ...scan.File) *scan.Tree {
	t.Helper()
	tr := scan.TreeOf("", 0, files...)
	for d := 0; d < tr.Dirs(); d++ {
		tr.SetDirIdent(int32(d), uint64(100+d), time.Unix(int64(1000+d), 0))
	}
	return tr
}

func dirIdent(t *testing.T, tr *scan.Tree, rel string) (uint64, int64) {
	t.Helper()
	d, ok := tr.DirIndex(rel)
	if !ok {
		t.Fatalf("no directory %q", rel)
	}
	_, ino, bt, _ := tr.DirIdent(d)
	return ino, bt
}

func pathsOf(tr *scan.Tree, cov []int32, idx int32) []string {
	var out []string
	for i, f := range tr.All() {
		if cov[i] == idx {
			out = append(out, f.Paths[0])
		}
	}
	slices.Sort(out)
	return out
}

// Targets and keep entries match a file by inode and creation time and
// a directory through the directory chain of each file: the nearest
// mark wins; a reused inode (other creation time) does not match; a
// directory mark never matches a file with the same inode.
func TestCoverAncestors(t *testing.T) {
	bt := time.Unix(5000, 0)
	tr := identTree(t,
		scan.File{Ino: 1, Paths: []string{"a/b/c/f1"}, Btime: bt},
		scan.File{Ino: 2, Paths: []string{"a/b/f2"}, Btime: bt},
		scan.File{Ino: 3, Paths: []string{"a/f3"}, Btime: bt},
		scan.File{Ino: 4, Paths: []string{"x/f4"}, Btime: bt},
		scan.File{Ino: 5, Paths: []string{"a/b/c/f5"}, Btime: bt},
	)
	ms := marks{}
	aIno, aBt := dirIdent(t, tr, "a")
	cIno, cBt := dirIdent(t, tr, "a/b/c")
	ms.add(aIno, aBt, true, true, 0)
	ms.add(cIno, cBt, true, true, 1)
	ms.add(5, 5000, true, false, 2)  // a file inside c: its own mark wins
	ms.add(4, 4999, true, false, 3)  // inode reused: another creation time
	xIno, _ := dirIdent(t, tr, "x")  //
	ms.add(xIno, 0, false, false, 4) // a file mark with a directory's inode
	cov := cover(tr, ms, -1)
	for idx, want := range map[int32][]string{
		0:  {"a/b/f2", "a/f3"},
		1:  {"a/b/c/f1"},
		2:  {"a/b/c/f5"},
		-1: {"x/f4"},
	} {
		if got := pathsOf(tr, cov, idx); !slices.Equal(got, want) {
			t.Errorf("mark %d covers %q, want %q", idx, got, want)
		}
	}
	// Unknown creation times match by inode alone.
	ms = marks{}
	ms.add(4, 0, false, false, 7)
	if got := pathsOf(tr, cover(tr, ms, -1), 7); !slices.Equal(got, []string{"x/f4"}) {
		t.Errorf("unknown btime: %q", got)
	}
	// A whole member.
	if got := pathsOf(tr, cover(tr, marks{}, 9), 9); len(got) != 5 {
		t.Errorf("whole: %q", got)
	}
}

// The keep list: one entry per target, replaced by a new move of the
// same target, removed by a move to the HDDs, expired entries dropped
// at the next write and ignored by the plan; a corrupt file is reported
// and replaced, never fatal.
func TestKeepList(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.Local)
	if got, err := LoadKeep(dir); err != nil || got != nil {
		t.Fatalf("missing: %v %v", got, err)
	}
	a := KeepEntry{Dataset: "tank/d", Member: "tank/d", Path: "/tank/d/a", Inode: 10, Btime: 77, IsDir: true, Until: now.Add(time.Hour)}
	b := KeepEntry{Dataset: "tank/d", Member: "tank/d/c", Path: "/tank/d/c/b", Inode: 11, Btime: 78, Until: now.Add(time.Hour)}
	w := KeepEntry{Dataset: "tank/d", Member: "tank/d", Path: "tank/d", Inode: 34, Whole: true, IsDir: true, Until: now.Add(-time.Minute)}
	if _, err := UpdateKeep(dir, []KeepEntry{a, b, w}, nil, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := LoadKeep(dir)
	if err != nil || len(got) != 3 || !got[0].Until.Equal(a.Until) || got[1] != (KeepEntry{Dataset: b.Dataset, Member: b.Member, Path: b.Path,
		Inode: 11, Btime: 78, Until: got[1].Until}) {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	// The plan ignores the expired whole-tree entry.
	ms, whole := keepMarks(got, "tank/d", "tank/d", now)
	if whole != -1 || ms.find(10, 77, true, true) != 0 || ms.find(11, 78, true, false) != -1 {
		t.Errorf("marks of tank/d: %v whole %d", ms, whole)
	}
	ms, _ = keepMarks(got, "tank/d", "tank/d/c", now)
	if ms.find(11, 78, true, false) != 1 {
		t.Errorf("marks of tank/d/c: %v", ms)
	}
	if ms, whole := keepMarks(got, "tank/d", "tank/d/c", now.Add(-2*time.Minute)); whole != 2 || len(ms) != 1 {
		t.Errorf("whole entry before it expired: %v %d", ms, whole)
	}
	// Same target again: replaced (one entry per target); a move to the
	// HDDs removes b; the expired one goes.
	a2 := a
	a2.Until = now.Add(2 * time.Hour)
	if _, err := UpdateKeep(dir, []KeepEntry{a2}, []KeepEntry{b}, now); err != nil {
		t.Fatal(err)
	}
	got, _ = LoadKeep(dir)
	if len(got) != 1 || !got[0].Until.Equal(a2.Until) {
		t.Fatalf("after update: %+v", got)
	}
	// Nothing left: the file goes.
	if _, err := UpdateKeep(dir, nil, []KeepEntry{a}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, KeepFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("empty list kept: %v", err)
	}
	// Corrupt: reported, ignored by LoadKeep's callers, replaced by the
	// next write.
	os.WriteFile(filepath.Join(dir, KeepFile), []byte("{nope"), 0o644)
	if _, err := LoadKeep(dir); err == nil {
		t.Error("corrupt list loaded")
	}
	corrupt, err := UpdateKeep(dir, []KeepEntry{a2}, nil, now)
	if corrupt == nil || err != nil {
		t.Errorf("corrupt %v err %v", corrupt, err)
	}
	if got, err := LoadKeep(dir); err != nil || len(got) != 1 {
		t.Errorf("after replacing a corrupt list: %+v %v", got, err)
	}
	// A read error (EIO, EACCES) is no corruption: the list stays as it
	// is and the update fails.
	readKeep = func(string) ([]byte, error) { return nil, syscall.EIO }
	corrupt, err = UpdateKeep(dir, []KeepEntry{b}, nil, now)
	readKeep = os.ReadFile
	if corrupt != nil || !errors.Is(err, syscall.EIO) {
		t.Errorf("read error: corrupt %v err %v", corrupt, err)
	}
	if got, err := LoadKeep(dir); err != nil || len(got) != 1 || got[0].Inode != a2.Inode {
		t.Errorf("list changed after a read error: %+v %v", got, err)
	}
}

// Keep entries follow a zfs rename of their member (by GUID): the plan
// covers the files under the new name and names the new path; a whole
// entry covers the members below the renamed one. An entry whose
// member is gone covers nothing, also not a new filesystem with the old
// name. An entry of an older keep list (no GUID) matches by name. A
// move to the HDDs after the rename removes the entry.
func TestKeepFollowsRename(t *testing.T) {
	dir := t.TempDir()
	until := now.Add(time.Hour)
	old := `{"entries": [{"dataset": "tank/d", "member": "tank/d/x", "path": "/tank/d/x/f3", "inode": 3, "btime": 0,
		"is_dir": false, "until": "` + until.Format(time.RFC3339) + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, KeepFile), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	f := KeepEntry{Dataset: "tank/d", Member: "tank/d/sub", GUID: 7, Path: "/tank/d/sub/ks/f1", Rel: "ks/f1", Inode: 1, Until: until}
	gone := KeepEntry{Dataset: "tank/d", Member: "tank/d/old", GUID: 9, Path: "tank/d/old", Inode: 100, Whole: true, IsDir: true, Until: until}
	w := KeepEntry{Dataset: "tank/d", Member: "tank/d/w", GUID: 12, Path: "tank/d/w", Inode: 100, Whole: true, IsDir: true, Until: until}
	if _, err := UpdateKeep(dir, []KeepEntry{f, gone, w}, nil, now); err != nil {
		t.Fatal(err)
	}
	env := NewEnv(nil, slogTo(&strings.Builder{}))
	env.StateDir = dir
	env.Now = func() time.Time { return now }
	member := func(name string, guid uint64, ino uint64) *Member {
		return &Member{Name: name, GUID: guid, Mountpoint: "/" + name, Tree: identTree(t, scan.File{Ino: ino, Paths: []string{"ks/f"}})}
	}
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Members: []*Member{
		member("tank/d/sub-r", 7, 1), member("tank/d/old", 10, 2), member("tank/d/x", 11, 3),
		member("tank/d/w2", 12, 4), member("tank/d/w2/c", 13, 5),
	}}
	env.markMembers(p)
	want := map[string]int32{"tank/d/sub-r": 1, "tank/d/old": -1, "tank/d/x": 0, "tank/d/w2": 3, "tank/d/w2/c": 3}
	for _, m := range p.Members {
		got := int32(-1)
		if m.kept != nil {
			got = m.kept[0]
		}
		if got != want[m.Name] {
			t.Errorf("%s: covered by entry %d, want %d", m.Name, got, want[m.Name])
		}
	}
	if k := p.keep[1]; k.Member != "tank/d/sub-r" || k.Path != "/tank/d/sub-r/ks/f1" {
		t.Errorf("renamed entry: %+v", k)
	}
	if k := p.keep[3]; k.Member != "tank/d/w2" || k.Path != "tank/d/w2" {
		t.Errorf("renamed whole entry: %+v", k)
	}
	// A move to the HDDs under the new name removes the entry.
	moved := KeepEntry{Dataset: "tank/d", Member: "tank/d/sub-r", GUID: 7, Path: "/tank/d/sub-r/ks/f1", Inode: 1}
	if _, err := UpdateKeep(dir, nil, []KeepEntry{moved}, now); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadKeep(dir); len(got) != 3 || slices.ContainsFunc(got, func(e KeepEntry) bool { return e.GUID == 7 }) {
		t.Errorf("after the move to the HDDs: %+v", got)
	}
}

// A corrupt keep list never stops a plan: a warning, files move as if
// there were none.
func TestKeepCorruptPlanWarns(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, KeepFile), []byte("garbage"), 0o644)
	var logs strings.Builder
	env := NewEnv(nil, slogTo(&logs))
	env.StateDir = dir
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Members: []*Member{{Name: "tank/d", Tree: identTree(t, scan.File{Ino: 1, Paths: []string{"f"}})}}}
	env.markMembers(p)
	if !strings.Contains(logs.String(), KeepUnreadableMsg) || p.Members[0].kept != nil {
		t.Errorf("logs %s kept %v", logs.String(), p.Members[0].kept)
	}
}

// The selection of a move: only the targets' files; to the HDDs min_age,
// the size rules and the keep list do not apply, pinned files are
// skipped, no correction from the inventory; to the SSD the HDD blocks
// become candidates (WhyToSSD), files already on the SSD count as there,
// open files are skipped. A night run skips kept files (kept_on_ssd).
func TestSelectTargets(t *testing.T) {
	young := now.Add(-2 * time.Hour)
	rules := config.Rules{MinAge: config.Duration(24 * time.Hour), MinSize: 1 << 30, Pinned: []string{"*.tmp"}}
	files := map[uint64]fileSpec{
		1: {paths: []string{"t/a.bin"}, size: 2 * M, ctime: young, ext: []zfs.Extent{ssd(0, 2*M)}},
		2: {paths: []string{"t/b.tmp"}, size: M, ext: []zfs.Extent{hdd(0, M)}},
		3: {paths: []string{"t/c.bin"}, size: M, ext: []zfs.Extent{hdd(0, M)}},
		4: {paths: []string{"t/d.bin"}, size: 2 * M, ext: []zfs.Extent{hdd(0, M), ssd(M, M)}},
		5: {paths: []string{"t/open.bin"}, size: M, ext: []zfs.Extent{hdd(0, M)}},
		6: {paths: []string{"t/p.tmp"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		7: {paths: []string{"t/i.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}, immutable: true},
		8: {paths: []string{"t/l.log"}, size: M, ext: []zfs.Extent{ssd(0, M)}, appendOnly: true},
		9: {paths: []string{"other.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
	}
	open := map[uint64]bool{5: true}
	mk := func() Input {
		in := input(rules, open, files)
		for d := 0; d < in.Tree.Dirs(); d++ {
			in.Tree.SetDirIdent(int32(d), uint64(100+d), time.Time{})
		}
		ms := marks{}
		tIno, _ := dirIdent(t, in.Tree, "t")
		ms.add(tIno, 0, false, true, 0)
		in.Target = cover(in.Tree, ms, -1)
		return in
	}

	in := mk()
	s := Select(in)
	var moved []string
	for _, c := range s.Move {
		moved = append(moved, c.rel())
	}
	slices.Sort(moved)
	if !slices.Equal(moved, []string{"t/a.bin", "t/d.bin"}) || len(s.Correct) != 0 {
		t.Errorf("to the HDDs: move %q correct %d", moved, len(s.Correct))
	}
	tt := s.Targets[0]
	if tt == nil || tt.Files != 8 || tt.Pinned != 1 || tt.Young != 1 || tt.Already != 3 || tt.Move.Files != 2 ||
		tt.SSD != 6*M || tt.HDD != 4*M || !maps.Equal(tt.Other, map[Reason]int{SkipImmutable: 1, SkipAppendOnly: 1}) {
		t.Errorf("to the HDDs: tally %+v", tt)
	}

	in = mk()
	in.ToSSD = true
	s = Select(in)
	var back []string
	for _, c := range s.Correct {
		if c.Why != WhyToSSD {
			t.Errorf("%s: why %q", c.rel(), c.Why)
		}
		back = append(back, c.rel())
	}
	slices.Sort(back)
	if !slices.Equal(back, []string{"t/b.tmp", "t/c.bin", "t/d.bin"}) || len(s.Move) != 0 {
		t.Errorf("to the SSD: correct %q move %d", back, len(s.Move))
	}
	tt = s.Targets[0]
	if tt.Open != 1 || tt.Already != 4 || tt.Move.Files != 3 || tt.Move.Bytes != 3*M {
		t.Errorf("to the SSD: tally %+v", tt)
	}

	// A night run: kept files are skipped, the rest by the rules.
	in = input(config.Rules{}, nil, files)
	for d := 0; d < in.Tree.Dirs(); d++ {
		in.Tree.SetDirIdent(int32(d), uint64(100+d), time.Time{})
	}
	ms := marks{}
	tIno, _ := dirIdent(t, in.Tree, "t")
	ms.add(tIno, 0, false, true, 3)
	in.Kept = cover(in.Tree, ms, -1)
	s = Select(in)
	if s.SkippedTally(SkipKept).Files != 3 || s.Kept[3] != 3 || len(s.Move) != 1 || s.Move[0].rel() != "other.bin" {
		t.Errorf("night: kept %+v %v move %d", s.SkippedTally(SkipKept), s.Kept, len(s.Move))
	}
}

// The SSD space guard of move --to ssd: candidates fit below the
// special class's data limit less the margin, in order; the rest is
// cut with the numbers.
// Only young files with something to move count as young ("moved
// anyway"): not one already on the HDDs, not an empty one.
func TestSelectTargetsYoung(t *testing.T) {
	young := now.Add(-2 * time.Hour)
	rules := config.Rules{MinAge: config.Duration(24 * time.Hour)}
	files := map[uint64]fileSpec{
		1: {paths: []string{"t/a.bin"}, size: M, ctime: young, ext: []zfs.Extent{ssd(0, M)}},
		2: {paths: []string{"t/hdd.bin"}, size: M, ctime: young, ext: []zfs.Extent{hdd(0, M)}},
		3: {paths: []string{"t/empty"}, ctime: young},
	}
	in := input(rules, nil, files)
	for d := 0; d < in.Tree.Dirs(); d++ {
		in.Tree.SetDirIdent(int32(d), uint64(100+d), time.Time{})
	}
	ms := marks{}
	tIno, _ := dirIdent(t, in.Tree, "t")
	ms.add(tIno, 0, false, true, 0)
	in.Target = cover(in.Tree, ms, -1)
	if tt := Select(in).Targets[0]; tt == nil || tt.Files != 3 || tt.Young != 1 {
		t.Errorf("tally %+v", tt)
	}
}

func TestGuardSSD(t *testing.T) {
	p := &Plan{Pool: "tank", Members: []*Member{{Name: "tank/d", Room: Room{Avail: -1}}},
		SpecialSpace: Special{Size: 1000 * M, Alloc: 700 * M, ReservePct: 25}}
	p.Selection = Selection{Skipped: map[Reason]*Tally{}, Targets: map[int]*TargetTally{0: {Move: Tally{Files: 3, Bytes: 60 * M}}}}
	for i, b := range []uint64{20 * M, 30 * M, 10 * M} {
		p.Selection.Correct = append(p.Selection.Correct, Candidate{Ino: uint64(i + 1), Rel: "f", Bytes: b, Why: WhyToSSD})
	}
	// Data limit 750 MiB, 50 MiB left, 16 MiB margin: 34 MiB.
	p.guardSSD(&spaceUse{}, false)
	s := &p.Selection
	if len(s.Correct) != 2 || s.Correct[1].Bytes != 10*M || s.Cut == nil || !s.Cut.ToSSD || s.Cut.Files != 1 ||
		!strings.Contains(s.Cut.Limits[0], "SSD of pool tank: 700M used of 1000M, data limit 750M") {
		t.Fatalf("cut: %+v %+v", s.Correct, s.Cut)
	}
	if tt := s.Targets[0]; tt.NoSpace != 1 || tt.Move.Files != 2 || tt.Move.Bytes != 30*M {
		t.Errorf("tally %+v", tt)
	}
}

// At or above the data limit (or inside the margin below it) nothing
// fits: every file is cut, so move refuses (chaos 2026-12-18: at 107 %
// the overview promised 136 % and nothing was cut).
func TestGuardSSDFull(t *testing.T) {
	for _, alloc := range []uint64{800 * M, 750 * M, 740 * M} {
		p := &Plan{Pool: "tank", Members: []*Member{{Name: "tank/d", Room: Room{Avail: -1}}},
			SpecialSpace: Special{Size: 1000 * M, Alloc: alloc, ReservePct: 25}}
		p.Selection = Selection{Skipped: map[Reason]*Tally{}, Targets: map[int]*TargetTally{0: {Move: Tally{Files: 2, Bytes: 2 * M}}}}
		for i := range 2 {
			p.Selection.Correct = append(p.Selection.Correct, Candidate{Ino: uint64(i + 1), Rel: "f", Bytes: M, Why: WhyToSSD})
		}
		p.guardSSD(&spaceUse{}, false)
		s := &p.Selection
		if len(s.Correct) != 0 || s.Cut == nil || !s.Cut.ToSSD || !s.Cut.SSDLimit || s.Cut.Files != 2 {
			t.Errorf("alloc %d: correct %+v cut %+v", alloc/M, s.Correct, s.Cut)
		}
		if tt := s.Targets[0]; tt.NoSpace != 2 || tt.Move.Files != 0 {
			t.Errorf("alloc %d: tally %+v", alloc/M, tt)
		}
	}
}

// Resolving the arguments of move: a file or directory in a usable
// member; errors name a symlink on the path, a path outside every
// configured tree, a mountpoint (use --dataset), a missing path, a
// skipped member; --dataset takes a configured dataset or a member.
func TestResolveTargets(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "dir/sub/f"), 10)
	write(t, filepath.Join(root, "file"), 10)
	os.Symlink(filepath.Join(root, "dir"), filepath.Join(root, "link"))
	os.Symlink(filepath.Join(root, "file"), filepath.Join(root, "flink"))
	outside := t.TempDir()
	write(t, filepath.Join(outside, "x"), 1)

	const ds = "tank/d"
	r := &treeRunner{resp: map[string]string{
		"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + ds: treeOut(
			nodeSpec{ds, "filesystem", "1048576", "local", "yes", "-", root, "on"},
			nodeSpec{ds + "/locked", "filesystem", "1048576", "inherited from " + ds, "no", "unavailable", filepath.Join(root, "locked"), "on"},
		),
	}}
	off := false
	res := &Resolver{ZFS: &zfs.Client{R: zfstest.Plain(r)}, Datasets: []config.Dataset{{Name: ds}, {Name: "tank/off", Enabled: &off}}}
	ctx := context.Background()

	it, err := res.Path(ctx, filepath.Join(root, "dir"))
	if err != nil || it.Dataset != ds || it.Member != ds || it.Rel != "dir" || !it.IsDir || it.Ino == 0 {
		t.Errorf("dir: %+v %v", it, err)
	}
	it, err = res.Path(ctx, filepath.Join(root, "dir/sub/f"))
	if err != nil || it.Rel != "dir/sub/f" || it.IsDir || it.Ino != inodeOf(t, filepath.Join(root, "dir/sub/f")) {
		t.Errorf("file: %+v %v", it, err)
	}
	for arg, want := range map[string]TargetError{
		filepath.Join(root, "link/sub/f"): {Msg: "leads through the symlink " + filepath.Join(root, "link") + " -> " + filepath.Join(root, "dir") + ", give the real path"},
		filepath.Join(root, "flink"):      {Msg: "symlink to " + filepath.Join(root, "file") + ", give the real path"},
		filepath.Join(outside, "x"):       {Msg: "not inside a configured, enabled dataset tree", Fix: "zfs-tierd dataset", Note: "configured: tank/d", Outside: true},
		root:                              {Msg: "mountpoint of tank/d", Fix: "zfs-tierd move --to ssd|hdd --dataset tank/d"},
		filepath.Join(root, "nope"):       {Msg: "no such file or directory"},
	} {
		_, err := res.Path(ctx, arg)
		var te *TargetError
		want.Arg = arg
		if !errors.As(err, &te) || *te != want || err.Error() != arg+": "+want.Msg {
			t.Errorf("%s: %+v, want %+v", arg, te, want)
		}
	}
	// Anyone who can make a symlink chooses its target: no raw control
	// character may reach root's terminal through the error.
	evil := "x\x1b[2J\x1b]0;owned\a\nerror: fake line"
	os.Symlink(evil, filepath.Join(root, "evil"))
	os.Symlink(evil, filepath.Join(root, "dir/e\x1b[2Jvil"))
	for _, arg := range []string{filepath.Join(root, "evil"), filepath.Join(root, "dir/e\x1b[2Jvil/f")} {
		_, err := res.Path(ctx, arg)
		if err == nil || strings.ContainsFunc(err.Error(), unicode.IsControl) || !strings.Contains(err.Error(), `\x1b[2J`) {
			t.Errorf("%q: %q", arg, err)
		}
	}
	// move names its own direction in the fix.
	res.To = ToHDD
	var te *TargetError
	if _, err := res.Path(ctx, root); !errors.As(err, &te) || te.Fix != "zfs-tierd move --to hdd --dataset tank/d" {
		t.Errorf("mountpoint, --to hdd: %v", err)
	}
	res.To = ""
	// A skipped member's files are refused with its reason.
	os.MkdirAll(filepath.Join(root, "locked"), 0o755)
	write(t, filepath.Join(root, "locked/y"), 1)
	if _, err := res.Path(ctx, filepath.Join(root, "locked/y")); err == nil || !strings.Contains(err.Error(), "lies on tank/d/locked: locked") {
		t.Errorf("locked member: %v", err)
	}

	it, err = res.Dataset(ctx, ds)
	if err != nil || !it.Whole || it.Member != ds {
		t.Errorf("--dataset: %+v %v", it, err)
	}
	for arg, want := range map[string]string{
		"tank/off":     "disabled",
		"tank/other":   "tank/other: not in a configured dataset tree",
		ds + "/locked": "locked, skipped",
	} {
		if _, err := res.Dataset(ctx, arg); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("--dataset %s: %v, want %q", arg, err, want)
		}
	}
}

func inodeOf(t *testing.T, p string) uint64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

func slogTo(w io.Writer) *slog.Logger { return slog.New(slog.NewTextHandler(w, nil)) }

// A move --to ssd stopped by a signal during its rewrites reports the
// stop like a move to the HDDs: the row says "stopped", not "done".
func TestMoveToSSDInterrupted(t *testing.T) {
	p, ino := correctPlan(t, config.Rules{}, map[string]int{"a.bin": M, "b.bin": M})
	f := p.Members[0].Tree.Files()
	for _, n := range []string{"a.bin", "b.bin"} {
		c := candidate(f[ino[n]], []zfs.Extent{hdd(0, M)})
		c.Why = WhyToSSD
		p.Selection.Correct = append(p.Selection.Correct, c)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	r := &scriptRunner{rewrite: func([]string) error {
		cancel(errors.New("terminated signal received"))
		return nil
	}}
	env, logs := scriptEnv(r)
	env.Now = time.Now
	opt := scriptOpt(64 << 20)
	opt.ToSSD = true
	opt.Night.Dir = t.TempDir()
	res, err := env.Move(ctx, p, opt)
	if err != nil || res.Stopped != "interrupted" || res.Corrected.Files == 2 {
		t.Errorf("err %v stopped %q corrected %+v\n%s", err, res.Stopped, res.Corrected, logs)
	}
}

// move --to ssd runs through the correction run of Env.Move: no
// window is opened, no night state written, the ranges are rewritten in
// chunks of at most 128 MiB with -P, a file changed since the plan is
// skipped as changed without a zdb call, and the result counts them as
// corrected (shown as moved).
func TestMoveToSSDNoWindow(t *testing.T) {
	p, ino := correctPlan(t, config.Rules{}, map[string]int{"big.bin": M, "changed.bin": M})
	f := p.Members[0].Tree.Files()
	big := candidate(f[ino["big.bin"]], nil)
	big.Ranges = []zfs.Range{{Offset: 0, Length: 300 * M}}
	big.Bytes, big.Size, big.Why = 300*M, 300*M, WhyToSSD
	ch := candidate(f[ino["changed.bin"]], []zfs.Extent{hdd(0, M)})
	ch.Why = WhyToSSD
	ch.SetTimes(ch.Mtime(), ch.Ctime().Add(-time.Hour)) // the file changed since
	p.Selection.Correct = []Candidate{big, ch}

	r := &scriptRunner{}
	env, logs := scriptEnv(r)
	env.Now = time.Now
	stateDir := t.TempDir()
	opt := scriptOpt(64 << 20)
	opt.ToSSD = true
	opt.Night.Dir = stateDir
	var progress []Progress
	opt.Progress = func(pr Progress) { progress = append(progress, pr) }
	res, err := env.Move(context.Background(), p, opt)
	if err != nil {
		t.Fatal(err, logs)
	}
	// Progress like the batches of a move to the HDDs: by the bytes
	// brought to the SSD.
	if w := []Progress{{Done: 300 * M, Total: Bytes(p.Selection.Correct)}}; !slices.Equal(progress, w) {
		t.Errorf("progress %+v, want %+v", progress, w)
	}
	dir := p.Mountpoint
	want := []string{
		"zfs rewrite -P -o 0 -l 134217728 " + filepath.Join(dir, "big.bin"),
		"zfs rewrite -P -o 134217728 -l 134217728 " + filepath.Join(dir, "big.bin"),
		"zfs rewrite -P -o 268435456 -l 46137344 " + filepath.Join(dir, "big.bin"),
	}
	if got := r.cmds("zfs rewrite"); !slices.Equal(got, want) {
		t.Errorf("rewrites %q", got)
	}
	for _, c := range r.calls {
		if strings.Contains(c, "zfs-tierd:window") || strings.HasPrefix(c, "zdb") {
			t.Errorf("unexpected %q", c)
		}
	}
	if entries, _ := os.ReadDir(stateDir); len(entries) != 0 {
		t.Errorf("night state written: %v", entries)
	}
	if res.Corrected.Files != 1 || res.Corrected.Bytes != 300*M || res.SkippedChanged != 1 || len(res.Windows) != 0 {
		t.Errorf("result %+v", res)
	}
	var actions []string
	for _, o := range res.Files {
		actions = append(actions, string(o.Action)+" "+o.Rel+" "+o.Reason)
	}
	slices.Sort(actions)
	if w := []string{"moved big.bin ", "skip changed.bin changed"}; !slices.Equal(actions, w) {
		t.Errorf("outcomes %q", actions)
	}
	if !strings.Contains(logs.String(), "moved_to_ssd.files=1") {
		t.Errorf("log:\n%s", logs)
	}
}
