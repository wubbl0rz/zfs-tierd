package mover

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

func TestSharedOf(t *testing.T) {
	tree := &zfs.Tree{Root: "tank/data", Filesystems: []zfs.TreeNode{
		{Name: "tank/data", Props: map[string]zfs.Prop{"origin": {Value: "-"}, "usedbysnapshots": {Value: "1048576"}}},
		{Name: "tank/data/basevol-100-disk-0", Props: map[string]zfs.Prop{"origin": {Value: "-"}}},
		{Name: "tank/data/subvol-101-disk-0", Props: map[string]zfs.Prop{"origin": {Value: "tank/data/basevol-100-disk-0@__base__"}}},
		{Name: "tank/data/ext", Props: map[string]zfs.Prop{"origin": {Value: "tank/other@s"}}},
	}}
	t0 := time.Unix(1_700_000_000, 0)
	snaps := []zfs.Snapshot{
		{Name: "tank/data@a", CreateTxg: 10, Creation: t0},
		{Name: "tank/data@b", CreateTxg: 30, Creation: t0.Add(time.Hour)},
		{Name: "tank/data/basevol-100-disk-0@__base__", CreateTxg: 20, Clones: []string{"tank/data/subvol-101-disk-0"}},
		{Name: "tank/data/subvol-101-disk-0@daily", CreateTxg: 40},
	}
	asked := []string{}
	origin := func(o string) (uint64, error) { asked = append(asked, o); return 5, nil }
	sh, err := SharedOf(tree, snaps, config.Rules{SnapshotShared: config.SnapshotMove}, origin)
	if err != nil {
		t.Fatal(err)
	}
	type lim struct{ clone, snap uint64 }
	got := map[string]lim{}
	for n, s := range sh {
		got[n] = lim{s.CloneTxg, s.SnapTxg}
	}
	want := map[string]lim{
		"tank/data":                    {0, 0},
		"tank/data/basevol-100-disk-0": {20, 0}, // its snapshot has clones
		"tank/data/subvol-101-disk-0":  {20, 0}, // a clone of it
		"tank/data/ext":                {5, 0},  // origin outside the tree, asked for
	}
	if !reflect.DeepEqual(got, want) || !slices.Equal(asked, []string{"tank/other@s"}) {
		t.Fatalf("move: %+v asked %v", got, asked)
	}
	if s := sh["tank/data"]; s.Snapshots != 2 || s.Newest.Name != "tank/data@b" || s.Oldest.Name != "tank/data@a" || s.UsedBySnapshots != 1<<20 {
		t.Errorf("snapshots %+v", s)
	}
	sh, _ = SharedOf(tree, snaps, config.Rules{SnapshotShared: config.SnapshotSkip}, origin)
	if s := sh["tank/data"]; s.SnapTxg != 30 || s.CloneTxg != 0 {
		t.Errorf("skip: %+v", s)
	}
	if s := sh["tank/data/subvol-101-disk-0"]; s.SnapTxg != 40 || s.CloneTxg != 20 {
		t.Errorf("skip clone: %+v", s)
	}
	if s := sh["tank/data/subvol-101-disk-0"]; s.why(20) != SkipSharedClone || s.why(21) != SkipSharedSnapshot || s.why(41) != "" {
		t.Errorf("why")
	}
	if _, err := SharedOf(tree, snaps, config.Rules{}, func(string) (uint64, error) { return 0, errors.New("x") }); err == nil {
		t.Error("origin error ignored")
	}

	// Notes name the clones and the snapshot space.
	notes := sh["tank/data/basevol-100-disk-0"].Notes("tank/data/basevol-100-disk-0", t0)
	if len(notes) != 3 || notes[0].Msg != CloneSnapsMsg || !strings.Contains(notes[0].Text(), "clones: tank/data/subvol-101-disk-0") {
		t.Errorf("notes %+v", notes)
	}
	notes = sh["tank/data/subvol-101-disk-0"].Notes("tank/data/subvol-101-disk-0", t0)
	if notes[0].Msg != CloneOriginMsg || !strings.Contains(notes[0].Text(), "origin: tank/data/basevol-100-disk-0@__base__") {
		t.Errorf("clone notes %+v", notes)
	}
	notes = sh["tank/data"].Notes("tank/data", t0.Add(25*time.Hour))
	if len(notes) != 2 || notes[0].Msg != SnapshotsMsg || !strings.Contains(notes[0].Text(), "used_by_snapshots: 1M; newest: 24h ago; oldest: 25h ago; snapshot_shared: skip") ||
		notes[1].Msg != SnapSkipMsg {
		t.Errorf("snapshot notes %+v", notes)
	}
}

// Blocks shared with a clone origin are never moved, nor
// with snapshot_shared: skip blocks born before the newest snapshot; a
// file with shared blocks is moved by ranges, never whole.
func TestSelectShared(t *testing.T) {
	files := map[uint64]fileSpec{
		// Born in the template: all shared with the origin.
		1: {paths: []string{"usr/bin/bash"}, size: 2 * M, ext: []zfs.Extent{born(ssd(0, 2*M), 20)}},
		// Written in the clone after it was made: moves.
		2: {paths: []string{"own.bin"}, size: M, ext: []zfs.Extent{born(ssd(0, M), 25)}},
		// Template file appended to in the clone: only the new block.
		3: {paths: []string{"var/log/x"}, size: 2 * M, ext: []zfs.Extent{born(ssd(0, M), 15), born(ssd(M, M), 26)}},
		// Born before the newest snapshot (txg 30), after the origin.
		4: {paths: []string{"snap.bin"}, size: M, ext: []zfs.Extent{born(ssd(0, M), 28)}},
	}
	// Many ranges: 70 new blocks between shared ones, still by ranges.
	var many []zfs.Extent
	for i := uint64(0); i < 140; i++ {
		b := uint64(10)
		if i%2 == 1 {
			b = 50
		}
		many = append(many, born(ssd(i*M, M), b))
	}
	files[5] = fileSpec{paths: []string{"many.bin"}, size: 140 * M, ext: many}

	in := input(config.Rules{}, nil, files)
	in.Shared = &Shared{CloneTxg: 20}
	s := Select(in)
	moves := map[string]Candidate{}
	for _, c := range s.Move {
		moves[c.rel()] = c
	}
	if len(moves) != 4 || !moves["own.bin"].Whole() || moves["snap.bin"].Ranges != nil {
		t.Fatalf("moves %+v", s.Move)
	}
	if r := moves["var/log/x"].Ranges; !reflect.DeepEqual(r, []zfs.Range{{Offset: M, Length: M}}) || moves["var/log/x"].OnSSD != 2*M {
		t.Errorf("appended: %+v", moves["var/log/x"])
	}
	if c := moves["many.bin"]; c.Whole() || len(c.Ranges) != 70 || c.Bytes != 70*M {
		t.Errorf("many: whole=%v ranges=%d bytes=%d", c.Whole(), len(c.Ranges), c.Bytes)
	}
	if tl := s.SkippedTally(SkipSharedClone); tl.Files != 1 || tl.Bytes != 2*M {
		t.Errorf("skipped clone %+v", tl)
	}
	if tl := s.Shared[SkipSharedClone]; tl == nil || tl.Files != 3 || tl.Bytes != 2*M+M+70*M {
		t.Errorf("shared clone %+v", tl)
	}

	// snapshot_shared: skip with the newest snapshot at txg 30.
	in = input(config.Rules{}, nil, files)
	in.Shared = &Shared{CloneTxg: 20, SnapTxg: 30}
	s = Select(in)
	var rels []string
	for _, c := range s.Move {
		rels = append(rels, c.rel())
	}
	slices.Sort(rels)
	if !slices.Equal(rels, []string{"many.bin"}) {
		t.Errorf("skip moves %v", rels)
	}
	if tl := s.SkippedTally(SkipSharedSnapshot); tl.Files != 2 { // own.bin, snap.bin
		t.Errorf("skipped snapshot %+v", tl)
	}
	if tl := s.SkippedTally(SkipSharedClone); tl.Files != 2 { // bash, var/log/x (has clone-shared bytes)
		t.Errorf("skipped clone %+v", tl)
	}

	// A pinned file in a clone: its HDD blocks shared with the origin
	// stay on the HDDs.
	files = map[uint64]fileSpec{
		1: {paths: []string{"keep/a"}, size: 2 * M, ext: []zfs.Extent{born(hdd(0, M), 10), born(hdd(M, M), 30)}},
	}
	in = input(config.Rules{Pinned: []string{"keep/**"}}, nil, files)
	in.Shared = &Shared{CloneTxg: 20}
	s = Select(in)
	if len(s.Correct) != 1 || !reflect.DeepEqual(s.Correct[0].Ranges, []zfs.Range{{Offset: M, Length: M}}) {
		t.Errorf("pinned in a clone: %+v", s.Correct)
	}
}

// Move keeps the night state: the entry is created before the first
// window with the files of the batch and removed when the correction
// run finished; a stop before the correction leaves it with the moved
// files.
func TestMoveNightState(t *testing.T) {
	dir := t.TempDir()
	store := night.Store{Dir: t.TempDir()}
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 2, dir)
	p.MaxBirth = 77
	env, logs := scriptEnv(r)
	opt := scriptOpt(64 << 20)
	opt.Night = store
	var during *night.Night
	r.rewrite = func([]string) error {
		during, _ = store.Load("tank")
		return nil
	}
	if _, err := env.Move(context.Background(), p, opt); err != nil {
		t.Fatal(err)
	}
	if during == nil || during.Txg != 77 || during.GUID != 4242 || len(during.Datasets["tank/d"].Moved["tank/d"]) != 2 {
		t.Fatalf("state during the window: %+v\n%s", during, logs)
	}
	if n, err := store.Load("tank"); n != nil || err != nil {
		t.Fatalf("state after the run: %+v %v", n, err)
	}

	// A health stop after the batch: no correction, the entry stays.
	p = scriptPlan(t, 4096, 2, t.TempDir())
	p.MaxBirth = 80
	calls := 0
	opt.Health = func(context.Context) error {
		calls++
		if calls > 1 {
			return &PoolStopError{Pool: "tank", Reason: "pool DEGRADED"}
		}
		return nil
	}
	if _, err := env.Move(context.Background(), p, opt); err == nil {
		t.Fatal("no stop")
	}
	n, err := store.Load("tank")
	if err != nil || n == nil || n.Txg != 80 || !slices.Equal(n.Pending(), []string{"tank/d"}) || len(n.Datasets["tank/d"].Moved["tank/d"]) != 2 {
		t.Fatalf("state after a stop: %+v %v", n, err)
	}
}

// After a crash (the night state says windows were open, no correction
// ran): the correction-only pass opens no window, brings the window
// blocks of a pinned file and a new file back, leaves a file the mover
// moved and the pre-night blocks of an old file on the HDDs (all blocks
// of an old file in a pin come back), and removes the entry.
func TestCorrectPending(t *testing.T) {
	dir := t.TempDir()
	movedIno := write(t, filepath.Join(dir, "moved.bin"), 4096)
	newIno := write(t, filepath.Join(dir, "new.bin"), 4096)
	pinIno := write(t, filepath.Join(dir, "keep/db"), 4096)
	oldIno := write(t, filepath.Join(dir, "old.log"), 2*4096)
	write(t, filepath.Join(dir, "quiet.bin"), 4096)
	pinnedIno := write(t, filepath.Join(dir, "pinned/old.db"), 2*4096)
	st, err := os.Stat(filepath.Join(dir, "pinned"))
	if err != nil {
		t.Fatal(err)
	}

	const ds = "tiertest/d"
	blocks := []fakeBlock{
		{ds, movedIno, 0, 0, 4096, 150},
		{ds, newIno, 0, 0, 4096, 150},
		{ds, pinIno, 0, 0, 4096, 150},
		{ds, oldIno, 0, 0, 4096, 50},
		{ds, oldIno, 4096, 0, 4096, 150},
		{ds, pinnedIno, 0, 0, 4096, 50},
		{ds, pinnedIno, 4096, 0, 4096, 150},
	}
	r := &treeRunner{resp: map[string]string{
		planPropsCmd + ds: planPropsOut(ds, dir),
		"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + ds: treeOut(
			nodeSpec{ds, "filesystem", "1048576", "local", "yes", "-", dir, "on"}),
		"zpool status -j --json-int tiertest": readFixture(t, "zpool-status-j.json"),
		"zdb -C tiertest":                     readFixture(t, "zdb-C.txt"),
		"zdb -bbbbb -L tiertest":              bbbbbOut(blocks...),
	}}
	registerFS(t, ds, dir)
	stream := r
	var logs bytes.Buffer
	env := NewEnv(&zfs.Client{R: zfstest.Plain(stream)}, slog.New(slog.NewTextHandler(&logs, nil)))
	env.Sleep = func(context.Context, time.Duration) error { return nil }
	env.StateDir = t.TempDir()
	pin := KeepEntry{Dataset: ds, Member: ds, Path: filepath.Join(dir, "pinned"), Inode: st.Sys().(*syscall.Stat_t).Ino,
		IsDir: true, Pinned: true}
	if _, err := UpdateKeep(env.StateDir, []KeepEntry{pin}, nil, time.Now()); err != nil {
		t.Fatal(err)
	}

	store := night.Store{Dir: t.TempDir()}
	n, err := store.Begin("tiertest", 4242, 100, time.Now().Add(-time.Minute), ds, 0)
	if err != nil {
		t.Fatal(err)
	}
	store.Moved(n, ds, ds, []uint64{movedIno})
	n, _ = store.Load("tiertest")
	d := config.Dataset{Name: ds, Rules: config.Rules{Pinned: []string{"keep/**"}, SnapshotShared: config.SnapshotMove}}
	opt := Options{Flags: rewrite.Flags{Physical: true}, Night: store}
	res, err := env.CorrectPending(context.Background(), d, []string{ds}, n, opt)
	if err != nil {
		t.Fatal(err)
	}
	var rw []string
	for _, c := range r.calls {
		if strings.HasPrefix(c, "zfs rewrite") {
			rw = append(rw, strings.TrimPrefix(c, "zfs rewrite "))
		}
		if strings.HasPrefix(c, "zfs set") {
			t.Errorf("window opened: %s", c)
		}
	}
	slices.Sort(rw)
	want := []string{
		"-o 0 -l 4096 " + filepath.Join(dir, "keep/db"),
		"-o 0 -l 4096 " + filepath.Join(dir, "new.bin"),
		"-o 0 -l 4096 " + filepath.Join(dir, "pinned/old.db"),
		"-o 4096 -l 4096 " + filepath.Join(dir, "pinned/old.db"),
	}
	if !slices.Equal(rw, want) || res.Corrected.Files != 3 {
		t.Errorf("rewrites %q corrected %+v\n%s", rw, res.Corrected, logs.String())
	}
	var zdbCalls []string
	for _, c := range r.calls {
		if isInventory(c) {
			zdbCalls = append(zdbCalls, c)
		}
	}
	if len(zdbCalls) != 1 {
		t.Errorf("zdb calls %q", zdbCalls)
	}
	if n, err := store.Load("tiertest"); n != nil || err != nil {
		t.Errorf("entry left: %+v %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(store.Dir, "night-tiertest.jsonl")); !os.IsNotExist(err) {
		t.Errorf("file left: %v", err)
	}
}

func itoa(n uint64) string { return strconv.FormatUint(n, 10) }
