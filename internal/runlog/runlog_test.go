package runlog

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAppendLoad(t *testing.T) {
	dir := t.TempDir()
	if runs, err := Load(dir); err != nil || runs != nil {
		t.Fatalf("missing file: %v %v", runs, err)
	}
	now := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)
	a := Run{Kind: KindNight, Started: now, Ended: now.Add(time.Hour), Result: ResultOK, Files: 3, Bytes: 4096, Skipped: 1}
	b := Run{Kind: KindEmergency, Pools: []string{"tank"}, Started: now.Add(2 * time.Hour), Ended: now.Add(3 * time.Hour), Result: ResultFailed, Errors: 2}
	for _, r := range []Run{a, b} {
		if err := Append(dir, r, r.Ended); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := Load(dir)
	if err != nil || len(runs) != 2 || !runs[0].Started.Equal(a.Started) || runs[0].Files != 3 || runs[1].Pools[0] != "tank" || runs[1].Errors != 2 {
		t.Fatalf("runs %+v, err %v", runs, err)
	}
	if st, err := os.Stat(Path(dir)); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("mode: %v %v", st.Mode(), err)
	}
	if d := runs[0].Duration(); d != time.Hour {
		t.Errorf("duration %v", d)
	}
}

// Runs older than Keep and beyond MaxRuns are dropped.
func TestTrim(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)
	old := Run{Kind: KindNight, Started: now.Add(-Keep - time.Hour), Result: ResultOK}
	if err := Append(dir, old, old.Started); err != nil {
		t.Fatal(err)
	}
	for i := range MaxRuns + 5 {
		r := Run{Kind: KindManual, Started: now.Add(time.Duration(i) * time.Minute), Result: ResultOK, Files: i}
		if err := Append(dir, r, r.Started); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := Load(dir)
	if err != nil || len(runs) != MaxRuns {
		t.Fatalf("%d runs, err %v", len(runs), err)
	}
	if runs[0].Files != 5 || runs[len(runs)-1].Files != MaxRuns+4 {
		t.Errorf("kept %d..%d", runs[0].Files, runs[len(runs)-1].Files)
	}
	// Age alone.
	runs = trim([]Run{old, {Kind: KindNight, Started: now}}, now)
	if len(runs) != 1 || !runs[0].Started.Equal(now) {
		t.Errorf("age trim: %+v", runs)
	}
}

// A broken line (a torn write, an edit) is skipped, the others are read
// and the next Append drops it.
func TestCorruptLine(t *testing.T) {
	dir := t.TempDir()
	good := `{"kind":"night","started":"2026-12-14T02:00:00Z","ended":"2026-12-14T03:00:00Z","result":"ok","moved_files":1,"moved_bytes":10,"skipped":0,"errors":0}`
	text := "garbage\n" + good + "\n{\"kind\":\n{}\n" + `{"kind":"night"}` + "\n"
	if err := os.WriteFile(Path(dir), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	runs, err := Load(dir)
	if err != nil || len(runs) != 1 || runs[0].Files != 1 {
		t.Fatalf("runs %+v, err %v", runs, err)
	}
	now := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)
	if err := Append(dir, Run{Kind: KindManual, Started: now, Result: ResultOK}, now); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(Path(dir))
	if strings.Contains(string(b), "garbage") || strings.Count(string(b), "\n") != 2 {
		t.Errorf("after append:\n%s", b)
	}
}

// A symlink or another non-regular file is not read.
func TestNotRegular(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "other")
	os.WriteFile(target, []byte(`{"kind":"night","started":"2026-12-14T02:00:00Z"}`+"\n"), 0o600)
	if err := os.Symlink(target, Path(dir)); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil {
		t.Error("symlink read")
	}
	os.Remove(Path(dir))
	os.Mkdir(Path(dir), 0o700)
	if _, err := Load(dir); err == nil {
		t.Error("directory read")
	}
}

func TestResultOf(t *testing.T) {
	for _, c := range []struct {
		code, files   int
		signaled, cut bool
		want          string
	}{
		{0, 5, false, false, ResultOK},
		{0, 0, false, false, ResultOK},
		{0, 5, false, true, ResultStopped},
		{1, 5, false, false, ResultPartial},
		{1, 0, false, false, ResultFailed},
		{1, 0, false, true, ResultFailed},
		{1, 5, true, false, ResultStopped},
		{0, 0, true, false, ResultStopped},
	} {
		if got := ResultOf(c.code, c.files, c.signaled, c.cut); got != c.want {
			t.Errorf("ResultOf(%d, %d, %v, %v) = %s, want %s", c.code, c.files, c.signaled, c.cut, got, c.want)
		}
	}
}

// A line written before the fields of the hooks still loads.
func TestLoadOld(t *testing.T) {
	dir := t.TempDir()
	old := `{"kind":"emergency","pool":"tank","started":"2026-12-14T02:00:00Z","ended":"2026-12-14T03:00:00Z",` +
		`"result":"partial","moved_files":3,"moved_bytes":4096,"skipped":1,"errors":2}` + "\n"
	if err := os.WriteFile(Path(dir), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	runs, err := Load(dir)
	if err != nil || len(runs) != 1 || runs[0].Result != ResultPartial || runs[0].Files != 3 || runs[0].Errors != 2 {
		t.Fatalf("runs %+v, err %v", runs, err)
	}
}

func TestSince(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)
	runs := []Run{{Started: now.Add(-48 * time.Hour)}, {Started: now.Add(-24 * time.Hour)}, {Started: now}}
	if got := Since(runs, now.Add(-24*time.Hour)); len(got) != 2 {
		t.Errorf("since: %+v", got)
	}
}

// A run recorded before Placed existed loads without it; PlacedOf takes
// the newest run that has the dataset.
func TestPlacedOf(t *testing.T) {
	dir := t.TempDir()
	first := `{"kind":"night","started":"2026-12-13T02:00:00Z","ended":"2026-12-13T03:00:00Z","result":"ok",` +
		`"placed":[{"dataset":"tank/data","ssd_bytes":9,"hdd_bytes":9}]}`
	old := `{"kind":"night","started":"2026-12-14T02:00:00Z","ended":"2026-12-14T03:00:00Z","result":"ok"}`
	newer := `{"kind":"night","started":"2026-12-15T02:00:00Z","ended":"2026-12-15T03:00:00Z","result":"ok",` +
		`"placed":[{"dataset":"tank/data","ssd_bytes":5,"hdd_bytes":7}]}`
	last := `{"kind":"emergency","started":"2026-12-16T02:00:00Z","ended":"2026-12-16T03:00:00Z","result":"ok",` +
		`"placed":[{"dataset":"fast/vm","ssd_bytes":1,"hdd_bytes":2}]}`
	if err := os.WriteFile(Path(dir), []byte(first+"\n"+old+"\n"+newer+"\n"+last+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runs, err := Load(dir)
	if err != nil || len(runs) != 4 || runs[1].Placed != nil {
		t.Fatalf("runs %+v, err %v", runs, err)
	}
	p, r := PlacedOf(runs, "tank/data")
	if p == nil || *p != (Placed{Dataset: "tank/data", SSD: 5, HDD: 7}) || !r.Started.Equal(runs[2].Started) {
		t.Errorf("tank/data: %+v from %+v", p, r)
	}
	if p, r := PlacedOf(runs[1:2], "tank/data"); p != nil || r != nil {
		t.Errorf("old run: %+v %+v", p, r)
	}
}

// The problems round-trip; none recorded is nil, a broken file an error.
func TestProblems(t *testing.T) {
	dir := t.TempDir()
	if p, err := LoadProblems(dir); p != nil || err != nil {
		t.Errorf("none: %+v, %v", p, err)
	}
	want := Problems{Kind: KindDryRun, Started: time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC), Warnings: 2, Errors: 1,
		List: []Problem{{Level: "error", Message: "tank: cannot read", Err: "boom", Fixes: []string{"zfs get x", "zfs set x"}}}}
	if err := SaveProblems(dir, want); err != nil {
		t.Fatal(err)
	}
	p, err := LoadProblems(dir)
	if err != nil || p == nil || p.Kind != want.Kind || !p.Started.Equal(want.Started) || p.Warnings != 2 || p.Errors != 1 ||
		len(p.List) != 1 || !p.List[0].Equal(want.List[0]) || p.List[0].Text() != "tank: cannot read: boom" {
		t.Errorf("got %+v, err %v", p, err)
	}
	// A record with a single "fix" (before fixes became a list) loads.
	old := `{"kind":"night","started":"2026-12-17T02:00:00Z","warnings":1,"errors":0,` +
		`"problems":[{"level":"warn","message":"tank/x: open window","fix":"zfs-tierd recover"},{"level":"warn","message":"plain"}]}`
	if err := os.WriteFile(filepath.Join(dir, ProblemsFile), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err = LoadProblems(dir)
	if err != nil || len(p.List) != 2 || !slices.Equal(p.List[0].Fixes, []string{"zfs-tierd recover"}) || p.List[1].Fixes != nil {
		t.Errorf("old record: %+v, %v", p, err)
	}
	if err := os.WriteFile(filepath.Join(dir, ProblemsFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadProblems(dir); err == nil {
		t.Error("broken file: no error")
	}
}
