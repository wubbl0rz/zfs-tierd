package mover

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

const G = 1 << 30

// Patterns as in .gitignore.
func TestMatchPattern(t *testing.T) {
	for _, tc := range []struct {
		pattern, path string
		fold, want    bool
	}{
		{"cache/", "cache/a", false, true},       // trailing "/": directory, everything below
		{"cache/", "x/y/cache/z/a", false, true}, // ... at any depth (no "/" inside)
		{"cache/", "cache", false, false},        // ... a file named cache is no directory
		{"cache/", "xcache/a", false, false},     // whole names only
		{"node_modules", "app/node_modules/x/y.js", false, true},
		{"projects/current", "projects/current/plan.odt", false, true}, // a directory without wildcards
		{"projects/current", "projects/current", false, true},          // or a file
		{"projects/current", "other/projects/current/x", false, false}, // anchored
		{"projects/current/", "projects/current/a/b", false, true},
		{"projects/*", "projects/a/b/c", false, true}, // matches the directory projects/a
		{"*.d", "etc/conf.d/x", false, true},          // a name pattern matches directories too
		{"*.tmp", "A.TMP", false, false},
		{"*.tmp", "dir/A.TMP", true, true}, // casesensitivity=insensitive|mixed
		{"Cache/", "x/cache/y", true, true},
		{"projects/current", "Projects/Current/x", true, true},
		{"**/cache/**", "x/cache/y", false, true},
		{"keep/**", "keep/a/b", false, true},
	} {
		if got := matchPattern(tc.pattern, tc.fold, tc.path); got != tc.want {
			t.Errorf("%q vs %q (fold %v): %v", tc.pattern, tc.path, tc.fold, got)
		}
	}
}

// The plan counts the files per pattern; check --full and the plan log
// report them, and warn for a path pattern that matches nothing.
func TestPinnedCountsAndReport(t *testing.T) {
	rules := config.Rules{Pinned: []string{"*.tmp", "cache/", "projects/current", "typo/**", "nothing/here/"}}
	in := input(rules, nil, map[uint64]fileSpec{
		1: {paths: []string{"a.tmp"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		2: {paths: []string{"x/cache/b"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		3: {paths: []string{"projects/current/c"}, size: M, ext: []zfs.Extent{hdd(0, M)}},
		4: {paths: []string{"projects/current/d.tmp"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		5: {paths: []string{"other"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
	})
	s := Select(in)
	if want := []int{2, 1, 2, 0, 0}; !reflect.DeepEqual(s.PinnedCounts, want) {
		t.Errorf("counts %v, want %v", s.PinnedCounts, want)
	}
	if s.SkippedTally(SkipPinned).Files != 3 || len(s.Correct) != 1 || len(s.Move) != 1 {
		t.Errorf("pinned %+v correct %d move %d", s.SkippedTally(SkipPinned), len(s.Correct), len(s.Move))
	}
	msgs := PinnedReport("tank/data", "/tank/data", rules.Pinned, s.PinnedCounts)
	if len(msgs) != 2 || msgs[0].Level != slog.LevelWarn || msgs[1].Level != slog.LevelWarn {
		t.Fatalf("%+v", msgs)
	}
	if msgs[0].Attrs[3] != "typo/**" || msgs[1].Attrs[3] != "nothing/here/" ||
		msgs[1].Fix != "ls -d /tank/data/nothing/here   # does it exist?" {
		t.Errorf("warnings %+v", msgs)
	}
	// Name patterns matching nothing are one note, no warning (temporary
	// files come and go); nothing when every pattern matches.
	msgs = PinnedReport("tank/data", "/tank/data", []string{"*.tmp", "*.part", "*.db"}, []int{0, 0, 3})
	if len(msgs) != 1 || msgs[0].Level != slog.LevelInfo || msgs[0].Msg != PinnedUnmatchedMsg ||
		msgs[0].Text != `pinned "*.tmp", "*.part" match no file` || msgs[0].Attrs[3] != `"*.tmp", "*.part"` {
		t.Errorf("name patterns: %+v", msgs)
	}
	if msgs := PinnedReport("tank/data", "/tank/data", []string{"*.part"}, []int{0}); len(msgs) != 1 || msgs[0].Text != `pinned "*.part" matches no file` {
		t.Errorf("one name pattern: %+v", msgs)
	}
	if msgs := PinnedReport("tank/data", "/tank/data", []string{"*.db"}, []int{1}); len(msgs) != 0 {
		t.Errorf("all match: %+v", msgs)
	}
	// Case folding comes from the member's filesystem.
	in = input(config.Rules{Pinned: []string{"*.tmp"}}, nil, map[uint64]fileSpec{1: {paths: []string{"B.TMP"}, size: M, ext: []zfs.Extent{ssd(0, M)}}})
	in.Fold = true
	if s := Select(in); s.PinnedCounts[0] != 1 || len(s.Move) != 0 {
		t.Errorf("fold: %+v", s)
	}
	if !Fold(map[string]zfs.Prop{"casesensitivity": {Value: "mixed"}}) || Fold(map[string]zfs.Prop{"casesensitivity": {Value: "sensitive"}}) {
		t.Error("Fold")
	}
}

// A 64 GiB sparse file with 2 MiB of data is moved by
// its extents and counted as 2 MiB, not by its size (129 windows).
func TestSparseFile(t *testing.T) {
	const size = 64 * G
	in := input(config.Rules{}, nil, map[uint64]fileSpec{
		1: {paths: []string{"sparse.img"}, size: size, ext: []zfs.Extent{ssd(0, M), ssd(40*G, M)}},
		2: {paths: []string{"dense"}, size: 3 * M, ext: []zfs.Extent{ssd(0, M), ssd(M, 2*M)}},
		// holes at the end: not covered either
		3: {paths: []string{"tail"}, size: 4 * M, ext: []zfs.Extent{ssd(0, M)}},
	})
	s := Select(in)
	byPath := map[string]Candidate{}
	for _, c := range s.Move {
		byPath[c.rel()] = c
	}
	sp := byPath["sparse.img"]
	if sp.Whole() || sp.Bytes != 2*M || sp.OnSSD != 2*M || len(sp.Ranges) != 2 {
		t.Errorf("sparse: %+v", sp)
	}
	if d := byPath["dense"]; !d.Whole() || d.Bytes != 3*M {
		t.Errorf("dense: %+v", d)
	}
	if d := byPath["tail"]; d.Whole() || d.Bytes != M {
		t.Errorf("tail: %+v", d)
	}
	us := splitUnits(s.Move, 128*M)
	var total uint64
	for _, u := range us {
		total += u.bytes()
	}
	if total != 6*M || Bytes(s.Move) != 6*M {
		t.Errorf("units %d bytes %d, plan %d", len(us), total, Bytes(s.Move))
	}

	// More than MaxRanges extents: one whole-file call (zfs rewrite
	// skips holes), counted and split by its data.
	var ext []zfs.Extent
	for i := range uint64(MaxRanges + 1) {
		ext = append(ext, ssd(i*G/2, M))
	}
	s = Select(input(config.Rules{}, nil, map[uint64]fileSpec{1: {paths: []string{"many"}, size: size, ext: ext}}))
	c := s.Move[0]
	if !c.Whole() || c.Bytes != (MaxRanges+1)*M || len(c.Data) != MaxRanges+1 {
		t.Fatalf("many: whole %v bytes %d data %d", c.Whole(), c.Bytes, len(c.Data))
	}
	us = splitUnits(s.Move, 128*M)
	total = 0
	for _, u := range us {
		total += u.bytes()
	}
	if total != (MaxRanges+1)*M {
		t.Errorf("many: units cover %d bytes", total)
	}
	// Small enough: one unit, one whole-file call.
	if us := splitUnits(s.Move, 256*M); len(us) != 1 || us[0].r != nil {
		t.Errorf("many, big chunk: %d units", len(us))
	}
}

func TestDataRanges(t *testing.T) {
	got := dataRanges([]zfs.Extent{ssd(0, M), hdd(M, M), ssd(4*M, 2*M), ssd(9*M, M)}, 5*M)
	if want := []zfs.Range{{Offset: 0, Length: 2 * M}, {Offset: 4 * M, Length: M}}; !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
	if !covers([]zfs.Extent{ssd(0, M), ssd(M, M)}, 2*M-5) || covers([]zfs.Extent{ssd(M, M)}, 2*M) || covers(nil, 1) {
		t.Error("covers")
	}
}

// A ctime in the future is no change, an age in the future is not
// young; such a file is moved, and one with an age in the future is
// counted.
func TestFutureCtime(t *testing.T) {
	rules := config.Rules{MinAge: config.Duration(time.Hour)}
	recent := invStart.Add(-time.Second)
	in := input(rules, nil, map[uint64]fileSpec{
		1: {paths: []string{"future.bin"}, size: M, ctime: now.Add(48 * time.Hour), ext: []zfs.Extent{ssd(0, M)}},
		2: {paths: []string{"slightly.bin"}, size: M, ctime: now.Add(time.Minute), ext: []zfs.Extent{ssd(0, M)}},
		3: {paths: []string{"young.bin"}, size: M, ctime: now.Add(-time.Minute), ext: []zfs.Extent{ssd(0, M)}},
		// touch -d: the mtime in the future, the ctime not.
		4: {paths: []string{"touched.bin"}, size: M, btime: old, mtime: now.Add(48 * time.Hour), ctime: old,
			ext: []zfs.Extent{ssd(0, M)}},
		// chmod while the clock was ahead: only the ctime in the
		// future, the file itself is young.
		5: {paths: []string{"chmod.bin"}, size: M, btime: recent, mtime: recent, ctime: now.Add(48 * time.Hour),
			ext: []zfs.Extent{ssd(0, M)}},
		// Old btime and mtime, only the ctime in the future: old, and
		// no future age to warn about.
		6: {paths: []string{"oldctime.bin"}, size: M, btime: old, mtime: old, ctime: now.Add(48 * time.Hour),
			ext: []zfs.Extent{ssd(0, M)}},
	})
	s := Select(in)
	var moved []string
	for _, c := range s.Move {
		moved = append(moved, c.rel())
	}
	slices.Sort(moved)
	if !reflect.DeepEqual(moved, []string{"future.bin", "oldctime.bin", "touched.bin"}) {
		t.Errorf("move %v", moved)
	}
	slices.Sort(s.FutureFirst)
	if s.FutureAge != 2 || !reflect.DeepEqual(s.FutureFirst, []string{"future.bin", "touched.bin"}) {
		t.Errorf("future %d %v", s.FutureAge, s.FutureFirst)
	}
	// slightly ahead (within FutureSlack): changed since the inventory.
	if s.SkippedTally(SkipChanged).Files != 2 {
		t.Errorf("changed %+v", s.SkippedTally(SkipChanged))
	}
	if s.SkippedTally(SkipYoung).Files != 1 {
		t.Errorf("young %+v", s.SkippedTally(SkipYoung))
	}
	// The correction run's rule: not young.
	if r := keepReason(rules, false, []string{"future.bin"}, &scan.File{Ctime: now.Add(48 * time.Hour)}, now); r != "" {
		t.Errorf("keepReason %q", r)
	}
}

func TestSpecial(t *testing.T) {
	vs := []zfs.TopVdev{{Class: "normal", Size: 100 * G, Alloc: 90 * G}, {Class: "special", Size: 100 * G, Alloc: 70 * G},
		{Class: "special", Size: 100 * G, Alloc: 80 * G}}
	sp := SpecialOf(vs, ReservePct(func(string) (string, error) { return "25", nil }))
	if sp.Size != 200*G || sp.Alloc != 150*G || sp.DataLimit() != 150*G || !sp.Full() {
		t.Errorf("%+v limit %d", sp, sp.DataLimit())
	}
	if ReservePct(nil) != DefaultReservePct || ReservePct(func(string) (string, error) { return "x", nil }) != DefaultReservePct {
		t.Error("ReservePct default")
	}
	sp.Alloc = 10 * G
	if sp.Full() || PinnedFit("tank/d", 150*G, sp) != nil {
		t.Error("fits")
	}
	m := PinnedFit("tank/d", 151*G, sp)
	if m == nil || m.Level != slog.LevelWarn || m.Msg != PinnedTooBigMsg {
		t.Errorf("%+v", m)
	}
}

// The correction run is skipped with a warning when the
// special class is above its data limit; the night counts as corrected.
func TestCorrectionSkippedWhenSpecialFull(t *testing.T) {
	dir := t.TempDir()
	newIno := write(t, filepath.Join(dir, "new.bin"), 4096)
	const ds = "tiertest/d"
	r := &treeRunner{resp: map[string]string{
		planPropsCmd + ds: planPropsOut(ds, dir),
		"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + ds: treeOut(
			nodeSpec{ds, "filesystem", "1048576", "local", "yes", "-", dir, "on"}),
		"zpool status -j --json-int tiertest": readFixture(t, "zpool-status-j.json"),
		"zdb -C tiertest":                     readFixture(t, "zdb-C.txt"),
		"zdb -bbbbb -L tiertest":              bbbbbOut(fakeBlock{ds, newIno, 0, 0, 4096, 150}),
	}}
	registerFS(t, ds, dir)
	var logs bytes.Buffer
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(&logs, nil)))
	env.Sleep = func(context.Context, time.Duration) error { return nil }
	// The fixture's special vdev is 1.2 % full; a reserve of 99 % leaves
	// 1 % for data.
	env.ModuleParam = func(string) (string, error) { return "99", nil }

	store := night.Store{Dir: t.TempDir()}
	n, err := store.Begin("tiertest", 4242, 100, time.Now().Add(-time.Minute), ds, 0)
	if err != nil {
		t.Fatal(err)
	}
	d := config.Dataset{Name: ds, Rules: config.Rules{SnapshotShared: config.SnapshotMove}}
	opt := Options{Flags: rewrite.Flags{Physical: true}, Night: store}
	res, err := env.CorrectPending(context.Background(), d, []string{ds}, n, opt)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range r.calls {
		if strings.HasPrefix(c, "zfs rewrite") {
			t.Errorf("rewrite with a full special vdev: %s", c)
		}
	}
	if !res.CorrectionSkipped || res.Corrected.Files != 0 || !strings.Contains(logs.String(), "level=WARN msg=\""+CorrectionFullMsg) {
		t.Errorf("skipped %v corrected %+v\n%s", res.CorrectionSkipped, res.Corrected, logs.String())
	}
	if n, err := store.Load("tiertest"); n != nil || err != nil {
		t.Errorf("entry left: %+v %v", n, err)
	}
}

// The correction run fills the SSD: once it reaches its data limit the
// run stops with a warning, and only the files rewritten before count as
// back on the SSD.
func TestCorrectionStopsAtDataLimit(t *testing.T) {
	dir := t.TempDir()
	var blocks []fakeBlock
	for _, n := range []string{"a.bin", "b.bin", "c.bin"} {
		blocks = append(blocks, fakeBlock{"tiertest/d", write(t, filepath.Join(dir, n), 4096), 0, 0, 4096, 150})
	}
	const ds = "tiertest/d"
	const statusCmd = "zpool status -j --json-int tiertest"
	// Data limit 75 % of the special vdev (1509949440): 6000 bytes of
	// room, full after the first file.
	status := func(alloc int) string {
		return strings.Replace(readFixture(t, "zpool-status-j.json"), `"class":"special","state":"ONLINE","alloc_space":23544320`,
			`"class":"special","state":"ONLINE","alloc_space":`+strconv.Itoa(alloc), 1)
	}
	r := &treeRunner{resp: map[string]string{
		planPropsCmd + ds: planPropsOut(ds, dir),
		"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + ds: treeOut(
			nodeSpec{ds, "filesystem", "1048576", "local", "yes", "-", dir, "on"}),
		statusCmd:                status(1509949440 - 6000),
		"zdb -C tiertest":        readFixture(t, "zdb-C.txt"),
		"zdb -bbbbb -L tiertest": bbbbbOut(blocks...),
	}}
	r.onRewrite = func([]string) {
		r.mu.Lock()
		r.resp[statusCmd] = status(1509949440)
		r.mu.Unlock()
	}
	registerFS(t, ds, dir)
	var logs bytes.Buffer
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(&logs, nil)))
	env.Sleep = func(context.Context, time.Duration) error { return nil }
	env.ModuleParam = func(string) (string, error) { return "25", nil }

	store := night.Store{Dir: t.TempDir()}
	n, err := store.Begin("tiertest", 4242, 100, time.Now().Add(-time.Minute), ds, 0)
	if err != nil {
		t.Fatal(err)
	}
	d := config.Dataset{Name: ds, Rules: config.Rules{SnapshotShared: config.SnapshotMove}}
	opt := Options{Flags: rewrite.Flags{Physical: true}, Night: store}
	res, err := env.CorrectPending(context.Background(), d, []string{ds}, n, opt)
	if err != nil {
		t.Fatal(err)
	}
	rewrites := 0
	for _, c := range r.calls {
		if strings.HasPrefix(c, "zfs rewrite") {
			rewrites++
		}
	}
	if rewrites != 1 || res.Corrected.Files != 1 || res.CorrectionCut != 2 ||
		!strings.Contains(logs.String(), `level=WARN msg="`+CorrectionCutMsg+`" dataset=tiertest/d files_left=2 bytes_left=8K`) {
		t.Errorf("rewrites %d corrected %+v cut %d\n%s", rewrites, res.Corrected, res.CorrectionCut, logs.String())
	}
}

// min_age counts from the age (scan.File.Age): a file renamed or
// chmod'ed (new ctime, old btime and mtime) is old and moves, oldest age
// first; a copy (new btime) and a written file (new mtime) are young;
// without a btime the ctime counts. A ctime since the inventory still
// skips the file as changed.
func TestSelectAge(t *testing.T) {
	rules := config.Rules{MinAge: config.Duration(time.Hour)}
	recent := invStart.Add(-time.Second)
	ext := []zfs.Extent{ssd(0, M)}
	in := input(rules, nil, map[uint64]fileSpec{
		1: {paths: []string{"mv.bin"}, size: M, btime: old, mtime: old.Add(time.Hour), ctime: recent, ext: ext},
		2: {paths: []string{"chmod.bin"}, size: M, btime: old.Add(3 * time.Hour), mtime: old, ctime: recent.Add(-time.Second), ext: ext},
		3: {paths: []string{"copy.bin"}, size: M, btime: recent, mtime: old, ctime: recent, ext: ext},
		4: {paths: []string{"written.bin"}, size: M, btime: old, mtime: recent, ctime: recent, ext: ext},
		5: {paths: []string{"nobtime.bin"}, size: M, mtime: old, ctime: recent, ext: ext},
		6: {paths: []string{"changed.bin"}, size: M, btime: old, mtime: old, ctime: invStart, ext: ext},
	})
	s := Select(in)
	var moved []string
	for _, c := range s.Move {
		moved = append(moved, c.rel())
	}
	// Oldest age first, though chmod.bin has the older ctime and mtime.
	if !reflect.DeepEqual(moved, []string{"mv.bin", "chmod.bin"}) {
		t.Errorf("move %v", moved)
	}
	if n := s.SkippedTally(SkipYoung).Files; n != 3 {
		t.Errorf("young %d", n)
	}
	if n := s.SkippedTally(SkipChanged).Files; n != 1 {
		t.Errorf("changed %d", n)
	}
	if s.FutureAge != 0 {
		t.Errorf("future %d", s.FutureAge)
	}
}
