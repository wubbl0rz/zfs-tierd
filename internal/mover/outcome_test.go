package mover

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// ssbValues holds special_small_blocks per dataset as the fake runners
// answer it ("1048576\tlocal" if unset): opening a window sets it to 0
// (local), restoring sets it back, like ZFS. Tests set it to simulate a
// user's zfs set.
var ssbValues sync.Map

// windowJournals holds the journal (zfs-tierd:window) of the datasets a
// test registered with trackWindow; the others never show one.
var windowJournals sync.Map

// trackWindow makes the fake runners keep the journal of ds: set by
// opening, removed by zfs inherit.
func trackWindow(t *testing.T, ds string) {
	windowJournals.Store(ds, "")
	t.Cleanup(func() { windowJournals.Delete(ds); ssbValues.Delete(ds) })
}

// windowAnswer answers the window commands of the fake runners: the
// journal and special_small_blocks; ok is false for other commands.
func windowAnswer(cmd string) (out []byte, ok bool) {
	f := strings.Fields(cmd)
	ds := f[len(f)-1]
	_, tracked := windowJournals.Load(ds)
	switch {
	case strings.HasPrefix(cmd, "zfs set zfs-tierd:window="):
		ssbValues.Store(ds, "0\tlocal")
		if tracked {
			windowJournals.Store(ds, strings.TrimPrefix(f[2], "zfs-tierd:window="))
		}
	case tracked && cmd == "zfs inherit zfs-tierd:window "+ds:
		windowJournals.Store(ds, "")
	case tracked && strings.Contains(cmd, "-o value,source zfs-tierd:window"):
		if v, _ := windowJournals.Load(ds); v != "" {
			return []byte(v.(string) + "\tlocal\n"), true
		}
		return []byte("-\t-\n"), true
	case strings.HasPrefix(cmd, "zfs set special_small_blocks="):
		v, _, _ := strings.Cut(strings.TrimPrefix(f[2], "special_small_blocks="), " ")
		ssbValues.Store(ds, v+"\tlocal")
	case strings.HasPrefix(cmd, objsetCmd("")):
		return []byte(objsetOut(ds)), true
	case cmd == "zpool get -Hp -o value guid "+ds:
		return []byte("4242\n"), true
	case strings.Contains(cmd, "-o value,source zfs-tierd:window"):
		return []byte("-\t-\n"), true
	case strings.Contains(cmd, "-o value,source special_small_blocks"):
		v, ok := ssbValues.Load(ds)
		if !ok {
			v = "1048576\tlocal"
		}
		return []byte(v.(string) + "\n"), true
	}
	return nil, false
}

// okRunner answers the window commands; zfs rewrite fails for bad.bin.
type okRunner struct{}

func (okRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	if strings.HasPrefix(cmd, "zfs rewrite") && strings.Contains(cmd, "bad.bin") {
		return nil, &zfs.CmdError{Cmd: cmd, Err: errors.New("exit status 1")}
	}
	if out, ok := windowAnswer(cmd); ok {
		return out, nil
	}
	return nil, nil
}

func (okRunner) Stream(context.Context, func(io.Reader) error, string, ...string) error {
	return errors.New("not used")
}

func TestMoveRecordsOutcomes(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a.bin", "b.bin", "bad.bin", "chg.bin", "pin.bin"} {
		if err := os.WriteFile(filepath.Join(dir, n), make([]byte, 4096), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := scan.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*scan.File{}
	for _, f := range tree.Files() {
		byName[f.Paths[0]] = f
	}
	whole := func(n string) Candidate {
		c := candidate(byName[n], nil)
		c.Bytes = uint64(c.Size)
		return c
	}
	b := candidate(byName["b.bin"], []zfs.Extent{ssd(0, 1024)})
	chg := whole("chg.bin")
	chg.SetTimes(chg.Mtime(), chg.Ctime().Add(-time.Hour))          // changed since the plan
	bad := candidate(byName["bad.bin"], []zfs.Extent{ssd(0, 2048)}) // own rewrite call
	pin := candidate(byName["pin.bin"], []zfs.Extent{hdd(0, 4096)})
	pin.Why = SkipPinned
	skipped := FileOutcome{Rel: "x.tmp", Size: 10, SSD: 10, Action: ActSkip, Reason: "small"}

	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank", Mountpoint: dir, Members: oneMember(dir, tree),
		Selection: Selection{
			Move:         []Candidate{whole("a.bin"), b, bad, chg},
			Correct:      []Candidate{pin},
			SkippedFiles: []FileOutcome{skipped},
		}}

	for _, record := range []bool{true, false} {
		env := NewEnv(&zfs.Client{R: zfstest.Plain(okRunner{})}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		env.RecordFiles = record
		// Windows an hour ahead: the test files' ctimes are not in them,
		// so the correction run only does the planned correction.
		env.Now = func() time.Time { return time.Now().Add(time.Hour) }
		env.Sleep = func(context.Context, time.Duration) error { return nil }
		ratio := 0.5
		var progress []Progress
		opt := Options{Batch: config.Batch{MaxBytes: 64 << 20, MaxSeconds: 60, MaxOpenRatio: &ratio},
			Deadline: time.Now().Add(2 * time.Hour), Progress: func(pr Progress) { progress = append(progress, pr) }}

		res, err := env.Move(context.Background(), p, opt)
		if err != nil {
			t.Fatal(err)
		}
		if res.MoveFailed.Files != 1 || res.MoveFailed.Bytes != 2048 || res.SkippedChanged != 1 {
			t.Errorf("failed %+v changed %d", res.MoveFailed, res.SkippedChanged)
		}
		if len(progress) == 0 || progress[len(progress)-1].Done != res.Moved.Bytes ||
			progress[0].Total != 4096+1024+2048+4096 || progress[len(progress)-1].Windows != len(res.Windows) {
			t.Errorf("progress %+v, moved %+v", progress, res.Moved)
		}
		if !record {
			if res.Files != nil {
				t.Errorf("files recorded without RecordFiles: %+v", res.Files)
			}
			continue
		}
		want := []FileOutcome{
			{Rel: "a.bin", Size: 4096, SSD: 4096, Action: ActMoved},
			{Rel: "b.bin", Size: 4096, SSD: 1024, Action: ActMoved, Reason: WhyPartial},
			{Rel: "bad.bin", Size: 4096, SSD: 2048, Action: ActFailed},
			{Rel: "chg.bin", Size: 4096, SSD: 4096, Action: ActSkip, Reason: "changed"},
			{Rel: "pin.bin", Size: 4096, Action: ActCorrected, Reason: "pinned", key: pin.key()},
			skipped,
		}
		if !reflect.DeepEqual(res.Files, want) {
			t.Errorf("files\n got %+v\nwant %+v", res.Files, want)
		}
	}
}

func TestMarkPrecedence(t *testing.T) {
	r := Result{idx: map[key]int{{ino: 1}: 0}, Files: []FileOutcome{{Action: ActSkip, Reason: WhyStopped}}}
	r.mark(key{ino: 1}, ActMoved, "")
	if r.Files[0].Action != ActMoved {
		t.Fatalf("%+v", r.Files[0])
	}
	r.mark(key{ino: 1}, ActSkip, "changed") // a later range found the file changed
	r.mark(key{ino: 1}, ActMoved, "")
	if r.Files[0].Action != ActSkip || r.Files[0].Reason != "changed" {
		t.Fatalf("skip hidden: %+v", r.Files[0])
	}
	r.mark(key{ino: 1}, ActFailed, "")
	r.mark(key{ino: 1}, ActSkip, "open")
	if r.Files[0].Action != ActFailed {
		t.Fatalf("failure not sticky: %+v", r.Files[0])
	}
}

func TestSelectRecordsSkips(t *testing.T) {
	rules := config.Rules{Pinned: []string{"keep/**", "*.tmp"}}
	in := input(rules, nil, map[uint64]fileSpec{
		1: {paths: []string{"z.tmp"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		2: {paths: []string{"keep/q.bin"}, size: 2 * M, ext: []zfs.Extent{hdd(0, M), ssd(M, M)}},
		3: {paths: []string{"a.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
	})
	if s := Select(in); s.SkippedFiles != nil {
		t.Fatalf("recorded without Record: %+v", s.SkippedFiles)
	}
	in.Record = true
	s := Select(in)
	want := []FileOutcome{
		{Rel: "keep/q.bin", Size: 2 * M, SSD: M, Action: ActSkip, Reason: "pinned", key: key{ino: 2}},
		{Rel: "z.tmp", Size: M, SSD: M, Action: ActSkip, Reason: "pinned", key: key{ino: 1}},
	}
	if !reflect.DeepEqual(s.SkippedFiles, want) {
		t.Fatalf("got %+v", s.SkippedFiles)
	}
	if s.SkippedCount() != 2 {
		t.Errorf("count %d", s.SkippedCount())
	}
	p := &Plan{Selection: s}
	got := p.Outcomes()
	if len(got) != 4 || got[0].Action != ActMove || got[1].Action != ActToSSD || got[1].Reason != "pinned" {
		t.Fatalf("outcomes %+v", got)
	}
}

// probeOpen is an OpenProbe that finds the files of names open for
// writing.
func probeOpen(names ...string) OpenProbe {
	return func(p *Plan, want map[key]bool) (map[key]bool, error) {
		open := map[key]bool{}
		for k := range want {
			for _, n := range names {
				if i, ok := p.Members[k.m].Tree.Index(k.ino); ok && p.Members[k.m].Tree.Path(i) == n {
					open[k] = true
				}
			}
		}
		return open, nil
	}
}

// A file the plan skipped but that was written during a window is
// corrected: it is listed once (corrected) and not counted as skipped.
// A file open for writing is corrected too, without -P. Empty files are
// not corrected. A planned move whose ranges are skipped in two batches
// counts once, and its later correction replaces the skip. The
// correction rewrites the ranges zdb shows on the HDDs.
func TestMoveMergesSkipsAndCorrections(t *testing.T) {
	dir := t.TempDir()
	for n, size := range map[string]int{"a.bin": 4096, "x.tmp": 4096, "open.bin": 4096, "empty.tmp": 0, "chg.bin": 2 * M} {
		if err := os.WriteFile(filepath.Join(dir, n), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := scan.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*scan.File{}
	for _, f := range tree.Files() {
		byName[f.Paths[0]] = f
	}
	a := candidate(byName["a.bin"], nil)
	a.Bytes = 4096
	chg := candidate(byName["chg.bin"], []zfs.Extent{ssd(0, M), ssd(M, M)})
	chg.SetTimes(chg.Mtime(), chg.Ctime().Add(-time.Hour)) // changed since the plan
	sel := Selection{Move: []Candidate{a, chg}, Skipped: map[Reason]*Tally{}}
	sel.skip(SkipSmall, 4096, byName["x.tmp"], &Input{Record: true})
	sel.skip(SkipOpen, 4096, byName["open.bin"], &Input{Record: true})
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank", Mountpoint: dir, Members: oneMember(dir, tree), Selection: sel}

	registerFS(t, "tank/d", dir)
	r := &scriptRunner{zdb: zdbAll(0)} // one 1M block on the HDD per object
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	env.RecordFiles = true
	env.OpenProbe = probeOpen("open.bin")
	env.Sleep = func(context.Context, time.Duration) error { return nil }
	ratio := 0.5
	opt := Options{Batch: config.Batch{MaxBytes: M, MaxSeconds: 60, MaxOpenRatio: &ratio}, Deadline: time.Now().Add(time.Hour),
		Flags: rewrite.Flags{Physical: true}}
	res, err := env.Move(context.Background(), p, opt)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Windows) == 0 {
		t.Fatal("no window opened")
	}
	// chg.bin: skipped by the run (changed), then corrected, as it
	// changed after the first window opened.
	if res.Corrected.Files != 3 || res.SkippedOpen != 0 || res.SkippedChanged != 1 || res.Skipped != 0 {
		t.Errorf("corrected %d, open %d, changed %d, skipped %d (want 3, 0, 1, 0)",
			res.Corrected.Files, res.SkippedOpen, res.SkippedChanged, res.Skipped)
	}
	if res.Corrected.Bytes != M+4096+4096 {
		t.Errorf("corrected bytes %d", res.Corrected.Bytes)
	}
	for i := range res.Files {
		res.Files[i].key = key{}
	}
	want := []FileOutcome{
		{Rel: "a.bin", Size: 4096, SSD: 4096, Action: ActMoved},
		{Rel: "chg.bin", Size: 2 * M, Action: ActCorrected, Reason: WhyWindow},
		{Rel: "open.bin", Size: 4096, Action: ActCorrected, Reason: WhyWindow},
		{Rel: "x.tmp", Size: 4096, Action: ActCorrected, Reason: WhyWindow},
	}
	sort.Slice(res.Files[1:], func(i, j int) bool { return res.Files[1+i].Rel < res.Files[1+j].Rel })
	if !reflect.DeepEqual(res.Files, want) {
		t.Errorf("files\n got %+v\nwant %+v", res.Files, want)
	}
	// One inventory run for the correction (a.bin has no OnSSD bytes:
	// no no-effect check); the corrections run without -P (changed files),
	// each on its HDD range.
	if z := r.cmds("zdb"); len(z) != 1 {
		t.Errorf("zdb calls %q", z)
	}
	var corr []string
	for _, c := range r.cmds("zfs rewrite") {
		if !strings.Contains(c, "a.bin") {
			corr = append(corr, c)
		}
	}
	sort.Strings(corr)
	wantRw := []string{
		"zfs rewrite -o 0 -l 1048576 " + filepath.Join(dir, "chg.bin"),
		"zfs rewrite -o 0 -l 4096 " + filepath.Join(dir, "open.bin"),
		"zfs rewrite -o 0 -l 4096 " + filepath.Join(dir, "x.tmp"),
	}
	if !reflect.DeepEqual(corr, wantRw) {
		t.Errorf("corrections:\n%s", strings.Join(corr, "\n"))
	}
}

// A user changing special_small_blocks while a window is open keeps the
// new value: closing only removes the journal and warns; the next window
// journals and restores the new value.
func TestCloseWindowKeepsUserChange(t *testing.T) {
	const ds = "tank/kept"
	dir := t.TempDir()
	for _, n := range []string{"a.bin", "b.bin"} {
		if err := os.WriteFile(filepath.Join(dir, n), make([]byte, 4096), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := scan.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	var move []Candidate
	for _, f := range tree.Files() {
		c := candidate(f, nil)
		c.Bytes = uint64(c.Size)
		move = append(move, c)
	}
	p := &Plan{Dataset: config.Dataset{Name: ds}, Pool: "tank", Mountpoint: dir, Members: oneMember(dir, tree),
		Selection: Selection{Move: move}}
	defer ssbValues.Delete(ds)
	first := true
	r := &scriptRunner{rewrite: func([]string) error {
		if first {
			first = false
			ssbValues.Store(ds, "131072\tlocal") // zfs set special_small_blocks=128K by hand
		}
		return nil
	}}
	var logs bytes.Buffer
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(&logs, nil)))
	env.Now = func() time.Time { return time.Now().Add(time.Hour) }
	env.Sleep = func(context.Context, time.Duration) error { return nil }
	ratio := 1.0
	// 4 KiB batches: one file per window.
	opt := Options{Batch: config.Batch{MaxBytes: 4096, MaxSeconds: 60, MaxOpenRatio: &ratio}, Deadline: time.Now().Add(2 * time.Hour)}
	if _, err := env.Move(context.Background(), p, opt); err != nil {
		t.Fatal(err)
	}
	sets := r.cmds("zfs set")
	want := []string{
		"zfs set zfs-tierd:window=1048576,local special_small_blocks=0 " + ds,
		"zfs set zfs-tierd:window=131072,local special_small_blocks=0 " + ds,
		"zfs set special_small_blocks=131072 " + ds,
	}
	if !reflect.DeepEqual(sets, want) {
		t.Errorf("zfs set calls:\n%s", strings.Join(sets, "\n"))
	}
	if n := len(r.cmds("zfs inherit zfs-tierd:window " + ds)); n != 2 {
		t.Errorf("journal removed %d times", n)
	}
	if !strings.Contains(logs.String(), `level=WARN msg="`+zfs.KeptMsg+`" dataset=`+ds+` special_small_blocks=131072 source=local journal=1048576,local`) {
		t.Errorf("no warning:\n%s", logs.String())
	}
}

// Only the journal removal fails at close: the run aborts with an
// error that is ErrCloseWindow and still says zfs.ErrJournalNotRemoved,
// so run-once can name it.
func TestCloseWindowJournalOnly(t *testing.T) {
	const ds = "tank/jo"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.bin"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	tree, err := scan.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	var move []Candidate
	for _, f := range tree.Files() {
		c := candidate(f, nil)
		c.Bytes = uint64(c.Size)
		move = append(move, c)
	}
	p := &Plan{Dataset: config.Dataset{Name: ds}, Pool: "tank", Mountpoint: dir, Members: oneMember(dir, tree),
		Selection: Selection{Move: move}}
	r := &scriptRunner{fail: func(cmd string) error {
		if strings.HasPrefix(cmd, "zfs inherit zfs-tierd:window") {
			return errors.New("exit 1")
		}
		return nil
	}}
	var logs bytes.Buffer
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(&logs, nil)))
	env.Sleep = func(context.Context, time.Duration) error { return nil }
	ratio := 1.0
	opt := Options{Batch: config.Batch{MaxBytes: 4096, MaxSeconds: 60, MaxOpenRatio: &ratio}, Deadline: time.Now().Add(2 * time.Hour)}
	_, err = env.Move(context.Background(), p, opt)
	if !errors.Is(err, ErrCloseWindow) || !errors.Is(err, zfs.ErrJournalNotRemoved) {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(logs.String(), "window closed, but its journal could not be removed") {
		t.Errorf("log:\n%s", logs.String())
	}
}

// A failed correction is a failure only: not in the corrected files and
// bytes, still skipped, listed once as failed.
func TestFailedCorrectionNotCounted(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"bad.bin", "pin.bin"} {
		if err := os.WriteFile(filepath.Join(dir, n), make([]byte, 4096), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := scan.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	var cs []Candidate
	var skipped []FileOutcome
	sel := Selection{Skipped: map[Reason]*Tally{SkipPinned: {Files: 2, Bytes: 2048}}, skippedKeys: map[key]Reason{}}
	for _, f := range tree.Files() {
		c := candidate(f, []zfs.Extent{hdd(0, 4096)})
		c.Why = SkipPinned
		cs = append(cs, c)
		sel.skippedKeys[c.key()] = SkipPinned
		skipped = append(skipped, FileOutcome{Rel: f.Paths[0], Size: 4096, SSD: 1024, Action: ActSkip, Reason: "pinned", key: c.key()})
	}
	sel.Correct, sel.SkippedFiles = cs, skipped
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank", Mountpoint: dir, Members: oneMember(dir, tree), Selection: sel}
	env := NewEnv(&zfs.Client{R: zfstest.Plain(okRunner{})}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	env.RecordFiles = true
	env.Sleep = func(context.Context, time.Duration) error { return nil }
	ratio := 1.0
	opt := Options{Batch: config.Batch{MaxBytes: 64 << 20, MaxSeconds: 60, MaxOpenRatio: &ratio}, Deadline: time.Now().Add(time.Hour)}
	res, err := env.Move(context.Background(), p, opt)
	if err != nil {
		t.Fatal(err)
	}
	if res.Corrected != (Tally{Files: 1, Bytes: 4096}) || res.CorrectFailed != 1 || res.Skipped != 1 {
		t.Errorf("corrected %+v failed %d skipped %d", res.Corrected, res.CorrectFailed, res.Skipped)
	}
	// A skipped file corrected in the end is no skip.
	if want := map[string]int{"pinned": 1}; !maps.Equal(res.SkippedBy, want) {
		t.Errorf("skipped by %v, want %v", res.SkippedBy, want)
	}
	n := 0
	for _, o := range res.Files {
		if o.Rel == "bad.bin" {
			n++
			if o.Action != ActFailed {
				t.Errorf("bad.bin: %+v", o)
			}
		}
	}
	if n != 1 {
		t.Errorf("bad.bin listed %d times: %+v", n, res.Files)
	}
}

// TestActionWord: files back to the SSD read "to ssd" in the tables of a
// dry run and of a run alike.
func TestActionWord(t *testing.T) {
	for a, want := range map[Action]string{
		ActMove: "move", ActMoved: "moved", ActSkip: "skip", ActFailed: "failed",
		ActToSSD: "to ssd", ActCorrected: "to ssd",
	} {
		if got := a.Word(); got != want {
			t.Errorf("%s.Word() = %q, want %q", a, got, want)
		}
	}
}
