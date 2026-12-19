package mover

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/zfs"
)

func cloned(e zfs.Extent) zfs.Extent { e.Cloned = true; return e }

// Block clones and removed vdevs in the selection: block-cloned SSD
// blocks are moved (and counted as growth and as copied apart) with
// clone_shared move, kept (block_cloned, not moved) with skip: the file
// moves by the ranges around them; blocks born at or before
// the newest snapshot count as growth; a file with a block on a removed vdev is
// skipped as indirect_vdev.
func TestSelectClonedIndirectGrowth(t *testing.T) {
	files := map[uint64]fileSpec{
		1: {paths: []string{"clone.bin"}, size: 2 * M, ext: []zfs.Extent{cloned(born(ssd(0, M), 30)), born(ssd(M, M), 30)}},
		2: {paths: []string{"allclone.bin"}, size: M, ext: []zfs.Extent{cloned(born(ssd(0, M), 30))}},
		5: {paths: []string{"middle.bin"}, size: 3 * M, ext: []zfs.Extent{born(ssd(0, M), 30), cloned(born(ssd(M, M), 30)), born(ssd(2*M, M), 30)}},
		3: {paths: []string{"snap.bin"}, size: 2 * M, ext: []zfs.Extent{born(ssd(0, M), 10), born(ssd(M, M), 30)}},
		4: {paths: []string{"removed.bin"}, size: 2 * M, ext: []zfs.Extent{ssd(0, M), {Offset: M, Length: M, Class: zfs.ClassUnknown}}},
	}
	sh := &Shared{Snapshots: 1, Newest: zfs.Snapshot{CreateTxg: 20}, Mode: config.SnapshotMove}
	for _, mode := range []string{config.CloneMove, config.CloneSkip} {
		skipC := mode == config.CloneSkip
		in := input(config.Rules{CloneShared: mode}, nil, files)
		in.Shared = sh
		s := Select(in)
		got := map[string]Candidate{}
		for _, c := range s.Move {
			got[c.rel()] = c
		}
		if s.SkippedTally(SkipIndirect).Files != 1 || s.Indirect.Bytes != 2*M {
			t.Errorf("clone_shared %s: indirect %+v %+v", mode, s.SkippedTally(SkipIndirect), s.Indirect)
		}
		if c := got["snap.bin"]; c.Growth != M || c.Cloned != 0 || c.Bytes != 2*M {
			t.Errorf("clone_shared %s: snap.bin %+v", mode, c)
		}
		if !skipC {
			if c := got["clone.bin"]; !c.Whole() || c.Cloned != M || c.Growth != M {
				t.Errorf("clone.bin %+v", c)
			}
			if c := got["allclone.bin"]; c.Cloned != M || c.Growth != M {
				t.Errorf("allclone.bin %+v", c)
			}
			if c := got["middle.bin"]; !c.Whole() || c.Cloned != M || c.Bytes != 3*M {
				t.Errorf("middle.bin %+v", c)
			}
			continue
		}
		if c := got["clone.bin"]; c.Whole() || !reflect.DeepEqual(c.Ranges, []zfs.Range{{Offset: M, Length: M}}) || c.Cloned != 0 {
			t.Errorf("clone_shared skip: clone.bin %+v", c)
		}
		if _, moved := got["allclone.bin"]; moved || s.SkippedTally(SkipBlockCloned).Files != 1 {
			t.Errorf("clone_shared skip: allclone.bin moved %v, skipped %+v", moved, s.SkippedTally(SkipBlockCloned))
		}
		if c := got["middle.bin"]; !reflect.DeepEqual(c.Ranges, []zfs.Range{{Offset: 0, Length: M}, {Offset: 2 * M, Length: M}}) ||
			c.Bytes != 2*M || c.OnSSD != 3*M || c.Cloned != 0 || c.Growth != 0 {
			t.Errorf("clone_shared skip: middle.bin %+v", c)
		}
		if tl := s.Shared[SkipBlockCloned]; tl == nil || tl.Files != 3 || tl.Bytes != 3*M {
			t.Errorf("clone_shared skip: kept_shared %+v", tl)
		}
	}
}

// The space guard keeps the moves in order while they fit: growth
// against the room of the member and of its ancestors in the tree, every
// byte against the HDDs; what does not fit is skipped as no_space, a
// smaller file later in the list may still fit.
func TestGuardSpace(t *testing.T) {
	mk := func(m int, ino uint64, bytes, grow uint64) Candidate {
		return Candidate{Member: m, Ino: ino, Rel: fmt.Sprint(ino), Bytes: bytes, OnSSD: bytes, Growth: grow}
	}
	plan := func(rootRoom, childRoom int64, hdd int64, moves ...Candidate) *Plan {
		return &Plan{Pool: "tank", HDDFree: hdd,
			Members: []*Member{{Name: "tank/d", Room: Room{Avail: rootRoom, Why: "quota of tank/d"}},
				{Name: "tank/d/c", Room: Room{Avail: childRoom, Why: "available space of tank/d/c"}}},
			Selection: Selection{Move: moves, Skipped: map[Reason]*Tally{}}}
	}
	inos := func(p *Plan) []uint64 {
		var out []uint64
		for _, c := range p.Selection.Move {
			out = append(out, c.Ino)
		}
		return out
	}
	// Root room 100M (margin 16M): 84M of growth fit. 1: 50M, 2: 40M (no),
	// 3: 30M (yes), 4: no growth (yes).
	p := plan(100*M, -1, -1, mk(0, 1, 50*M, 50*M), mk(0, 2, 40*M, 40*M), mk(1, 3, 30*M, 30*M), mk(0, 4, 500*M, 0))
	p.guardSpace(&spaceUse{}, true)
	if got := inos(p); !reflect.DeepEqual(got, []uint64{1, 3, 4}) {
		t.Fatalf("kept %v", got)
	}
	c := p.Selection.Cut
	if c == nil || c.Files != 1 || c.Need != 40*M || len(c.Limits) != 1 || !strings.HasPrefix(c.Limits[0], "quota of tank/d: 100M available") ||
		p.Selection.SkippedTally(SkipSpace).Files != 1 || len(p.Selection.SkippedFiles) != 1 || p.Selection.SkippedFiles[0].Reason != "no space" {
		t.Fatalf("cut %+v skipped %+v", c, p.Selection.SkippedFiles)
	}
	// The child's own room counts too; earlier plans of the pool use
	// up room and HDD space.
	used := &spaceUse{}
	p = plan(1000*M, 30*M, -1, mk(1, 1, 20*M, 20*M), mk(0, 2, 20*M, 20*M))
	p.guardSpace(used, false)
	if got := inos(p); !reflect.DeepEqual(got, []uint64{2}) || used.growth != 20*M || used.hdd != 20*M {
		t.Fatalf("child room: kept %v used %+v", got, used)
	}
	// HDDs: 2 GiB free after slop, 1 GiB margin.
	p = plan(-1, -1, 2<<30, mk(0, 1, 800*M, 0), mk(0, 2, 300*M, 0), mk(0, 3, 100*M, 0))
	p.HDDSize = 100 << 30
	p.guardSpace(&spaceUse{}, false)
	if got := inos(p); !reflect.DeepEqual(got, []uint64{1, 3}) || !strings.HasPrefix(p.Selection.Cut.Limits[0], "HDD space of pool tank") ||
		!p.Selection.Cut.HDDLimit || p.Selection.Cut.GrowthLimit {
		t.Fatalf("hdd: kept %v cut %+v", got, p.Selection.Cut)
	}
	// Small HDDs (2 × 700 MiB): the margin is
	// 1/32 of the size (43.8 MiB), not 1 GiB: 100 MiB free move 50 MiB.
	p = plan(-1, -1, 100*M, mk(0, 1, 50*M, 0), mk(0, 2, 20*M, 0))
	p.HDDSize = 1400 * M
	p.guardSpace(&spaceUse{}, false)
	if got := inos(p); !reflect.DeepEqual(got, []uint64{1}) || !strings.HasSuffix(p.Selection.Cut.Limits[0], "100M free after the slop space, 43.8M kept free") {
		t.Fatalf("small hdd: kept %v cut %+v", got, p.Selection.Cut)
	}
	// Nothing known: nothing cut.
	p = plan(-1, -1, -1, mk(0, 1, 800*M, 800*M))
	p.guardSpace(&spaceUse{}, false)
	if len(p.Selection.Move) != 1 || p.Selection.Cut != nil {
		t.Fatal("unknown room cut something")
	}
}

// The warning of a cut names the limit reached: the HDD space alone is
// no snapshot problem.
func TestLogCutNamesLimit(t *testing.T) {
	env, logs := scriptEnv(&scriptRunner{})
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank", Selection: Selection{
		Cut: &Cut{Files: 2, Bytes: 10 * M, Limits: []string{"HDD space of pool tank: …"}, HDDLimit: true}}}
	env.logCut(p)
	l := logs.String()
	if !strings.Contains(l, `level=WARN msg="`+HDDCutMsg+`" dataset=tank/d files=2 ssd_bytes=10M limits="HDD space of pool tank: …" fix="zpool list -v tank`) ||
		strings.Contains(l, "snapshot_shared") || strings.Contains(l, "second time") || strings.Contains(l, "needed") {
		t.Errorf("hdd only:\n%s", l)
	}
	logs.Reset()
	p.Selection.Cut = &Cut{Files: 1, Bytes: M, Need: M, Limits: []string{"quota of tank/d"}, GrowthLimit: true}
	env.logCut(p)
	l = logs.String()
	if !strings.Contains(l, `msg="`+SpaceCutMsg+`" dataset=tank/d files=1 ssd_bytes=1M needed=1M`) ||
		!strings.Contains(l, "# old snapshots") || strings.Contains(l, "zpool list") {
		t.Errorf("growth only:\n%s", l)
	}
	logs.Reset()
	p.Selection.Cut.HDDLimit = true
	env.logCut(p)
	if l = logs.String(); !strings.Contains(l, "zpool list -v tank") || !strings.Contains(l, "# old snapshots") {
		t.Errorf("both:\n%s", l)
	}
}

// A refquota limits referenced, which a move does not change: the room
// is the parent's (bounded by the member's own quota). Proxmox sets
// refquota on subvol-* (measured 2026-12-05).
func TestRoomOf(t *testing.T) {
	node := func(name string, kv ...string) zfs.TreeNode {
		p := map[string]zfs.Prop{}
		for i := 0; i+1 < len(kv); i += 2 {
			p[kv[i]] = zfs.Prop{Value: kv[i+1]}
		}
		return zfs.TreeNode{Name: name, Props: p}
	}
	tr := &zfs.Tree{Root: "tank/d", Filesystems: []zfs.TreeNode{
		node("tank/d", "available", "1000", "quota", "5000", "used", "4000", "refquota", "0", "referenced", "100"),
		node("tank/d/subvol", "available", "50", "quota", "0", "used", "950", "refquota", "1000", "referenced", "950"),
		node("tank/d/q", "available", "50", "quota", "400", "used", "350", "refquota", "1000", "referenced", "950"),
		node("tank/d/plain", "available", "100000000000", "quota", "0", "used", "1", "refquota", "0", "referenced", "1"),
		node("tank/d/unknown", "available", "-"),
	}}
	for name, want := range map[string]Room{
		"tank/d":         {1000, "quota of tank/d (4.88K)"},
		"tank/d/subvol":  {1000, "quota of tank/d (4.88K)"},
		"tank/d/q":       {50, "quota of tank/d/q (400B)"},
		"tank/d/plain":   {100000000000, "available space of tank/d/plain"},
		"tank/d/unknown": {Avail: -1},
	} {
		if got := RoomOf(tr, name); got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
	// Snapshots and less room than referenced: the note of check and
	// the plan.
	if n := SpaceNote(tr, "tank/d/plain", &Shared{Snapshots: 2}); n != nil {
		t.Errorf("plain: %+v", n)
	}
	tr.Filesystems[3] = node("tank/d/plain", "available", "100000000000", "quota", "0", "used", "1", "refquota", "0", "referenced", "200000000000")
	if n := SpaceNote(tr, "tank/d/plain", &Shared{Snapshots: 2}); n == nil || n.Msg != SpaceNoteMsg {
		t.Errorf("tight: %+v", n)
	}
	if n := SpaceNote(tr, "tank/d/plain", &Shared{Snapshots: 0}); n != nil {
		t.Errorf("no snapshots: %+v", n)
	}
	if n := SpaceNote(tr, "tank/d/plain", &Shared{Snapshots: 2, Mode: config.SnapshotSkip}); n != nil {
		t.Errorf("snapshot_shared skip: %+v", n)
	}
	if slop(32<<30, 5) != 1<<30 || slop(1<<30, 5) != 128<<20 || slop(100<<20, 5) != 50<<20 || slop(16<<40, 5) != 128<<30 {
		t.Error("slop")
	}
}

// Large files skipped as open are counted per night; a
// second run in the same night does not count; a file no longer open is
// dropped; from OpenNights on the plan warns and check reads the state.
func TestTrackOpenNights(t *testing.T) {
	dir := t.TempDir()
	var logs bytes.Buffer
	e := &Env{Log: slog.New(slog.NewTextHandler(&logs, nil)), StateDir: dir, SaveOpen: true}
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Members: []*Member{{Name: "tank/d"}}}
	open := func(files ...OpenFile) { p.Selection.OpenLarge = files }
	vm := OpenFile{Member: 0, Ino: 7, Path: "images/101/vm-101-disk-0.qcow2", Size: 32 << 30}
	other := OpenFile{Member: 0, Ino: 8, Path: "big.log", Size: 2 << 30}
	night := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC)
	for i, tc := range []struct {
		at    time.Time
		files []OpenFile
		warn  bool
	}{
		{night, []OpenFile{vm, other}, false},
		{night.Add(2 * time.Hour), []OpenFile{vm, other}, false}, // same night
		{night.Add(24 * time.Hour), []OpenFile{vm}, false},       // night 2; big.log closed
		{night.Add(47 * time.Hour), []OpenFile{vm, other}, true}, // night 3
	} {
		logs.Reset()
		e.Now = func() time.Time { return tc.at }
		open(tc.files...)
		e.trackOpen(p)
		if got := strings.Contains(logs.String(), OpenLongMsg); got != tc.warn {
			t.Fatalf("run %d: warned %v\n%s", i, got, logs.String())
		}
	}
	if !strings.Contains(logs.String(), `first="[images/101/vm-101-disk-0.qcow2 (32G, 3 nights)]"`) || strings.Contains(logs.String(), "big.log") {
		t.Errorf("warning:\n%s", logs.String())
	}
	long, err := OpenLongFiles(dir)
	if err != nil || len(long["tank/d"]) != 1 || long["tank/d"][0].Nights != 3 {
		t.Fatalf("check view %+v %v", long, err)
	}
	// dry run reads but does not save; nothing open drops the dataset.
	e.SaveOpen = false
	open()
	e.trackOpen(p)
	if long, _ := OpenLongFiles(dir); len(long["tank/d"]) != 1 {
		t.Fatal("dry run changed the state")
	}
	e.SaveOpen = true
	e.trackOpen(p)
	if b, _ := os.ReadFile(filepath.Join(dir, OpenStateFile)); strings.Contains(string(b), "tank/d") {
		t.Fatalf("dataset kept:\n%s", b)
	}
}

// Before a window opens, a running zfs send -p/-R of the
// dataset is waited for (polling, logged once), at most until the
// deadline.
func TestWaitSends(t *testing.T) {
	proc := t.TempDir()
	zfsBin := filepath.Join(t.TempDir(), "zfs")
	os.WriteFile(zfsBin, nil, 0o755)
	write := func(pid, cmd string) {
		os.MkdirAll(filepath.Join(proc, pid), 0o755)
		os.WriteFile(filepath.Join(proc, pid, "cmdline"), []byte(cmd), 0o644)
		os.WriteFile(filepath.Join(proc, pid, "status"), []byte("Uid:\t0\t0\t0\t0\n"), 0o644)
		os.Symlink(zfsBin, filepath.Join(proc, pid, "exe"))
	}
	write("10", "zfs\x00send\x00-R\x00tank@daily\x00")
	write("11", "zfs\x00send\x00-p\x00other/x@s\x00")
	var logs bytes.Buffer
	now := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC)
	sleeps := 0
	e := &Env{Log: slog.New(slog.NewTextHandler(&logs, nil)), ProcRoot: proc, SendExe: zfsBin, Now: func() time.Time { return now },
		Sleep: func(ctx context.Context, d time.Duration) error {
			sleeps++
			now = now.Add(d)
			if sleeps == 3 {
				os.RemoveAll(filepath.Join(proc, "10")) // the send ends
			}
			return nil
		}}
	if !e.waitSends(context.Background(), "tank/data", now.Add(time.Hour)) || sleeps != 3 {
		t.Fatalf("sleeps %d\n%s", sleeps, logs.String())
	}
	if strings.Count(logs.String(), "zfs send -p of the dataset running") != 1 ||
		!strings.Contains(logs.String(), `pid=10 command="zfs send -R tank@daily"`) || !strings.Contains(logs.String(), "zfs send finished") {
		t.Errorf("log:\n%s", logs.String())
	}
	// Unrelated sends do not delay; a send that outlasts the window
	// ends the moves of the night.
	if !e.waitSends(context.Background(), "tank/data", now.Add(time.Hour)) {
		t.Fatal("waited for an unrelated send")
	}
	write("12", "zfs\x00send\x00-p\x00tank/data@s\x00")
	sleeps = 0
	logs.Reset()
	if e.waitSends(context.Background(), "tank/data", now.Add(25*time.Second)) || sleeps != 3 ||
		!strings.Contains(logs.String(), "zfs send still running at the end of the schedule") {
		t.Fatalf("deadline: sleeps %d\n%s", sleeps, logs.String())
	}
}

// A process with the command line of a zfs send whose binary cannot be
// read is waited for like a send, with a WARN naming the fix.
func TestWaitSendsUnverified(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads the locked directory")
	}
	proc := t.TempDir()
	zfsBin := filepath.Join(t.TempDir(), "zfs")
	os.WriteFile(zfsBin, nil, 0o755)
	locked := filepath.Join(t.TempDir(), "locked")
	os.Mkdir(locked, 0)
	os.MkdirAll(filepath.Join(proc, "10"), 0o755)
	os.WriteFile(filepath.Join(proc, "10", "cmdline"), []byte("zfs\x00send\x00-p\x00tank/data@s\x00"), 0o644)
	os.WriteFile(filepath.Join(proc, "10", "status"), []byte("Uid:\t0\t0\t0\t0\n"), 0o644)
	os.Symlink(filepath.Join(locked, "zfs"), filepath.Join(proc, "10", "exe"))
	var logs bytes.Buffer
	now := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC)
	sleeps := 0
	e := &Env{Log: slog.New(slog.NewTextHandler(&logs, nil)), ProcRoot: proc, SendExe: zfsBin, Now: func() time.Time { return now },
		Sleep: func(ctx context.Context, d time.Duration) error {
			sleeps++
			now = now.Add(d)
			if sleeps == 2 {
				os.RemoveAll(filepath.Join(proc, "10"))
			}
			return nil
		}}
	if !e.waitSends(context.Background(), "tank/data", now.Add(time.Hour)) || sleeps != 2 {
		t.Fatalf("sleeps %d\n%s", sleeps, logs.String())
	}
	s := logs.String()
	if strings.Count(s, "level=WARN msg=\""+SendUnverifiedMsg+"\"") != 1 || !strings.Contains(s, "pid=10") ||
		!strings.Contains(s, "CAP_SYS_PTRACE") || strings.Contains(s, SendWaitMsg) {
		t.Errorf("log:\n%s", s)
	}
}

// A mountpoint=legacy member that is mounted is processed
// at its (first) mount; one mounted nowhere is skipped.
func TestResolveLegacy(t *testing.T) {
	mi := filepath.Join(t.TempDir(), "mountinfo")
	os.WriteFile(mi, []byte("22 1 0:50 / /tank/d rw - zfs tank/d rw\n"+
		"30 22 0:51 / /var/lib/docker/zfs/graph/abc rw - zfs tank/d/leg rw\n"+
		"31 22 0:51 / /mnt/second\\040copy rw - zfs tank/d/leg rw\n"+
		"32 22 0:52 /sub /mnt/sub rw - zfs tank/d/sub rw\n"), 0o644)
	n := func(name, mp, mounted string) zfs.TreeNode {
		return zfs.TreeNode{Name: name, Props: map[string]zfs.Prop{"mountpoint": {Value: mp}, "mounted": {Value: mounted}}}
	}
	tr := &zfs.Tree{Root: "tank/d", Filesystems: []zfs.TreeNode{n("tank/d", "/tank/d", "yes"), n("tank/d/leg", "legacy", "yes"),
		n("tank/d/sub", "legacy", "yes"), n("tank/d/off", "legacy", "no")}}
	if err := ResolveLegacy(mi, tr); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range tr.Filesystems {
		got = append(got, f.Props["mountpoint"].Value)
	}
	want := []string{"/tank/d", "/var/lib/docker/zfs/graph/abc", "legacy", "legacy"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%q", got)
	}
	if sk := MemberSkip(tr.Filesystems[1], nil); sk != nil {
		t.Errorf("mounted legacy skipped: %+v", sk)
	}
	for _, i := range []int{2, 3} {
		if sk := MemberSkip(tr.Filesystems[i], nil); sk == nil || sk.Reason != LegacyReason {
			t.Errorf("%s: %+v", tr.Filesystems[i].Name, sk)
		}
	}
	_ = io.Discard
}

// The HDD space of a raidz pool compares with logical bytes: deflated
// by the parity share. Recorded 2026-12-06 on a
// throwaway pool (6 × 1 GiB raidz2, special mirror, 600 MiB on the
// HDDs): `zfs get available` of the pool root said 3170459648; the raw
// numbers would have allowed 4.6 GiB.
func TestHDDFreeRaidz(t *testing.T) {
	js, err := os.ReadFile("../zfs/testdata/zpool-status-raidz2.json")
	if err != nil {
		t.Fatal(err)
	}
	vs, err := zfs.ParseStatusJSON(js, "tiertest-fixrz")
	if err != nil {
		t.Fatal(err)
	}
	const avail = 3170459648
	got := hddFree(vs, nil)
	if d := got - avail; d < -avail/100 || d > avail/100 {
		t.Errorf("hddFree %d, zfs available %d", got, avail)
	}
	// A mirror (def_space = total_space) or no def_space: raw.
	m := []zfs.TopVdev{{Class: "normal", Alloc: 1 << 30, Size: 10 << 30, DefSize: 10 << 30}, {Class: "special", Size: 1 << 30}}
	if got, want := hddFree(m, nil), int64(9<<30-slop(10<<30, 5)); got != want {
		t.Errorf("mirror: %d, want %d", got, want)
	}
	m[0].DefSize = 0
	if got, want := hddFree(m, nil), int64(9<<30-slop(10<<30, 5)); got != want {
		t.Errorf("no def_space: %d, want %d", got, want)
	}
}
