package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/ui"
)

// move: --to ssd|hdd is required, --dataset xor paths, --yes and
// --dry-run not together and valid for move only.
func TestMoveFlags(t *testing.T) {
	o, code, done, _, errs := parse("move", "--to", "hdd", "/a", "--yes", "/b")
	if done || code != 0 || o.to != "hdd" || !o.yes || strings.Join(o.args, " ") != "/a /b" {
		t.Errorf("ok: %+v code %d stderr %q", o, code, errs)
	}
	o, _, done, _, _ = parse("--dry-run", "move", "--to=ssd", "--dataset", "tank/d")
	if done || !o.dryRun || o.dataset != "tank/d" || o.to != "ssd" {
		t.Errorf("dataset: %+v", o)
	}
	for args, want := range map[string]string{
		"move /a":                                  "move needs --to ssd or --to hdd",
		"move --to sdd /a":                         `unknown --to "sdd" (ssd, hdd)`,
		"move --to hdd":                            "move needs files or directories, or --dataset DATASET",
		"move --to hdd --dataset tank/d /a":        "give either --dataset or paths, not both",
		"move --to hdd --yes --dry-run /a":         "--yes and --dry-run exclude each other",
		"run-once --yes":                           "flag --yes is not valid for run-once",
		"run-once --dry-run --dataset tank/d":      "flag --dataset is not valid for run-once",
		"check --to hdd":                           "flag --to is not valid for check",
		"move --to hdd --now /a":                   "flag --now is not valid for move",
		"recover --dry-run":                        "flag --dry-run is not valid for recover",
		"move --to hdd --dataset tank/d --all /a ": "flag --all is not valid for move",
	} {
		_, code, done, _, errs := parse(strings.Fields(args)...)
		if !done || code != 2 || !strings.Contains(errs, "zfs-tierd: "+want) || !strings.Contains(errs, "Usage: zfs-tierd ") {
			t.Errorf("%s: code %d done %v stderr %q", args, code, done, errs)
		}
	}
	h := findCommand("move").helpText()
	for _, want := range []string{"Usage: zfs-tierd move --to ssd|hdd [FLAGS] PATH ...\n",
		"       zfs-tierd move --to ssd|hdd [FLAGS] --dataset DATASET\n", "  --to ssd|hdd ", "pass --yes"} {
		if !strings.Contains(h, want) {
			t.Errorf("move help lacks %q:\n%s", want, h)
		}
	}
}

// The question: --dry-run and --yes never ask; otherwise only on a
// terminal, else refused with exit 2. Only y/yes starts.
func TestMoveConfirm(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	for _, tc := range []struct {
		a    moveArgs
		tty  bool
		code int
		ok   bool
	}{
		{moveArgs{}, true, 0, true},
		{moveArgs{}, false, 2, false},
		{moveArgs{yes: true}, false, 0, true},
		{moveArgs{dryRun: true}, false, 0, true},
	} {
		logs.Reset()
		code, ok := mayAsk(log, nil, tc.a, tc.tty)
		if code != tc.code || ok != tc.ok {
			t.Errorf("%+v tty %v: code %d ok %v", tc.a, tc.tty, code, ok)
		}
		if !ok && !strings.Contains(logs.String(), "stdin is not a terminal: pass --yes") {
			t.Errorf("refusal: %s", logs.String())
		}
	}
	for answer, want := range map[string]bool{"y\n": true, "YES\n": true, " yes \n": true, "n\n": false, "\n": false, "": false, "yess\n": false} {
		var out bytes.Buffer
		o := ui.New(&out, &out, false, false, false)
		got, err := askStart(context.Background(), o, strings.NewReader(answer), "Move 1 file (1.0 KiB) to the HDDs?")
		if err != nil || got != want || !strings.HasPrefix(out.String(), "Move 1 file (1.0 KiB) to the HDDs? [y/N] ") {
			t.Errorf("%q: %v %v %q", answer, got, err, out.String())
		}
	}
	// Ctrl-C while asking: no.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	if got, err := askStart(ctx, ui.New(&out, &out, false, false, false), blockingReader{}, "Move?"); got || err == nil {
		t.Errorf("cancelled: %v %v", got, err)
	}
}

type blockingReader struct{}

func (blockingReader) Read([]byte) (int, error) { select {} }

// The estimate of the overview: windows like the mover's batches (the
// first 64 MiB, then what max_seconds allows at the assumed rate, at
// most max_bytes), the pauses of max_open_ratio; no windows to the SSD.
func TestMoveEstimate(t *testing.T) {
	ratio := 0.5
	b := config.Batch{MaxBytes: 512 << 20, MaxSeconds: 5, MaxOpenRatio: &ratio}
	// 64 MiB, then 400 MiB per window (100 MiB/s × 5 s × 0.8).
	if w, d := estimate(1<<30, b, false); w != 4 || d != 20480*time.Millisecond {
		t.Errorf("1 GiB: %d windows %v", w, d)
	}
	if w, d := estimate(10<<20, b, false); w != 1 || d != 200*time.Millisecond {
		t.Errorf("10 MiB: %d %v", w, d)
	}
	if w, d := estimate(1<<30, b, true); w != 0 || d != 10240*time.Millisecond {
		t.Errorf("to the SSD: %d %v", w, d)
	}
	if w, _ := estimate(0, b, false); w != 0 {
		t.Errorf("nothing: %d", w)
	}
}

// The overview of a move: per target and in total; the notes about
// young files moved anyway, pinned files skipped, files with their data
// in the metadata, the windows and, to the SSD, a min_age of 0 that
// keeps nothing.
func TestMoveOverview(t *testing.T) {
	ratio := 0.5
	cfg := &config.Config{Batch: config.Batch{MaxBytes: 32 << 20, MaxSeconds: 5, MaxOpenRatio: &ratio}}
	tg := &mover.Target{To: mover.ToHDD, Items: []mover.TargetItem{
		{Arg: "/tank/d/dir", Dataset: "tank/d", IsDir: true}, {Arg: "tank/d", Dataset: "tank/d", Whole: true}}}
	p := &mover.Plan{Pool: "tank"}
	p.Selection.Targets = map[int]*mover.TargetTally{
		0: {Files: 3, SSD: 3 << 20, Move: mover.Tally{Files: 2, Bytes: 2 << 20}, Pinned: 1, Young: 2, Metadata: 2},
		1: {Files: 1, HDD: 1 << 20, Already: 1, NoSpace: 1},
	}
	plans := []*planned{{d: config.Dataset{Name: "tank/d"}, p: p}}
	var buf bytes.Buffer
	out := ui.New(&buf, &buf, false, false, false)
	showOverview(slog.New(slog.NewTextHandler(&buf, nil)), out, cfg, tg, plans)
	s := buf.String()
	for _, want := range []string{"move to the HDDs: 2 targets", "/tank/d/dir/", "tank/d (dataset)", "total",
		"2 files younger than min_age: moved anyway", "1 file pinned: skipped",
		"2 files too small to move (data stored in metadata)", "not enough space for 1 file",
		"/tank/d/dir/          3  3.0 MiB        0     2  2.0 MiB        0     0       1      2      2\n",
		"total                 4  3.0 MiB  1.0 MiB     2  2.0 MiB        1     0       1      2      3\n",
		"2.0 MiB, takes under a minute", "meanwhile new writes to tank/d also land on the HDDs (moved back afterwards)"} {
		if !strings.Contains(s, want) {
			t.Errorf("overview lacks %q:\n%s", want, s)
		}
	}
	buf.Reset()
	showOverview(slog.New(slog.NewTextHandler(&buf, nil)), nil, cfg, tg, plans)
	if s := buf.String(); !strings.Contains(s, " no_space=0 in_metadata=2\n") || !strings.Contains(s, " no_space=1 in_metadata=0\n") {
		t.Errorf("overview log lacks in_metadata:\n%s", s)
	}
	tg.To = mover.ToSSD
	buf.Reset()
	showOverview(slog.New(slog.NewTextHandler(&buf, nil)), out, cfg, tg, plans)
	s = buf.String()
	for _, want := range []string{"move to the SSD", "2.0 MiB, takes under a minute", "min_age of tank/d is 0: the next night moves them back to the HDDs"} {
		if !strings.Contains(s, want) {
			t.Errorf("SSD overview lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "new writes") {
		t.Errorf("SSD overview mentions windows:\n%s", s)
	}
	// min_age as written in the config, the date as everywhere else.
	plans[0].d.Rules.MinAge = config.Duration(24 * time.Hour)
	buf.Reset()
	before := ui.When(time.Now().Add(24 * time.Hour))
	showOverview(slog.New(slog.NewTextHandler(&buf, nil)), out, cfg, tg, plans)
	after := ui.When(time.Now().Add(24 * time.Hour))
	if s := buf.String(); !strings.Contains(s, "stays on the SSD until "+before+" (min_age 24h of tank/d)") &&
		!strings.Contains(s, "stays on the SSD until "+after+" (min_age 24h of tank/d)") {
		t.Errorf("SSD overview with min_age:\n%s", s)
	}
	if q := moveQuestion(makeOverview(tg, plans), tg.To); q != "Move 2 files (2.0 MiB) to the SSD?" {
		t.Errorf("question: %q", q)
	}
	tg.To = mover.ToHDD
	if q := moveQuestion(makeOverview(tg, plans), tg.To); q != "Move 2 files (2.0 MiB) to the HDDs?" {
		t.Errorf("question: %q", q)
	}
}

// A target that cannot be used: the path first, the fix on its own line.
func TestTargetErrorLine(t *testing.T) {
	var b bytes.Buffer
	logTargetError(slog.New(logx.NewPretty(&b, slog.LevelWarn, false)), &mover.TargetError{Arg: "/tank/projects",
		Msg: "mountpoint of tank/projects, move it with --dataset", Fix: "zfs-tierd move --to hdd --dataset tank/projects"})
	want := "error: /tank/projects: mountpoint of tank/projects, move it with --dataset\n" +
		"  zfs-tierd move --to hdd --dataset tank/projects\n"
	if b.String() != want {
		t.Errorf("got\n%s\nwant\n%s", b.String(), want)
	}
}
