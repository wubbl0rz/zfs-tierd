package main

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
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
		{moveArgs{to: mover.ToHDD, paths: []string{"/tank/a b"}}, false, 2, false},
		{moveArgs{yes: true}, false, 0, true},
		{moveArgs{dryRun: true}, false, 0, true},
	} {
		logs.Reset()
		code, ok := mayAsk(log, nil, tc.a, tc.tty)
		if code != tc.code || ok != tc.ok {
			t.Errorf("%+v tty %v: code %d ok %v", tc.a, tc.tty, code, ok)
		}
		if !ok && !strings.Contains(logs.String(), `msg="move needs a terminal to ask" fix="zfs-tierd move --yes --to hdd '/tank/a b'"`) {
			t.Errorf("refusal: %s", logs.String())
		}
	}
	for answer, want := range map[string]bool{"y\n": true, "YES\n": true, " yes \n": true, "n\n": false, "\n": false, "": false, "yess\n": false} {
		var out bytes.Buffer
		o := ui.New(&out, &out, false, false, false)
		got, err := askStart(context.Background(), o, strings.NewReader(answer), "Move 1 file (1K) to the HDDs?")
		if err != nil || got != want || !strings.HasPrefix(out.String(), "Move 1 file (1K) to the HDDs? [y/N] ") {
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
	sched, _ := config.ParseSchedule("02:00-06:00")
	cfg := &config.Config{Schedule: sched, Batch: config.Batch{MaxBytes: 32 << 20, MaxSeconds: 5, MaxOpenRatio: &ratio}}
	tg := &mover.Target{To: mover.ToHDD, Items: []mover.TargetItem{
		{Arg: "/tank/d/dir", Dataset: "tank/d", IsDir: true}, {Arg: "tank/d", Dataset: "tank/d", Whole: true}}}
	p := &mover.Plan{Pool: "tank"}
	p.Selection.Targets = map[int]*mover.TargetTally{
		0: {Files: 3, SSD: 3 << 20, Move: mover.Tally{Files: 2, Bytes: 2 << 20}, Open: 1, Pinned: 1, Young: 2, Metadata: 2,
			Other: map[mover.Reason]int{mover.SkipSharedSnapshot: 1, mover.SkipPermission: 1, mover.SkipAccess: 1}},
		1: {Files: 1, HDD: 1 << 20, Already: 1, NoSpace: 1},
	}
	plans := []*planned{{d: config.Dataset{Name: "tank/d"}, p: p}}
	var buf bytes.Buffer
	out := ui.New(&buf, &buf, false, false, false)
	showOverview(slog.New(slog.NewTextHandler(&buf, nil)), out, cfg, tg, plans)
	s := buf.String()
	for _, want := range []string{"move to the HDDs: 2 targets", "/tank/d/dir/", "tank/d (dataset)", "total",
		"2 files younger than min_age: moved anyway",
		"\nskipped: 2 in metadata, 2 no access, 1 in snapshot, 1 open, 1 pinned\nnot enough space for 1 file",
		"/tank/d/dir/          3      3M      0B     2    2M        0     1       1      2      5\n",
		"total                 4      3M      1M     2    2M        1     1       1      2      6\n",
		"\n2M, takes under a minute\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("overview lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "meanwhile") {
		t.Errorf("overview has the note about new writes:\n%s", s)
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
	for _, want := range []string{"move to the SSD", "2M, takes under a minute", "min_age of tank/d is 0: the next night moves them back to the HDDs"} {
		if !strings.Contains(s, want) {
			t.Errorf("SSD overview lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "new writes") {
		t.Errorf("SSD overview mentions windows:\n%s", s)
	}
	// Held until the first window after the keep entry expires, as
	// status shows it; one line per dataset when the dates differ.
	held := func(age time.Duration) string {
		now := time.Now()
		return ui.WhenAt(movesAt(cfg.Schedule, now.Add(age), now), now)
	}
	plans[0].d.Rules.MinAge = config.Duration(24 * time.Hour)
	buf.Reset()
	before := held(24 * time.Hour)
	showOverview(slog.New(slog.NewTextHandler(&buf, nil)), out, cfg, tg, plans)
	after := held(24 * time.Hour)
	if s := buf.String(); !strings.HasSuffix(s, "\nkept on SSD until "+before+"\n") &&
		!strings.HasSuffix(s, "\nkept on SSD until "+after+"\n") {
		t.Errorf("SSD overview with min_age:\n%s", s)
	}
	two := append(plans, &planned{d: config.Dataset{Name: "tank/e", Rules: config.Rules{MinAge: config.Duration(72 * time.Hour)}}, p: &mover.Plan{Pool: "tank"}})
	buf.Reset()
	showOverview(slog.New(slog.NewTextHandler(&buf, nil)), out, cfg, tg, two)
	if s := buf.String(); !strings.Contains(s, "\nkept on SSD until "+held(24*time.Hour)+": tank/d\n") ||
		!strings.Contains(s, "\nkept on SSD until "+held(72*time.Hour)+": tank/e\n") {
		t.Errorf("SSD overview with two min_ages:\n%s", s)
	}
	if q := moveQuestion(makeOverview(tg, plans), tg.To); q != "Move 2 files (2M) to the SSD?" {
		t.Errorf("question: %q", q)
	}
	tg.To = mover.ToHDD
	if q := moveQuestion(makeOverview(tg, plans), tg.To); q != "Move 2 files (2M) to the HDDs?" {
		t.Errorf("question: %q", q)
	}
}

// The SSD fill before and after a move, in percent of the data limit,
// once per pool, in both directions.
func TestMoveFillLines(t *testing.T) {
	sp := mover.Special{Size: 4 << 30, Alloc: 1 << 30, ReservePct: 25} // limit 3 GiB
	p := &mover.Plan{Pool: "tank", SpecialSpace: sp}
	p.Selection.Correct = []mover.Candidate{{Bytes: 512 << 20}}
	p.Selection.Move = []mover.Candidate{{OnSSD: 768 << 20}}
	q := &mover.Plan{Pool: "tank", SpecialSpace: sp}
	q.Selection.Correct = []mover.Candidate{{Bytes: 256 << 20}}
	none := &mover.Plan{Pool: "plain"}
	plans := []*planned{{p: p}, {p: q}, {p: none}}
	if got, want := fillLines(plans, true), []string{"SSD of tank: 33% → 58% of 3G"}; !slices.Equal(got, want) {
		t.Errorf("to the SSD: %q, want %q", got, want)
	}
	if got, want := fillLines(plans, false), []string{"SSD of tank: 33% → 8% of 3G"}; !slices.Equal(got, want) {
		t.Errorf("to the HDDs: %q, want %q", got, want)
	}
}

// A target that cannot be used: the path first, the fix on its own line.
func TestTargetErrorLine(t *testing.T) {
	var b bytes.Buffer
	logTargetError(slog.New(logx.NewPretty(&b, slog.LevelWarn, false)), &mover.TargetError{Arg: "/tank/projects",
		Msg: "mountpoint of tank/projects", Fix: "zfs-tierd move --to hdd --dataset tank/projects"})
	want := "error: /tank/projects: mountpoint of tank/projects\n" +
		"  zfs-tierd move --to hdd --dataset tank/projects\n"
	if b.String() != want {
		t.Errorf("got\n%s\nwant\n%s", b.String(), want)
	}
}
