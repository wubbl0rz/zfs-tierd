package mover

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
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
