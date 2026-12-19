package mover

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// born sets the birth txg of an extent.
func born(e zfs.Extent, txg uint64) zfs.Extent { e.Birth = txg; return e }

// The decision table of the correction run: night start txg 100; blocks
// born after it are window blocks.
func TestWindowBlocks(t *testing.T) {
	const night = 100
	for _, tc := range []struct {
		name string
		ext  []zfs.Extent
		want []zfs.Extent
	}{
		{"new file, all window blocks back", []zfs.Extent{born(hdd(0, 3*M), 150)}, []zfs.Extent{born(hdd(0, 3*M), 150)}},
		{"new file written across windows, partly on the SSD",
			[]zfs.Extent{born(hdd(0, M), 150), born(ssd(M, M), 160), born(hdd(2*M, M), 170)},
			[]zfs.Extent{born(hdd(0, M), 150), born(hdd(2*M, M), 170)}},
		{"mostly on the SSD before the night: window blocks back",
			[]zfs.Extent{born(hdd(0, M), 50), born(ssd(M, 2*M), 50), born(hdd(3*M, M), 150)},
			[]zfs.Extent{born(hdd(3*M, M), 150)}},
		{"mostly on the HDDs before the night (big old file appended): nothing back",
			[]zfs.Extent{born(hdd(0, 50*M), 50), born(ssd(50*M, M), 50), born(hdd(51*M, M), 150)}, nil},
		{"tie: SSD wins", []zfs.Extent{born(hdd(0, M), 50), born(ssd(M, M), 50), born(hdd(2*M, M), 150)},
			[]zfs.Extent{born(hdd(2*M, M), 150)}},
		{"pre-night HDD blocks never come back", []zfs.Extent{born(hdd(0, M), 50), born(ssd(M, 3*M), 50)}, nil},
		{"window block on the SSD: nothing to do", []zfs.Extent{born(ssd(0, M), 150)}, nil},
	} {
		if got := windowBlocks(tc.ext, night, nil); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if got := windowBlocks([]zfs.Extent{born(hdd(0, M), 150)}, 0, nil); got != nil {
		t.Errorf("no night: %+v", got)
	}
	// A window block born before a snapshot taken during the night stays
	// with snapshot_shared: skip.
	sh := &Shared{SnapTxg: 160}
	if got := windowBlocks([]zfs.Extent{born(hdd(0, M), 150), born(hdd(M, M), 170)}, night, sh); !reflect.DeepEqual(got, []zfs.Extent{born(hdd(M, M), 170)}) {
		t.Errorf("snapshot: %+v", got)
	}
}

func TestCorrectRanges(t *testing.T) {
	ext := []zfs.Extent{born(hdd(0, M), 10), born(ssd(M, M), 50), born(hdd(2*M, M), 50), born(hdd(3*M, M), 150)}
	// Pinned: every HDD block, except those shared with a clone origin.
	got := correctRanges(ext, 4*M, true, 100, &Shared{CloneTxg: 20})
	if want := []zfs.Range{{Offset: 2 * M, Length: M}, {Offset: 3 * M, Length: M}}; !reflect.DeepEqual(got, want) {
		t.Errorf("pinned: %+v", got)
	}
	// Not pinned: the window block only (mostly SSD? 2M HDD vs 1M SSD
	// before the night: no, stays).
	if got := correctRanges(ext, 4*M, false, 100, nil); got != nil {
		t.Errorf("unpinned, mostly HDD: %+v", got)
	}
	// Clamped to the file, beyond the end dropped.
	got = correctRanges([]zfs.Extent{born(hdd(0, M), 150), born(hdd(2*M, M), 150)}, M/2, false, 100, nil)
	if want := []zfs.Range{{Offset: 0, Length: M / 2}}; !reflect.DeepEqual(got, want) {
		t.Errorf("clamped: %+v", got)
	}
}

func TestKeepReason(t *testing.T) {
	r := config.Rules{Pinned: []string{"db/**"}, MinAge: config.Duration(time.Hour), MaxSize: M}
	if got := keepReason(r, false, []string{"db/x.sqlite"}, &scan.File{Ctime: old}, now); got != SkipPinned {
		t.Errorf("pinned: %q", got)
	}
	if got := keepReason(r, false, []string{"a.bin"}, &scan.File{Ctime: now.Add(-time.Minute)}, now); got != SkipYoung {
		t.Errorf("young: %q", got)
	}
	// The size rules only keep the mover away: not a reason to pull
	// the file's old HDD blocks back.
	if got := keepReason(r, false, []string{"a.tmp"}, &scan.File{Ctime: old}, now); got != "" {
		t.Errorf("not pinned, not young: %q", got)
	}
}

// The correction run's young test counts from the age (scan.File.Age),
// not the ctime: a file renamed or chmod'ed since is not young, a copy
// or a written file is.
func TestKeepReasonAge(t *testing.T) {
	r := config.Rules{MinAge: config.Duration(time.Hour)}
	recent := now.Add(-time.Minute)
	for _, tc := range []struct {
		name string
		f    scan.File
		want Reason
	}{
		{"mv, chmod", scan.File{Btime: old, Mtime: old, Ctime: recent}, ""},
		{"cp -a", scan.File{Btime: recent, Mtime: old, Ctime: recent}, SkipYoung},
		{"written", scan.File{Btime: old, Mtime: recent, Ctime: recent}, SkipYoung},
		{"no btime", scan.File{Mtime: old, Ctime: recent}, SkipYoung},
		{"mtime in the future", scan.File{Btime: old, Mtime: now.Add(48 * time.Hour), Ctime: recent}, ""},
	} {
		if got := keepReason(r, false, []string{"a.bin"}, &tc.f, now); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// correctPlan writes the files into a new directory and returns a plan
// with one member for it (its Tree from a scan) and the inodes by name.
func correctPlan(t *testing.T, rules config.Rules, files map[string]int) (*Plan, map[string]uint64) {
	t.Helper()
	dir := t.TempDir()
	for n, size := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, n)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := scan.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	inos := map[string]uint64{}
	for _, f := range tree.Files() {
		inos[f.Paths[0]] = f.Ino
	}
	registerFS(t, "tank/d", dir)
	p := &Plan{Dataset: config.Dataset{Name: "tank/d", Rules: rules}, Pool: "tank", Mountpoint: dir,
		Members: oneMember(dir, tree), Special: map[uint64]bool{1: true}, Selection: Selection{Skipped: map[Reason]*Tally{}}}
	return p, inos
}

// The correction run looks at every file changed since the first window
// opened (also after the last one closed: written in a window and again
// afterwards) that the run did not move, files the rules
// skipped included (a name with a newline is no different); the planned
// corrections, changed ones read again; never moved, empty or
// unparseable files or members where rewrite has no effect.
func TestCorrectionCandidates(t *testing.T) {
	p, ino := correctPlan(t, config.Rules{Pinned: []string{"db/**"}},
		map[string]int{"db/live.sqlite": 3 * M, "db/still.sqlite": M, "x.tmp": M, "moved.bin": M, "empty": 0,
			"broken.bin": M, "a\nb": M, "late.bin": M})
	m := p.Members[0]
	m.Unparseable = map[uint64]bool{ino["broken.bin"]: true}
	f := m.Tree.Files()
	// Planned: live.sqlite (pinned, changed after the plan), still.sqlite
	// (pinned, unchanged).
	live := candidate(f[ino["db/live.sqlite"]], []zfs.Extent{hdd(0, M)})
	live.Why = SkipPinned
	live.SetTimes(live.Age(), live.Ctime().Add(-time.Hour))
	still := candidate(f[ino["db/still.sqlite"]], []zfs.Extent{hdd(0, M)})
	still.Why = SkipPinned
	p.Selection.Correct = []Candidate{live, still}

	env, _ := scriptEnv(&scriptRunner{})
	env.Now = time.Now
	moved := map[key]bool{{0, ino["moved.bin"]}: true}
	res := Result{failed: map[key]bool{}, skipped: map[key]string{}, corrected: map[key]bool{}}

	// Tonight's first window opened a moment ago, before the files were
	// written. Without the tolerance the ctime lies after it.
	ctimeTolerance = 0
	defer func() { ctimeTolerance = 10 * time.Second }()
	nr := &nightRun{Txg: 100, Since: time.Now().Add(-time.Minute), Moved: moved}

	type got struct {
		rel     string
		why     Reason
		recheck bool
	}
	list := func(cs []Candidate) []got {
		var out []got
		for _, c := range cs {
			out = append(out, got{c.rel(), c.Why, c.Recheck})
		}
		slices.SortFunc(out, func(a, b got) int { return strings.Compare(a.rel, b.rel) })
		return out
	}
	cs := env.correctionCandidates(p, nr, nil, &res)
	want := []got{
		{"a\nb", "", true},
		{"db/live.sqlite", SkipPinned, true},
		{"db/still.sqlite", SkipPinned, false},
		{"late.bin", "", true},
		{"x.tmp", "", true},
	}
	if g := list(cs); !reflect.DeepEqual(g, want) {
		t.Errorf("candidates\n got %+v\nwant %+v", g, want)
	}

	// The first window opened after the files were written: only the
	// planned corrections.
	later := &nightRun{Txg: 100, Since: time.Now().Add(time.Minute), Moved: moved}
	if g := list(env.correctionCandidates(p, later, nil, &res)); len(g) != 2 {
		t.Errorf("no file changed since the first window: %+v", g)
	}
	// No window: the planned corrections only, without a scan.
	if g := list(env.correctionCandidates(p, nil, nil, &res)); len(g) != 2 {
		t.Errorf("no window: %+v", g)
	}
	// A member where rewrite has no effect: nothing.
	if g := env.correctionCandidates(p, nr, map[int]bool{0: true}, &res); len(g) != 0 {
		t.Errorf("no-effect member: %+v", g)
	}
}

// End to end without any batch: a pinned file written all the time
// (changed since the plan) gets every HDD range back, without -P; other
// files changed since the night started get their window blocks back by
// the rest of the file (big.tmp mostly on the SSD before the night: its
// appended block comes back; old.log mostly on the HDDs: nothing; new.bin
// born tonight: all); an unchanged pinned file keeps its planned ranges
// and -P. The files that only tonight shows come first.
func TestCorrectRecheck(t *testing.T) {
	p, ino := correctPlan(t, config.Rules{Pinned: []string{"db/**"}},
		map[string]int{"db/live.sqlite": 3 * M, "db/still.sqlite": M, "big.tmp": 4 * M, "old.log": 3 * M, "new.bin": 3 * M})
	m := p.Members[0]
	f := m.Tree.Files()
	live := candidate(f[ino["db/live.sqlite"]], []zfs.Extent{hdd(0, M)})
	live.Why, live.Recheck = SkipPinned, true
	still := candidate(f[ino["db/still.sqlite"]], []zfs.Extent{hdd(0, M)})
	still.Why = SkipPinned
	p.Selection.Correct = []Candidate{live, still}

	// zdb now; the night started after txg 100.
	var blocks []fakeBlock
	blk := func(name string, off, vdev int, birth uint64) {
		blocks = append(blocks, fakeBlock{"tank/d", ino[name], uint64(off) << 20, vdev, M, birth})
	}
	blk("db/live.sqlite", 0, 0, 50)
	blk("db/live.sqlite", 1, 1, 50)
	blk("db/live.sqlite", 2, 0, 150)
	blk("big.tmp", 0, 0, 50)
	blk("big.tmp", 1, 1, 50)
	blk("big.tmp", 2, 1, 50)
	blk("big.tmp", 3, 0, 150)
	blk("old.log", 0, 0, 50)
	blk("old.log", 1, 0, 50)
	blk("old.log", 2, 0, 150)
	blk("new.bin", 0, 0, 150)
	blk("new.bin", 1, 0, 150)
	blk("new.bin", 2, 0, 160)
	r := &scriptRunner{zdb: func() string { return bbbbbOut(blocks...) }}
	env, logs := scriptEnv(r)
	env.Now = time.Now
	opt := scriptOpt(64 << 20)
	healthCalls := 0
	opt.Health = func(context.Context) error { healthCalls++; return nil }
	// The night started before the files were written: the unpinned
	// files are found by their ctime.
	nr := &nightRun{Txg: 100, Since: time.Now().Add(-time.Minute), Moved: map[key]bool{}}
	res := newResult()
	finished, err := env.correct(context.Background(), p, opt, nr, nil, &res)
	if err != nil || !finished {
		t.Fatal(finished, err)
	}
	rw := r.cmds("zfs rewrite")
	dir := p.Mountpoint
	want := []string{
		"zfs rewrite -o 0 -l 3145728 " + filepath.Join(dir, "new.bin"),
		"zfs rewrite -o 3145728 -l 1048576 " + filepath.Join(dir, "big.tmp"),
		"zfs rewrite -o 0 -l 1048576 " + filepath.Join(dir, "db/live.sqlite"),
		"zfs rewrite -o 2097152 -l 1048576 " + filepath.Join(dir, "db/live.sqlite"),
		"zfs rewrite -P -o 0 -l 1048576 " + filepath.Join(dir, "db/still.sqlite"),
	}
	slices.Sort(rw[:2])
	if !slices.Equal(rw, want) {
		t.Errorf("rewrites:\n%s\nlog:\n%s", strings.Join(rw, "\n"), logs)
	}
	if z := r.cmds("zdb"); len(z) != 1 || z[0] != "zdb -bbbbb -L tank" {
		t.Errorf("zdb %q", z)
	}
	if res.Corrected.Files != 4 || res.Corrected.Bytes != 7*M || healthCalls != 1 {
		t.Errorf("corrected %+v health %d", res.Corrected, healthCalls)
	}

	// Budget used up: nothing rewritten, a warning, not finished.
	correctBudget = -time.Second
	defer func() { correctBudget = 30 * time.Minute }()
	r.calls = nil
	logs.Reset()
	res = newResult()
	finished, err = env.correct(context.Background(), p, opt, nr, nil, &res)
	if err != nil || finished {
		t.Fatal(finished, err)
	}
	if len(r.cmds("zfs rewrite")) != 0 || !strings.Contains(logs.String(), "correction run hit its time budget") ||
		!strings.Contains(logs.String(), "files_left=4") {
		t.Errorf("budget: rewrites %q\n%s", r.cmds("zfs rewrite"), logs)
	}

	// A health stop after the zdb calls ends the correction run.
	correctBudget = 30 * time.Minute
	r.calls = nil
	opt.Health = func(context.Context) error { return &PoolStopError{Pool: "tank", Reason: "slow command"} }
	if _, err := env.correct(context.Background(), p, opt, nr, nil, &res); err == nil || len(r.cmds("zfs rewrite")) != 0 {
		t.Errorf("health stop: %v, rewrites %q", err, r.cmds("zfs rewrite"))
	}
}

// A changed pinned file with HDD blocks and an open pinned one are
// planned corrections now (read again, resp. corrected while open).
func TestSelectCorrectChangedAndOpen(t *testing.T) {
	files := map[uint64]fileSpec{
		1: {paths: []string{"db/live.sqlite"}, size: 2 * M, ctime: now, ext: []zfs.Extent{hdd(0, M), ssd(M, M)}},
		2: {paths: []string{"db/open.sqlite"}, size: M, ext: []zfs.Extent{hdd(0, M)}},
		3: {paths: []string{"x.tmp"}, size: M, ext: []zfs.Extent{hdd(0, M)}},
	}
	s := Select(input(config.Rules{Pinned: []string{"db/**"}}, map[uint64]bool{2: true}, files))
	var got []string
	for _, c := range s.Correct {
		got = append(got, c.rel()+map[bool]string{true: " recheck", false: ""}[c.Recheck])
	}
	if want := []string{"db/live.sqlite recheck", "db/open.sqlite"}; !slices.Equal(got, want) {
		t.Errorf("corrections %q", got)
	}
}

// deadlineRewriter records the time each request had and its ranges;
// every file is rewritten.
type deadlineRewriter struct {
	left []time.Duration
	jobs []int
}

func (d *deadlineRewriter) Run(ctx context.Context, req rewrite.Request) ([]rewrite.Outcome, error) {
	dl, _ := ctx.Deadline()
	d.left = append(d.left, time.Until(dl))
	d.jobs = append(d.jobs, len(req.Files))
	out := make([]rewrite.Outcome, len(req.Files))
	for i := range out {
		out[i] = rewrite.Outcome{I: i, Done: true}
	}
	return out, nil
}

// A big pinned file is corrected in chunks with time for its size, like
// move --to ssd: one 10-minute call would be killed every night and
// end the correction run.
func TestPinnedCorrectionScalesTimeout(t *testing.T) {
	dir := t.TempDir()
	const size = 1 << 30
	f, err := os.Create(filepath.Join(dir, "big.img"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	f.Close()
	tree, err := scan.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	var c Candidate
	for _, f := range tree.Files() {
		c = candidate(f, []zfs.Extent{hdd(0, size)})
	}
	c.Why = SkipPinned
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank", Mountpoint: dir, Members: oneMember(dir, tree),
		Selection: Selection{Correct: []Candidate{c}}}
	rw := &deadlineRewriter{}
	env := NewEnv(&zfs.Client{R: zfstest.Plain(okRunner{})}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	env.Rewriter = rw
	ratio := 1.0
	opt := Options{Batch: config.Batch{MaxBytes: 64 << 20, MaxSeconds: 60, MaxOpenRatio: &ratio}, Deadline: time.Now().Add(time.Hour)}
	res, err := env.Move(context.Background(), p, opt)
	if err != nil {
		t.Fatal(err)
	}
	want := correctTimeout + size/correctRate*time.Second
	if len(rw.left) != 1 || rw.left[0] < want-time.Minute || rw.left[0] > want || rw.jobs[0] != size/maxChunk {
		t.Errorf("calls: time %v (want %v), jobs %v", rw.left, want, rw.jobs)
	}
	if res.Corrected.Bytes != size {
		t.Errorf("corrected %+v", res.Corrected)
	}
}

// More than MaxRanges window blocks: the correction stays by ranges, so
// pre-night HDD blocks and blocks shared with a snapshot never go to the
// SSD (a whole-file rewrite would put them there).
func TestRecheckManyRanges(t *testing.T) {
	const night = 100
	var ext []zfs.Extent
	var want []zfs.Range
	for i := uint64(0); i < 3*(MaxRanges+1); i++ {
		switch i % 3 {
		case 0: // window block: back to the SSD
			ext = append(ext, born(hdd(i*M, M), 150))
			want = append(want, zfs.Range{Offset: i * M, Length: M})
		case 1: // on the SSD before the night
			ext = append(ext, born(ssd(i*M, M), 50))
		case 2: // shared with a snapshot taken during the night
			ext = append(ext, born(hdd(i*M, M), 120))
		}
	}
	size := int64(len(ext)) * M
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Members: []*Member{{Name: "tank/d", Shared: &Shared{SnapTxg: 130}}}}
	todo := []Candidate{{Ino: 7, Size: size, Recheck: true}}
	byMember := map[int][]*Candidate{0: {&todo[0]}}
	now := map[int]map[uint64]zfs.FileMap{0: {7: {Extents: ext}}}
	env := NewEnv(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	out, ok := env.recheck(p, &nightRun{Txg: night}, todo, byMember, now)
	if !ok || len(out) != 1 {
		t.Fatalf("ok %v out %+v", ok, out)
	}
	if c := out[0]; c.Whole() || !reflect.DeepEqual(c.Ranges, want) || c.Bytes != uint64(len(want))*M {
		t.Errorf("ranges %d bytes %d whole %v", len(c.Ranges), c.Bytes, c.Whole())
	}
}
