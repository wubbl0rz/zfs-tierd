package mover

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// A pin never expires: not at any time, not when the list is written
// again; a timed entry for the same target does not replace it, a pin
// replaces a timed entry. A list written before pins (no "pinned")
// loads its entries as timed ones. CountKeep counts both kinds.
func TestKeepPin(t *testing.T) {
	dir := t.TempDir()
	until := now.Add(time.Hour)
	old := `{"entries": [{"dataset": "tank/d", "member": "tank/d", "path": "/tank/d/a", "inode": 5, "btime": 50,
		"is_dir": false, "until": "` + until.Format(time.RFC3339) + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, KeepFile), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	es, err := LoadKeep(dir)
	if err != nil || len(es) != 1 || es[0].Pinned || !es[0].Until.Equal(until) {
		t.Fatalf("old list: %+v %v", es, err)
	}
	pin := KeepEntry{Dataset: "tank/d", Member: "tank/d", Path: "/tank/d/p", Inode: 7, Btime: 70, IsDir: true, Pinned: true}
	if _, err := UpdateKeep(dir, []KeepEntry{pin}, nil, now); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, KeepFile))
	if !strings.Contains(string(b), `"pinned": true`) || strings.Count(string(b), `"until"`) != 1 {
		t.Errorf("pin written as:\n%s", b)
	}
	// Years later: the timed entry is gone, the pin stays.
	later := now.AddDate(50, 0, 0)
	if _, err := UpdateKeep(dir, nil, nil, later); err != nil {
		t.Fatal(err)
	}
	es, _ = LoadKeep(dir)
	if len(es) != 1 || !es[0].Pinned || es[0].Expired(later) {
		t.Fatalf("after 50 years: %+v", es)
	}
	if ms, _ := keepMarks(es, "tank/d", "tank/d", later); ms.find(7, 70, true, true) != 0 {
		t.Errorf("the plan ignores the pin: %v", ms)
	}
	// move --to ssd of the pinned target: the pin stays.
	timed := pin
	timed.Pinned, timed.Until = false, later.Add(time.Hour)
	UpdateKeep(dir, []KeepEntry{timed}, nil, later)
	if es, _ = LoadKeep(dir); len(es) != 1 || !es[0].Pinned {
		t.Fatalf("timed entry replaced the pin: %+v", es)
	}
	// A pin replaces a timed entry; remove ends a pin.
	other := KeepEntry{Dataset: "tank/d", Member: "tank/d", Path: "/tank/d/o", Inode: 8, Until: later.Add(time.Hour)}
	UpdateKeep(dir, []KeepEntry{other}, nil, later)
	op := other
	op.Pinned, op.Until = true, time.Time{}
	UpdateKeep(dir, []KeepEntry{op}, []KeepEntry{pin}, later)
	if es, _ = LoadKeep(dir); len(es) != 1 || !es[0].Pinned || es[0].Inode != 8 {
		t.Fatalf("pin over timed entry: %+v", es)
	}
	UpdateKeep(dir, []KeepEntry{timed}, nil, later)
	if pins, kept, err := CountKeep(dir, later); pins != 1 || kept != 1 || err != nil {
		t.Errorf("CountKeep: %d pins %d kept %v", pins, kept, err)
	}
	if pins, kept, _ := CountKeep(dir, later.AddDate(1, 0, 0)); pins != 1 || kept != 0 {
		t.Errorf("CountKeep after the timed entry expired: %d pins %d kept", pins, kept)
	}
}

// A night run skips the files of a pin with their own reason, and counts
// where the files of each entry are.
func TestSelectPinned(t *testing.T) {
	files := map[uint64]fileSpec{
		1: {paths: []string{"p/a.bin"}, size: 2 * M, ext: []zfs.Extent{ssd(0, 2*M)}},
		2: {paths: []string{"p/b.bin"}, size: 2 * M, ext: []zfs.Extent{hdd(0, M), ssd(M, M)}},
		3: {paths: []string{"k/c.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		4: {paths: []string{"other.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
	}
	in := input(config.Rules{}, nil, files)
	for d := 0; d < in.Tree.Dirs(); d++ {
		in.Tree.SetDirIdent(int32(d), uint64(100+d), time.Time{})
	}
	ms := marks{}
	pIno, _ := dirIdent(t, in.Tree, "p")
	kIno, _ := dirIdent(t, in.Tree, "k")
	ms.add(pIno, 0, false, true, 0)
	ms.add(kIno, 0, false, true, 1)
	in.Kept = cover(in.Tree, ms, -1)
	in.KeptPin = func(i int) bool { return i == 0 }
	s := Select(in)
	if s.SkippedTally(SkipPinnedOnSSD).Files != 2 || s.SkippedTally(SkipKept).Files != 1 || len(s.Move) != 1 {
		t.Errorf("pinned %+v kept %+v move %d", s.SkippedTally(SkipPinnedOnSSD), s.SkippedTally(SkipKept), len(s.Move))
	}
	if p := s.KeptPlaced[0]; p == nil || p.Files != 2 || p.SSD != 3*M || p.HDD != M {
		t.Errorf("placed of the pin: %+v", p)
	}
	if p := s.KeptPlaced[1]; p == nil || p.Files != 1 || p.SSD != M || p.HDD != 0 {
		t.Errorf("placed of the keep entry: %+v", p)
	}
}

// A run that holds the lock removes the entries whose target its scan
// no longer finds (a deleted file, a reused inode with another creation
// time, a destroyed filesystem) and logs them at INFO; it records the
// path now (after mv) and where the files are for the others; it leaves
// entries alone in a member it could not scan or whose scan missed
// paths. Without PruneKeep (dry run, explain) nothing is written.
func TestRefreshKeep(t *testing.T) {
	dir := t.TempDir()
	bt := time.Unix(5000, 0)
	files := []scan.File{
		{Ino: 1, Paths: []string{"moved/f1"}, Btime: bt},
		{Ino: 3, Paths: []string{"reused"}, Btime: time.Unix(9999, 0)},
	}
	pin := func(path string, ino uint64, btime int64) KeepEntry {
		return KeepEntry{Dataset: "tank/d", Member: "tank/d", GUID: 7, Path: path, Rel: strings.TrimPrefix(path, "/tank/d/"),
			Inode: ino, Btime: btime, Pinned: true}
	}
	found := pin("/tank/d/f1", 1, 5000)
	deleted := pin("/tank/d/del", 2, 5000)
	reused := pin("/tank/d/reused", 3, 5000)
	reused.Pinned, reused.Until = false, now.Add(time.Hour)
	destroyed := KeepEntry{Dataset: "tank/d", Member: "tank/d/gone", GUID: 9, Path: "tank/d/gone", Inode: 4, Whole: true, IsDir: true,
		Pinned: true}
	skipped := KeepEntry{Dataset: "tank/d", Member: "tank/d/off", GUID: 11, Path: "/tank/d/off/x", Inode: 5, Pinned: true}
	unread := KeepEntry{Dataset: "tank/d", Member: "tank/d/bad", GUID: 12, Path: "/tank/d/bad/x", Inode: 6, Pinned: true}
	all := []KeepEntry{found, deleted, reused, destroyed, skipped, unread}
	if _, err := UpdateKeep(dir, all, nil, now); err != nil {
		t.Fatal(err)
	}
	plan := func() (*Env, *Plan, *strings.Builder) {
		var logs strings.Builder
		env := NewEnv(nil, slogTo(&logs))
		env.StateDir = dir
		env.Now = func() time.Time { return now }
		env.keepPlaces = func(context.Context, string) (map[uint64]KeepPlace, error) {
			return map[uint64]KeepPlace{7: {Name: "tank/d"}, 11: {Name: "tank/d/off"}, 12: {Name: "tank/d/bad"}}, nil
		}
		bad := identTree(t, scan.File{Ino: 99, Paths: []string{"y"}})
		bad.Unreadable = []scan.Unreadable{{Rel: "x"}}
		p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank",
			Members: []*Member{
				{Name: "tank/d", GUID: 7, Mountpoint: "/tank/d", Tree: identTree(t, files...)},
				{Name: "tank/d/bad", GUID: 12, Mountpoint: "/tank/d/bad", Tree: bad},
			},
			SkippedMembers: []SkippedMember{{Name: "tank/d/off", GUID: 11}}}
		return env, p, &logs
	}

	env, p, _ := plan()
	env.markMembers(p)
	env.RefreshKeep(context.Background(), p)
	if got, _ := LoadKeep(dir); len(got) != len(all) {
		t.Fatalf("without PruneKeep the list changed: %+v", got)
	}

	env, p, logs := plan()
	env.PruneKeep = true
	env.markMembers(p)
	p.Selection.KeptPlaced = map[int]*KeepPlaced{0: {Files: 1, SSD: 4096}}
	env.RefreshKeep(context.Background(), p)
	got, _ := LoadKeep(dir)
	var paths []string
	for _, e := range got {
		paths = append(paths, e.Path)
	}
	if strings.Join(paths, " ") != "/tank/d/moved/f1 /tank/d/off/x /tank/d/bad/x" {
		t.Fatalf("left: %q", paths)
	}
	if e := got[0]; e.Rel != "moved/f1" || e.Placed == nil || e.Placed.Files != 1 || e.Placed.SSD != 4096 ||
		!e.Placed.At.Equal(now) || !e.Pinned {
		t.Errorf("found entry: %+v %+v", e, e.Placed)
	}
	for _, want := range []string{
		`level=INFO msg="pinned path gone: pin removed" dataset=tank/d path=/tank/d/del`,
		`level=INFO msg="kept path gone: entry removed" dataset=tank/d path=/tank/d/reused`,
		`level=INFO msg="pinned path gone: pin removed" dataset=tank/d path=tank/d/gone`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %s:\n%s", want, logs)
		}
	}
	if strings.Contains(logs.String(), "level=WARN") {
		t.Errorf("warned:\n%s", logs)
	}
}

// A pinned file replaced by a new file at its path (an editor saving by
// rename) keeps its pin: it moves to the new file (INFO), which the same
// plan covers already, also over a timed entry of the new file (that
// entry goes). A replaced pinned
// directory, a replaced file of a timed entry, a pinned file whose path
// is empty or a directory now, or whose new file another pin has: as
// before, the entry goes.
func TestRefreshKeepReplaced(t *testing.T) {
	dir := t.TempDir()
	bt := time.Unix(6000, 0)
	files := []scan.File{
		{Ino: 20, Paths: []string{"doc.odt"}, Btime: bt},
		{Ino: 21, Paths: []string{"sub/r.txt"}, Btime: bt},
		{Ino: 22, Paths: []string{"proj/f"}, Btime: bt},
		{Ino: 23, Paths: []string{"t.txt"}, Btime: bt},
		{Ino: 25, Paths: []string{"dup"}, Btime: bt},
		{Ino: 26, Paths: []string{"a/x/inner"}, Btime: bt},
	}
	entry := func(rel string, ino uint64, pinned bool) KeepEntry {
		e := KeepEntry{Dataset: "tank/d", Member: "tank/d", GUID: 7, Path: "/tank/d/" + rel, Rel: rel,
			Inode: ino, Btime: 5000, Pinned: pinned}
		if !pinned {
			e.Until = now.Add(time.Hour)
		}
		return e
	}
	doc := entry("doc.odt", 10, true)
	sub := entry("sub/r.txt", 11, true)
	proj := entry("proj", 12, true)
	proj.IsDir = true
	timed := entry("t.txt", 13, false)
	empty := entry("nothing", 14, true)
	dup := entry("dup", 15, true)
	other := entry("dup", 25, true)
	other.Btime, other.Path = bt.Unix(), "/tank/d/dup-pinned"
	newTimed := entry("sub/r.txt", 21, false)
	newTimed.Btime = bt.Unix()
	nowDir := entry("a/x", 16, true)
	// Before the pin in the list: the first entry would cover the file.
	docTimed := entry("doc.odt", 20, false)
	docTimed.Btime = bt.Unix()
	all := []KeepEntry{docTimed, doc, sub, proj, timed, empty, dup, other, newTimed, nowDir}
	if _, err := UpdateKeep(dir, all, nil, now); err != nil {
		t.Fatal(err)
	}
	plan := func() (*Env, *Plan, *strings.Builder) {
		var logs strings.Builder
		env := NewEnv(nil, slogTo(&logs))
		env.StateDir = dir
		env.Now = func() time.Time { return now }
		env.PruneKeep = true
		p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank",
			Members: []*Member{{Name: "tank/d", GUID: 7, Mountpoint: "/tank/d", Tree: identTree(t, files...)}}}
		env.markMembers(p)
		return env, p, &logs
	}
	env, p, logs := plan()
	// The files the pins doc and sub (entries a and b) pin and keep.
	pinnedBy := func(p *Plan, a, b int32) []string {
		m := p.Members[0]
		var out []string
		for _, i := range []int32{a, b} {
			out = append(out, pathsOf(m.Tree, m.pin, i)...)
			out = append(out, pathsOf(m.Tree, m.kept, i)...)
		}
		return out
	}
	if got, want := pinnedBy(p, 1, 2), []string{"doc.odt", "doc.odt", "sub/r.txt", "sub/r.txt"}; !slices.Equal(got, want) {
		t.Errorf("pinned and kept by the moved pins in their night: %q, want %q", got, want)
	}
	env.RefreshKeep(context.Background(), p)
	got, _ := LoadKeep(dir)
	var left []string
	for _, e := range got {
		left = append(left, fmt.Sprintf("%s %d %d %v %v", e.Path, e.Inode, e.Btime, e.Pinned, e.Placed != nil))
	}
	want := []string{"/tank/d/doc.odt 20 6000 true true", "/tank/d/sub/r.txt 21 6000 true true", "/tank/d/dup 25 6000 true true"}
	if !slices.Equal(left, want) {
		t.Fatalf("left:\n%s\nwant:\n%s\n%s", strings.Join(left, "\n"), strings.Join(want, "\n"), logs)
	}
	for _, want := range []string{
		`level=INFO msg="pinned file replaced: pin moved to the new file" dataset=tank/d path=/tank/d/doc.odt`,
		`level=INFO msg="pinned file replaced: pin moved to the new file" dataset=tank/d path=/tank/d/sub/r.txt`,
		`level=INFO msg="pinned path gone: pin removed" dataset=tank/d path=/tank/d/proj`,
		`level=INFO msg="kept path gone: entry removed" dataset=tank/d path=/tank/d/t.txt`,
		`level=INFO msg="pinned path gone: pin removed" dataset=tank/d path=/tank/d/nothing`,
		`level=INFO msg="pinned path gone: pin removed" dataset=tank/d path=/tank/d/dup`,
		`level=INFO msg="pinned path gone: pin removed" dataset=tank/d path=/tank/d/a/x`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %s:\n%s", want, logs)
		}
	}

	// The next plan pins the new files.
	env, p, logs = plan()
	if got, want := pinnedBy(p, 0, 1), []string{"doc.odt", "doc.odt", "sub/r.txt", "sub/r.txt"}; !slices.Equal(got, want) {
		t.Errorf("pinned and kept by the moved pins: %q, want %q", got, want)
	}
	env.RefreshKeep(context.Background(), p)
	if s := logs.String(); strings.Contains(s, "pin") {
		t.Errorf("second night logged:\n%s", s)
	}
}

// The blocks a pinned file has on the HDDs come back like those of a
// rules.pinned file: a planned correction, also for a file entirely on
// the HDDs (the inventory keeps its placement) and below a timed entry
// inside the pinned directory. A move run plans none.
func TestSelectPinCorrects(t *testing.T) {
	files := map[uint64]fileSpec{
		1: {paths: []string{"p/a.bin"}, size: 2 * M, ext: []zfs.Extent{hdd(0, M), ssd(M, M)}},
		2: {paths: []string{"p/t/b.bin"}, size: M, ext: []zfs.Extent{hdd(0, M)}},
		3: {paths: []string{"k/c.bin"}, size: M, ext: []zfs.Extent{hdd(0, M)}},
	}
	in := input(config.Rules{}, nil, files)
	for d := 0; d < in.Tree.Dirs(); d++ {
		in.Tree.SetDirIdent(int32(d), uint64(100+d), time.Time{})
	}
	pIno, _ := dirIdent(t, in.Tree, "p")
	tIno, _ := dirIdent(t, in.Tree, "p/t")
	kIno, _ := dirIdent(t, in.Tree, "k")
	keep := []KeepEntry{
		{Dataset: "tank/d", Member: "tank/d", Inode: pIno, IsDir: true, Pinned: true},
		{Dataset: "tank/d", Member: "tank/d", Inode: tIno, IsDir: true, Until: now.Add(time.Hour)},
		{Dataset: "tank/d", Member: "tank/d", Inode: kIno, IsDir: true, Until: now.Add(time.Hour)},
	}
	ms, whole := keepMarks(keep, "tank/d", "tank/d", now)
	in.Kept = cover(in.Tree, ms, whole)
	in.KeptPin = func(i int) bool { return keep[i].Pinned }
	in.Pin = pinCover(keep, "tank/d", "tank/d", in.Tree)
	s := Select(in)
	var got []string
	for _, c := range s.Correct {
		got = append(got, c.rel()+" "+string(c.Why))
	}
	slices.Sort(got)
	if want := []string{"p/a.bin pinned", "p/t/b.bin pinned"}; !slices.Equal(got, want) {
		t.Errorf("corrections %q, want %q", got, want)
	}

	// The inventory keeps the placement of a pinned file on the HDDs.
	m := &Member{Tree: in.Tree, pin: in.Pin}
	m.hddOnly = make(bitset, 1)
	for ino := range files {
		m.placed(zfs.FileMap{Obj: ino, Extents: []zfs.Extent{hdd(0, M)}}, nil)
	}
	var inv []uint64
	for _, f := range m.inv {
		inv = append(inv, f.Obj)
	}
	slices.Sort(inv)
	if !slices.Equal(inv, []uint64{1, 2}) {
		t.Errorf("placements kept for %v, want the pinned 1 2", inv)
	}

	// A move run (to the HDDs) corrects nothing.
	in.Target = make([]int32, in.Tree.Len())
	in.Kept, in.Pin = nil, nil
	if s := Select(in); len(s.Correct) != 0 {
		t.Errorf("move run corrects %d files", len(s.Correct))
	}
}

// The correction run of the night brings back every HDD block of a
// pinned file written since the windows opened, also below a timed
// entry inside the pin; other files only their window blocks.
func TestCorrectionCandidatesPin(t *testing.T) {
	p, _ := correctPlan(t, config.Rules{}, map[string]int{"db/live.sqlite": M, "db/t/x.bin": M, "other.bin": M})
	m := p.Members[0]
	dbIno, dbBt := dirIdent(t, m.Tree, "db")
	tIno, tBt := dirIdent(t, m.Tree, "db/t")
	p.keep = []KeepEntry{
		{Dataset: "tank/d", Member: "tank/d", Inode: tIno, Btime: tBt, IsDir: true, Until: time.Now().Add(time.Hour)},
		{Dataset: "tank/d", Member: "tank/d", Inode: dbIno, Btime: dbBt, IsDir: true, Pinned: true},
	}
	env, _ := scriptEnv(&scriptRunner{})
	env.Now = time.Now
	res := Result{failed: map[key]bool{}, skipped: map[key]string{}, corrected: map[key]bool{}}
	nr := &nightRun{Txg: 100, Since: time.Now().Add(-time.Minute), Moved: map[key]bool{}}
	var got []string
	for _, c := range env.correctionCandidates(p, nr, nil, &res) {
		got = append(got, c.rel()+" "+string(c.Why))
	}
	slices.Sort(got)
	if want := []string{"db/live.sqlite pinned", "db/t/x.bin pinned", "other.bin "}; !slices.Equal(got, want) {
		t.Errorf("candidates %q, want %q", got, want)
	}
}

// move --to hdd finds the targets that are pinned, lie inside a pin or
// hold one, by inode in the scanned trees; whole filesystems too. A
// target beside a pin, or a timed entry, is no conflict.
func TestPinnedTargets(t *testing.T) {
	bt := time.Unix(5000, 0)
	tr := identTree(t,
		scan.File{Ino: 1, Paths: []string{"a/b/f1"}, Btime: bt},
		scan.File{Ino: 2, Paths: []string{"a/f2"}, Btime: bt},
		scan.File{Ino: 3, Paths: []string{"x/f3"}, Btime: bt},
		scan.File{Ino: 4, Paths: []string{"y/f4"}, Btime: bt},
	)
	sub := identTree(t, scan.File{Ino: 9, Paths: []string{"g"}, Btime: bt})
	aIno, aBt := dirIdent(t, tr, "a")
	bIno, bBt := dirIdent(t, tr, "a/b")
	xIno, xBt := dirIdent(t, tr, "x")
	yIno, yBt := dirIdent(t, tr, "y")
	entry := func(ino uint64, btime int64, dir, pinned bool) KeepEntry {
		return KeepEntry{Dataset: "tank/d", Member: "tank/d", Inode: ino, Btime: btime, IsDir: dir, Pinned: pinned,
			Until: now.Add(time.Hour)}
	}
	item := func(arg string, ino uint64, btime int64, dir bool) TargetItem {
		return TargetItem{Arg: arg, Dataset: "tank/d", Member: "tank/d", Ino: ino, Btime: btime, IsDir: dir}
	}
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Members: []*Member{
		{Name: "tank/d", Mountpoint: "/tank/d", Tree: tr},
		{Name: "tank/d/sub", Mountpoint: "/tank/d/sub", Tree: sub},
	}}
	p.keep = []KeepEntry{
		entry(bIno, bBt, true, true),  // pin a/b
		entry(1, 5000, false, false),  // timed a/b/f1
		entry(xIno, xBt, true, true),  // pin x
		entry(yIno, yBt, true, false), // timed y
		{Dataset: "tank/d", Member: "tank/d/sub", Path: "tank/d/sub", Whole: true, IsDir: true, Pinned: true},
	}
	tg := &Target{To: ToHDD, Items: []TargetItem{
		item("/tank/d/a", aIno, aBt, true),                                // holds a/b
		item("/tank/d/a/b/f1", 1, 5000, false),                            // inside a/b
		item("/tank/d/x", xIno, xBt, true),                                // is x
		item("/tank/d/y", yIno, yBt, true),                                // timed only
		item("/tank/d/a/f2", 2, 5000, false),                              // beside a/b
		{Arg: "tank/d", Dataset: "tank/d", Member: "tank/d", Whole: true}, // holds them all
		{Arg: "/tank/d/sub/g", Dataset: "tank/d", Member: "tank/d/sub", Ino: 9, Btime: 5000},
	}}
	var got []string
	for _, x := range pinnedTargets(p, tg) {
		got = append(got, fmt.Sprintf("%s %d %s", tg.Items[x.Target].Arg, x.Meet, x.Pin))
	}
	want := []string{
		"/tank/d/a 2 /tank/d/a/b",
		"/tank/d/a/b/f1 1 /tank/d/a/b",
		"/tank/d/x 0 /tank/d/x",
		"tank/d 2 /tank/d/a/b",
		"tank/d 2 /tank/d/sub",
		"tank/d 2 /tank/d/x",
		"/tank/d/sub/g 1 /tank/d/sub",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// No pin: nothing.
	p.keep = []KeepEntry{entry(yIno, yBt, true, false)}
	if got := pinnedTargets(p, tg); len(got) != 0 {
		t.Errorf("without pins: %+v", got)
	}
}

// A pinned file replaced by a new file (an editor saving by rename) is
// pinned in the plan of the night that finds it, though the new file is
// old enough to move: the night, a dry run and explain all skip it as
// pinned. Only a run that holds the lock writes the pin's new inode.
func TestPinReplacedSameNight(t *testing.T) {
	const name = "tiertest/a"
	dir := t.TempDir()
	inoNew := write(t, filepath.Join(dir, "sub", "doc.odt"), 4096)
	inoMove := write(t, filepath.Join(dir, "sub", "old.bin"), 4096)
	registerFS(t, name, dir)
	resp := map[string]string{
		"zpool status -j --json-int tiertest": readFixture(t, "zpool-status-j.json"),
		"zdb -C tiertest":                     readFixture(t, "zdb-C.txt"),
		planPropsCmd + name:                   planPropsOut(name, dir),
		"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + name: treeOut(
			nodeSpec{name, "filesystem", "1048576", "local", "yes", "-", dir, "on"}),
	}
	state := t.TempDir()
	// The pin of the file before the save: another inode.
	pin := KeepEntry{Dataset: name, Member: name, Path: filepath.Join(dir, "sub", "doc.odt"), Rel: "sub/doc.odt",
		Inode: inoNew + 1000, Btime: 1, Pinned: true}
	if _, err := UpdateKeep(state, []KeepEntry{pin}, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(state, KeepFile))
	d := config.Dataset{Name: name, SSDValue: 1 << 20}
	newEnv := func(prune bool) (*Env, *strings.Builder) {
		var logs strings.Builder
		env := NewEnv(&zfs.Client{R: zfstest.Plain(&objRunner{treeRunner: &treeRunner{resp: resp}})}, slogTo(&logs))
		env.Now = func() time.Time { return time.Now().Add(time.Hour) }
		env.StateDir, env.PruneKeep = state, prune
		return env, &logs
	}
	ctx := context.Background()
	verdicts := func(p *Plan) map[uint64]string {
		got := map[uint64]string{}
		for _, c := range p.Selection.Move {
			got[c.Ino] = "move"
		}
		for _, o := range p.Selection.SkippedFiles {
			got[o.key.ino] = "skip " + string(o.Reason)
		}
		return got
	}

	// The dry run: pinned, the keep list unchanged.
	env, logs := newEnv(false)
	env.RecordFiles = true
	p, err := env.MakePlan(ctx, d, []string{name})
	if err != nil {
		t.Fatal(err)
	}
	env.RefreshKeep(ctx, p)
	if got := verdicts(p); got[inoNew] != "skip "+SkipPinnedOnSSD.Word() || got[inoMove] != "move" {
		t.Errorf("dry run: %v (doc.odt %d, old.bin %d)", got, inoNew, inoMove)
	}
	if after, _ := os.ReadFile(filepath.Join(state, KeepFile)); string(after) != string(before) {
		t.Errorf("dry run changed the keep list:\n%s", after)
	}
	if strings.Contains(logs.String(), PinReplacedMsg) {
		t.Errorf("dry run logged the moved pin:\n%s", logs)
	}

	// explain: the file on its own, and its directory.
	env, _ = newEnv(false)
	x, _, err := env.ExplainFile(ctx, d, []string{name},
		TargetItem{Arg: "sub/doc.odt", Dataset: name, Member: name, Rel: "sub/doc.odt", Ino: inoNew})
	if err != nil {
		t.Fatal(err)
	}
	if x.Action != ActSkip || x.Reason != SkipPinnedOnSSD || x.Pin == nil {
		t.Errorf("explain file: action %v reason %s pin %v", x.Action, x.Reason, x.Pin)
	}
	env, _ = newEnv(false)
	sub := TargetItem{Arg: filepath.Join(dir, "sub"), Dataset: name, Member: name, Rel: "sub", IsDir: true,
		Ino: ino(t, filepath.Join(dir, "sub"))}
	got := map[uint64]Explained{}
	if _, err := env.Explain(ctx, d, []string{name}, &Target{Items: []TargetItem{sub}}, func(x Explained) { got[x.File.Ino] = x }); err != nil {
		t.Fatal(err)
	}
	if x := got[inoNew]; x.Action != ActSkip || x.Reason != SkipPinnedOnSSD || x.Pin == nil {
		t.Errorf("explain dir: action %v reason %s pin %v", x.Action, x.Reason, x.Pin)
	}
	if after, _ := os.ReadFile(filepath.Join(state, KeepFile)); string(after) != string(before) {
		t.Errorf("explain changed the keep list:\n%s", after)
	}

	// The night: pinned, the pin moved (logged once).
	env, logs = newEnv(true)
	env.RecordFiles = true
	if p, err = env.MakePlan(ctx, d, []string{name}); err != nil {
		t.Fatal(err)
	}
	env.RefreshKeep(ctx, p)
	if got := verdicts(p); got[inoNew] != "skip "+SkipPinnedOnSSD.Word() || got[inoMove] != "move" {
		t.Errorf("night: %v", got)
	}
	if n := strings.Count(logs.String(), PinReplacedMsg); n != 1 {
		t.Errorf("logged the moved pin %d times:\n%s", n, logs)
	}
	es, _ := LoadKeep(state)
	if len(es) != 1 || es[0].Inode != inoNew || !es[0].Pinned || es[0].Placed == nil || es[0].Placed.Files != 1 {
		t.Errorf("keep list after the night: %+v", es)
	}
}
