package runlog

import (
	"os"
	"path/filepath"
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
	b := Run{Kind: KindEmergency, Pool: "tank", Started: now.Add(2 * time.Hour), Ended: now.Add(3 * time.Hour), Result: ResultFailed, Errors: 2}
	for _, r := range []Run{a, b} {
		if err := Append(dir, r, r.Ended); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := Load(dir)
	if err != nil || len(runs) != 2 || !runs[0].Started.Equal(a.Started) || runs[0].Files != 3 || runs[1].Pool != "tank" || runs[1].Errors != 2 {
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
		code, files, errors int
		stopped             bool
		want                string
	}{
		{0, 5, 0, false, ResultOK},
		{0, 0, 0, false, ResultOK},
		{0, 5, 0, true, ResultStopped},
		{1, 5, 1, false, ResultPartial},
		{0, 5, 1, false, ResultPartial},
		{1, 0, 0, false, ResultFailed},
		{1, 0, 1, true, ResultFailed},
	} {
		if got := ResultOf(c.code, c.files, c.errors, c.stopped); got != c.want {
			t.Errorf("ResultOf(%d, %d, %d, %v) = %s, want %s", c.code, c.files, c.errors, c.stopped, got, c.want)
		}
	}
}

func TestSince(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)
	runs := []Run{{Started: now.Add(-48 * time.Hour)}, {Started: now.Add(-24 * time.Hour)}, {Started: now}}
	if got := Since(runs, now.Add(-24*time.Hour)); len(got) != 2 {
		t.Errorf("since: %+v", got)
	}
}
