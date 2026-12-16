package main

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

const mib = 1 << 20

var testCfg = &config.Config{Datasets: []config.Dataset{{Name: "tiertest/data"}, {Name: "tiertest/enc"}}}

func TestReportDryRun(t *testing.T) {
	var buf bytes.Buffer
	r := newReport(ui.New(&buf, &buf, false, false, false), testCfg, false)
	r.add(dsRow{Name: "tiertest/data", Status: "ready", Numbers: true, Files: 3, Bytes: 1536 * mib, Skipped: 2, Filesystems: 3})
	r.add(dsRow{Name: "tiertest/enc", Status: "locked"})
	r.finish(0)
	want := "" +
		"DATASET        FILES       SIZE  CORRECT  SKIPPED  FILESYSTEMS  STATUS\n" +
		"tiertest/data      3    1.5 GiB        -        2            3  ready\n" +
		"tiertest/enc       -          -        -        -            -  locked\n" +
		"\n" +
		"would move 3 files, 1.5 GiB\n"
	if buf.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", buf.String(), want)
	}
}

// Files kept in the metadata are skips like any other, with a line that
// says why: a dataset of tiny files must not look overlooked.
func TestReportMetadata(t *testing.T) {
	var buf bytes.Buffer
	r := newReport(ui.New(&buf, &buf, false, false, false), testCfg, false)
	r.add(dsRow{Name: "tiertest/data", Status: "ok", Numbers: true, Skipped: 2, Metadata: 2, Filesystems: 1})
	r.add(dsRow{Name: "tiertest/enc", Status: "ok", Numbers: true, Skipped: 1, Metadata: 1, Filesystems: 1})
	r.finish(0)
	want := "" +
		"DATASET        FILES       SIZE  CORRECT  SKIPPED  FILESYSTEMS  STATUS\n" +
		"tiertest/data      -          -        -        2            1  ok\n" +
		"tiertest/enc       -          -        -        1            1  ok\n" +
		"\n" +
		"nothing to move\n" +
		"3 files stay on the SSD: too small to move (data stored in metadata)\n"
	if buf.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", buf.String(), want)
	}
	if got := metadataNote(1); got != "1 file stays on the SSD: too small to move (data stored in metadata)" {
		t.Errorf("one file: %q", got)
	}
}

func TestReportRunOnce(t *testing.T) {
	var buf bytes.Buffer
	r := newReport(ui.New(&buf, &buf, false, false, false), testCfg, true)
	r.add(dsRow{Name: "tiertest/data", Status: "done", Numbers: true, Files: 3, Bytes: 1536 * mib,
		Correct: 1, Skipped: 2, Windows: 41, Duration: 124 * time.Second, Filesystems: 1})
	r.add(dsRow{Name: "tiertest/enc", Status: "locked"})
	r.finish(124 * time.Second)
	want := "" +
		"DATASET        FILES       SIZE  CORRECT  SKIPPED  WINDOWS  DURATION  FILESYSTEMS  STATUS\n" +
		"tiertest/data      3    1.5 GiB        1        2       41  2m04s               1  done\n" +
		"tiertest/enc       -          -        -        -        -  -                   -  locked\n" +
		"\n" +
		"moved 3 files, 1.5 GiB in 2m04s, corrected 1 file\n"
	if buf.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", buf.String(), want)
	}
}

func TestReportVerbose(t *testing.T) {
	var buf bytes.Buffer
	r := newReport(ui.New(&buf, &buf, false, false, true), testCfg, false)
	r.add(dsRow{Name: "tiertest/data", Status: "ready", Numbers: true, Files: 1, Bytes: 4 * mib, Correct: 1, Skipped: 1, Filesystems: 2,
		SkippedMembers: []mover.SkippedMember{{Name: "tiertest/data/locked", Reason: "locked (encryption key not loaded)"}},
		Outcomes: []mover.FileOutcome{
			{Rel: "z/skip.bin", Size: 12 * mib, SSD: 12 * mib, Action: mover.ActSkip, Reason: "pinned"},
			{Rel: "inbox/scan.pdf", Size: 2 * mib, Action: mover.ActCorrect, Reason: "window"},
			{Rel: "docs/report.pdf", Size: 4 * mib, SSD: 4 * mib, Action: mover.ActMove},
			{Rel: "tiertest/data/away:x.bin", Size: mib, SSD: mib, Action: mover.ActMove},
		}})
	r.add(dsRow{Name: "tiertest/enc", Status: "locked"})
	r.finish(0)
	want := "" +
		"tiertest/data\n" +
		"member tiertest/data/locked skipped: locked (encryption key not loaded)\n" +
		"ACTION   FILE                          SIZE       SSD  REASON\n" +
		"move     docs/report.pdf            4.0 MiB   4.0 MiB  -\n" +
		"move     tiertest/data/away:x.bin   1.0 MiB   1.0 MiB  -\n" +
		"correct  inbox/scan.pdf             2.0 MiB         -  window\n" +
		"skip     z/skip.bin                12.0 MiB  12.0 MiB  pinned\n" +
		"\n" +
		"DATASET        FILES       SIZE  CORRECT  SKIPPED  FILESYSTEMS  STATUS\n" +
		"tiertest/data      1    4.0 MiB        1        1            2  ready\n" +
		"tiertest/enc       -          -        -        -            -  locked\n" +
		"\n" +
		"would move 1 file, 4.0 MiB, correct 1 file\n"
	if buf.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", buf.String(), want)
	}
}

func TestSummary(t *testing.T) {
	for _, tc := range []struct {
		run            bool
		files, correct int
		want           string
	}{
		{false, 0, 0, "nothing to move"},
		{false, 0, 2, "nothing to move, would correct 2 files"},
		{true, 0, 0, "nothing to move"},
		{true, 0, 1, "nothing to move, corrected 1 file"},
		{true, 1, 0, "moved 1 file, 1.0 MiB in 41s"},
	} {
		r := &report{run: tc.run, files: tc.files, correct: tc.correct, bytes: uint64(tc.files) * mib}
		if got := r.summary(41 * time.Second); got != tc.want {
			t.Errorf("%+v: %q", tc, got)
		}
	}
}

func TestCompactDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0s", 41 * time.Second: "41s", 124 * time.Second: "2m04s", 62*time.Minute + 5*time.Second: "1h02m",
	} {
		if got := compactDuration(d); got != want {
			t.Errorf("%v: %q", d, got)
		}
	}
}

func TestProgressLine(t *testing.T) {
	gib := uint64(1 << 30)
	p := mover.Progress{Done: 412 * mib, Total: 1536 * mib, Windows: 12}
	for _, tc := range []struct {
		name  string
		p     mover.Progress
		el    time.Duration
		pos   *runPos
		width int
		want  string
	}{
		{"one dataset", p, 10 * time.Second, nil, 0,
			"tiertest/data  412.0 MiB / 1.5 GiB  26%  window 12  eta 0:27"},
		{"start", mover.Progress{Total: mib}, 0, nil, 0, "d  0 B / 1.0 MiB  0%"},
		{"same unit", mover.Progress{Done: gib * 12 / 10, Total: 5 * gib}, 0, nil, 0, "d  1.2 / 5.0 GiB  23%"},
		{"estimate", mover.Progress{Done: gib * 12 / 10, Total: 5 * gib, Windows: 3}, 0,
			&runPos{I: 2, N: 5, Done: gib * 34 / 10, Total: 12 * gib, Approx: true, Elapsed: 100 * time.Second}, 0,
			"[2/5] tank/data  1.2 / 5.0 GiB · total 3.4 / ~12.0 GiB  28%  window 3  eta ~4:13"},
		{"exact", mover.Progress{Done: gib * 12 / 10, Total: 5 * gib, Windows: 3}, 0,
			&runPos{I: 2, N: 5, Done: gib * 34 / 10, Total: 12 * gib, Elapsed: 100 * time.Second}, 0,
			"[2/5] tank/data  1.2 / 5.0 GiB · total 3.4 / 12.0 GiB  28%  window 3  eta 4:13"},
		// A move to the SSD: no windows, otherwise the same line.
		{"to the SSD", mover.Progress{Done: 512 * mib, Total: gib}, 0,
			&runPos{I: 1, N: 2, Done: 512 * mib, Total: 3 * gib, Elapsed: 10 * time.Second}, 0,
			"[1/2] tank/data  512.0 MiB / 1.0 GiB · total 512.0 MiB / 3.0 GiB  16%  eta 0:50"},
		{"fits", mover.Progress{Done: gib * 12 / 10, Total: 5 * gib, Windows: 3}, 0,
			&runPos{I: 2, N: 5, Done: gib * 34 / 10, Total: 12 * gib, Approx: true, Elapsed: 100 * time.Second}, 81,
			"[2/5] tank/data  1.2 / 5.0 GiB · total 3.4 / ~12.0 GiB  28%  window 3  eta ~4:13"},
		{"window dropped", mover.Progress{Done: gib * 12 / 10, Total: 5 * gib, Windows: 3}, 0,
			&runPos{I: 2, N: 5, Done: gib * 34 / 10, Total: 12 * gib, Approx: true, Elapsed: 100 * time.Second}, 72,
			"[2/5] tank/data  1.2 / 5.0 GiB · total 3.4 / ~12.0 GiB  28%  eta ~4:13"},
	} {
		name := "tank/data"
		if tc.pos == nil {
			name = "d"
			if tc.name == "one dataset" {
				name = "tiertest/data"
			}
		}
		if got := progressLine(name, tc.p, tc.el, tc.pos, tc.width); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

// A long dataset name is shortened from the left, so the line fits the
// terminal (a wrapped progress line cannot be cleared).
func TestProgressLineNarrow(t *testing.T) {
	gib := uint64(1 << 30)
	pr := mover.Progress{Done: gib, Total: 2 * gib, Windows: 7}
	pos := &runPos{I: 3, N: 12, Done: 5 * gib, Total: 40 * gib, Approx: true, Elapsed: time.Minute}
	name := "tank/vault/backups/hosts/workstation-01/home"
	got := progressLine(name, pr, 0, pos, 80)
	want := "[3/12] …kstation-01/home  1.0 / 2.0 GiB · total 5.0 / ~40.0 GiB  12%  eta ~7:00"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	// Narrower: the dataset's own bytes go, the run's total stays.
	if got, want := progressLine(name, pr, 0, pos, 60), "[3/12] …ion-01/home · total 5.0 / ~40.0 GiB  12%  eta ~7:00"; got != want {
		t.Errorf("width 60:\n got %q\nwant %q", got, want)
	}
	for _, w := range []int{80, 60, 40, 20} {
		if n := utf8.RuneCountInString(progressLine(name, pr, 0, pos, w)); n > w-1 {
			t.Errorf("width %d: %d runes", w, n)
		}
	}
	if got := progressLine(name, pr, 0, pos, 0); !strings.Contains(got, name) || !strings.Contains(got, "window 7") {
		t.Errorf("unknown width: %q", got)
	}
}

func TestStatusLine(t *testing.T) {
	gib := uint64(1 << 30)
	pr := mover.Progress{Done: gib * 12 / 10, Total: 5 * gib}
	pos := &runPos{I: 2, N: 5, Done: gib * 34 / 10, Total: 12 * gib, Approx: true}
	for _, tc := range []struct {
		p    mover.Progress
		pos  *runPos
		want string
	}{
		{pr, nil, "moving tank/data 1.2 / 5.0 GiB"},
		{pr, pos, "[2/5] moving tank/data 1.2 / 5.0 GiB, total 3.4 / ~12.0 GiB"},
		{mover.Progress{}, pos, "[2/5] checking tank/data"},
	} {
		if got := statusLine("tank/data", tc.p, tc.pos); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

// The run's total: estimates until a dataset moves, its plan while it
// moves, what it moved once done; ~ only while estimates are left.
func TestRunTotal(t *testing.T) {
	if newRunTotal([]string{"a"}) != nil {
		t.Fatal("a total for one dataset")
	}
	t0 := time.Unix(1000, 0)
	tt := newRunTotal([]string{"a", "b", "c"})
	tt.set("a", 100, true)
	tt.set("b", 50, true)
	tt.set("c", 30, true)
	tt.begin("a", 120, t0)
	if p := tt.pos("a", 60, t0.Add(time.Minute)); *p != (runPos{I: 1, N: 3, Done: 60, Total: 200, Approx: true, Elapsed: time.Minute}) {
		t.Errorf("a moving: %+v", *p)
	}
	tt.end("a", 110)
	tt.end("b", 0) // not moved (skipped, stopped)
	tt.begin("c", 30, t0.Add(2*time.Minute))
	if p := tt.pos("c", 10, t0.Add(3*time.Minute)); *p != (runPos{I: 3, N: 3, Done: 120, Total: 140, Elapsed: 3 * time.Minute}) {
		t.Errorf("c moving: %+v", *p)
	}
	if tt.prefix("c") != "[3/3] " || tt.prefix("x") != "" {
		t.Errorf("prefix %q %q", tt.prefix("c"), tt.prefix("x"))
	}
	var none *runTotal
	none.set("a", 1, true)
	none.begin("a", 1, t0)
	none.end("a", 1)
	if none.pos("a", 1, t0) != nil || none.prefix("a") != "" {
		t.Error("nil total shows something")
	}
}

func TestRunExit(t *testing.T) {
	for _, tc := range []struct {
		datasets, rewrite, want int
		log                     string
	}{
		{0, 0, 0, ""},
		{1, 0, 1, ""},
		{0, 3, 1, "zfs rewrite failed for 3 files"},
	} {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		if got := runExit(log, tc.datasets, tc.rewrite); got != tc.want {
			t.Errorf("%+v: exit %d", tc, got)
		}
		if tc.log == "" && buf.Len() > 0 || tc.log != "" && !strings.Contains(buf.String(), "level=ERROR msg=\""+tc.log+"\"") {
			t.Errorf("%+v: log %q", tc, buf.String())
		}
	}
}

// The abort message names a journal-only failure: the window is
// closed then, only its journal is left.
func TestAbortMsg(t *testing.T) {
	journal := fmt.Errorf("%w: %w", mover.ErrCloseWindow, fmt.Errorf("tank/data: %w: %w", zfs.ErrJournalNotRemoved, errors.New("exit 1")))
	if got := abortMsg(journal); got != "run aborted: window closed, but its journal could not be removed" {
		t.Errorf("journal only: %q", got)
	}
	restore := fmt.Errorf("%w: %w", mover.ErrCloseWindow, errors.New("zfs set: exit 1"))
	if got := abortMsg(restore); got != "run aborted: a window could not be closed" {
		t.Errorf("restore failed: %q", got)
	}
}

// A plan that failed because zdb was SIGKILLed from outside is logged as
// out of memory with the MemoryMax fix.
func TestLogPlanErrorKilled(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	killed := &zfs.CmdError{Cmd: "zdb -bbbbb -L tank", Err: &zfs.KilledError{Tool: "zdb", Err: errors.New("signal: killed"), OOM: zfs.OOMYes}}
	logPlanError(log, "dataset skipped", "tank/data", fmt.Errorf("inventory of tank/data failed, dataset skipped tonight: %w", killed))
	l := logs.String()
	for _, want := range []string{`level=ERROR msg="zdb was killed: out of memory" dataset=tank/data`,
		`fix="systemctl edit zfs-tierd`, "MemoryMax="} {
		if !strings.Contains(l, want) {
			t.Errorf("log lacks %q:\n%s", want, l)
		}
	}
	if strings.Contains(l, "hint=") {
		t.Errorf("prose hint logged:\n%s", l)
	}
	logs.Reset()
	logPlanError(log, "dataset skipped", "tank/data", errors.New("zdb: exit 1"))
	if !strings.Contains(logs.String(), `level=ERROR msg="dataset skipped" dataset=tank/data err="zdb: exit 1"`) {
		t.Errorf("plain error:\n%s", logs.String())
	}
}

// Outside the window run-once says so in the same words in the table
// and the log, with the command that runs anyway.
func TestOutsideWindowNote(t *testing.T) {
	var buf bytes.Buffer
	noteOutsideWindow(nil, ui.New(&buf, &buf, false, false, false), "02:00-06:00")
	want := "outside the schedule window 02:00-06:00: nothing to do\n  zfs-tierd run-once --now\n"
	if buf.String() != want {
		t.Errorf("table:\n%s\nwant\n%s", buf.String(), want)
	}
	buf.Reset()
	noteOutsideWindow(slog.New(slog.NewTextHandler(&buf, nil)), nil, "02:00-06:00")
	if !strings.Contains(buf.String(), `level=INFO msg="outside the schedule window 02:00-06:00: nothing to do" fix="zfs-tierd run-once --now"`) {
		t.Errorf("log:\n%s", buf.String())
	}
}
