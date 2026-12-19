package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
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
	tg2 := *tg
	tg2.Items = append(slices.Clone(tg.Items), mover.TargetItem{Arg: "tank/e", Dataset: "tank/e", Whole: true})
	buf.Reset()
	showOverview(slog.New(slog.NewTextHandler(&buf, nil)), out, cfg, &tg2, two)
	if s := buf.String(); !strings.Contains(s, "\nkept on SSD until "+held(24*time.Hour)+": tank/d\n") ||
		!strings.Contains(s, "\nkept on SSD until "+held(72*time.Hour)+": tank/e\n") {
		t.Errorf("SSD overview with two min_ages:\n%s", s)
	}
	if q := moveQuestion(makeOverview(tg, plans), tg); q != "Move 2 files (2M) to the SSD?" {
		t.Errorf("question: %q", q)
	}
	tg.To = mover.ToHDD
	if q := moveQuestion(makeOverview(tg, plans), tg); q != "Move 2 files (2M) to the HDDs?" {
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

// move --to hdd of a target that meets a pin: one error per pin, unpin
// as the fix; nothing to refuse without one.
func TestRefusePinned(t *testing.T) {
	var b bytes.Buffer
	log := slog.New(logx.NewPretty(&b, slog.LevelWarn, false))
	tg := &mover.Target{To: mover.ToHDD, Items: []mover.TargetItem{{Arg: "/tank/data/db"}, {Arg: "/tank/data"}, {Arg: "/tank/data/db/x"}}}
	p := &mover.Plan{PinnedTargets: []mover.PinnedTarget{
		{Target: 0, Meet: mover.PinIsTarget, Pin: "/tank/data/db"},
		{Target: 1, Meet: mover.PinBelow, Pin: "/tank/data/my db"},
		{Target: 2, Meet: mover.PinAbove, Pin: "/tank/data/db"},
	}}
	if !refusePinned(log, tg, []*planned{{p: &mover.Plan{}}, {p: p}}) {
		t.Fatal("not refused")
	}
	want := "error: /tank/data/db: pinned, nothing moved\n" +
		"  zfs-tierd unpin /tank/data/db\n" +
		"error: /tank/data: holds the pinned /tank/data/my db, nothing moved\n" +
		"  zfs-tierd unpin '/tank/data/my db'\n" +
		"error: /tank/data/db/x: inside the pinned /tank/data/db, nothing moved\n" +
		"  zfs-tierd unpin /tank/data/db\n"
	if b.String() != want {
		t.Errorf("got\n%s\nwant\n%s", b.String(), want)
	}
	b.Reset()
	if refusePinned(log, tg, []*planned{{p: &mover.Plan{}}}) || b.Len() != 0 {
		t.Errorf("refused without a pin:\n%s", &b)
	}
}

// --until: a duration from now, a date (kept through that day) or an
// RFC 3339 time; a time not in the future, garbage and --to hdd are
// usage errors. The question's fix repeats it.
func TestMoveUntilFlag(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 4, 0, 0, time.Local)
	for in, want := range map[string]time.Time{
		"30d":                       now.Add(30 * 24 * time.Hour),
		"1d12h":                     now.Add(36 * time.Hour),
		"2027-01-31":                time.Date(2027, 2, 1, 0, 0, 0, 0, time.Local),
		"2026-12-17":                time.Date(2026, 12, 18, 0, 0, 0, 0, time.Local),
		"2027-01-31T08:30:00+01:00": time.Date(2027, 1, 31, 7, 30, 0, 0, time.UTC),
		"36500d":                    now.Add(36500 * 24 * time.Hour),
		"2126-12-16":                time.Date(2126, 12, 17, 0, 0, 0, 0, time.Local),
	} {
		if got, err := parseUntil(in, now); err != nil || !got.Equal(want) {
			t.Errorf("%s: %s %v, want %s", in, got, err, want)
		}
	}
	for in, want := range map[string]string{
		"0":          "--until 0 is not in the future: give a later date or a duration like 30d",
		"2026-12-16": "--until 2026-12-16 is not in the future: give a later date or a duration like 30d",
		"2026-12-16T15:04:00+00:00": "--until 2026-12-16T15:04:00+00:00 is not in the future: " +
			"give a later date or a duration like 30d",
		"never":      `invalid value "never" for --until DURATION|DATE (e.g. 30d, 2027-01-31)`,
		"31.01.2027": `invalid value "31.01.2027" for --until DURATION|DATE (e.g. 30d, 2027-01-31)`,
		"":           `invalid value "" for --until DURATION|DATE (e.g. 30d, 2027-01-31)`,
		// More than 100 years: refused before anything moves; the keep
		// list cannot store a year past 9999.
		"9999-12-31": "--until 9999-12-31 is more than 100 years ahead: give an earlier date",
		"2126-12-17": "--until 2126-12-17 is more than 100 years ahead: give an earlier date",
		"36600d":     "--until 36600d is more than 100 years ahead: give an earlier date",
		"213504d":    "--until 213504d is more than 100 years ahead: give an earlier date",
	} {
		if _, err := parseUntil(in, now); err == nil || err.Error() != want {
			t.Errorf("%q: %v, want %q", in, err, want)
		}
	}
	o, code, done, _, errs := parse("move", "--to", "ssd", "--until", "7d", "/a")
	if done || code != 0 || o.untilArg != "7d" || o.until.Before(time.Now().Add(7*24*time.Hour-time.Minute)) {
		t.Errorf("ok: %+v code %d stderr %q", o, code, errs)
	}
	if o, _, done, _, _ := parse("move", "--to", "ssd", "/a"); done || !o.until.IsZero() {
		t.Errorf("without --until: %+v", o)
	}
	for args, want := range map[string]string{
		"move --to hdd --until 7d /a":         "--until needs --to ssd: drop --until",
		"move --to ssd --until 1999-01-01 /a": "--until 1999-01-01 is not in the future",
		"move --to ssd --until 3x /a":         `invalid value "3x" for --until DURATION|DATE`,
		"run-once --until 7d":                 "flag --until is not valid for run-once",
	} {
		_, code, done, _, errs := parse(strings.Fields(args)...)
		if !done || code != 2 || !strings.Contains(errs, "zfs-tierd: "+want) || !strings.Contains(errs, "Usage: zfs-tierd ") {
			t.Errorf("%s: code %d done %v stderr %q", args, code, done, errs)
		}
	}
	var logs bytes.Buffer
	a := moveArgs{to: mover.ToSSD, paths: []string{"/tank/a"}, untilArg: "2027-01-31"}
	if _, ok := mayAsk(slog.New(slog.NewTextHandler(&logs, nil)), nil, a, false); ok ||
		!strings.Contains(logs.String(), `fix="zfs-tierd move --yes --to ssd --until 2027-01-31 /tank/a"`) {
		t.Errorf("fix lacks --until: %s", logs.String())
	}
}

// The keep entries of a move to the SSD expire at --until instead of
// after min_age, also with min_age 0 (else no entry); a new move of the
// same target replaces the entry, also with an earlier time. The
// overview shows the first schedule after --until and no min_age 0
// warning.
func TestMoveUntilKeep(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.Local)
	sched, _ := config.ParseSchedule("02:00-06:00")
	cfg := &config.Config{StateDir: t.TempDir(), Schedule: sched}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	item := mover.TargetItem{Arg: "/tank/d/proj", Dataset: "tank/d", Member: "tank/d", Ino: 10, Btime: 77, IsDir: true}
	tg := &mover.Target{To: mover.ToSSD, Items: []mover.TargetItem{item}}
	d := config.Dataset{Name: "tank/d"}
	kept := func() []mover.KeepEntry {
		t.Helper()
		es, err := mover.LoadKeep(cfg.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		return es
	}

	if code := updateKeep(log, cfg, tg, &planned{d: d, p: &mover.Plan{}}, false, now, moveArgs{}); code != 0 {
		t.Fatalf("exit %d", code)
	} // min_age 0, no --until: nothing
	if es := kept(); len(es) != 0 {
		t.Fatalf("min_age 0 kept: %+v", es)
	}
	tg.Until = now.Add(30 * 24 * time.Hour)
	updateKeep(log, cfg, tg, &planned{d: d, p: &mover.Plan{}}, false, now, moveArgs{})
	if es := kept(); len(es) != 1 || !es[0].Until.Equal(tg.Until) || es[0].Inode != 10 {
		t.Fatalf("--until with min_age 0: %+v", es)
	}
	d.Rules.MinAge = config.Duration(7 * 24 * time.Hour)
	tg.Until = now.Add(24 * time.Hour)
	updateKeep(log, cfg, tg, &planned{d: d, p: &mover.Plan{}}, false, now, moveArgs{})
	if es := kept(); len(es) != 1 || !es[0].Until.Equal(tg.Until) {
		t.Fatalf("shorter --until does not replace the entry: %+v", es)
	}
	tg.Until = time.Time{}
	updateKeep(log, cfg, tg, &planned{d: d, p: &mover.Plan{}}, false, now, moveArgs{})
	if es := kept(); len(es) != 1 || !es[0].Until.Equal(now.Add(7*24*time.Hour)) {
		t.Fatalf("without --until: %+v", es)
	}

	// A keep list that cannot be written is an error, exit 1, with the
	// move again as its fix: else the next night moves the files back.
	cfg.StateDir = filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(cfg.StateDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	tg.Until = now.Add(24 * time.Hour)
	code := updateKeep(slog.New(slog.NewTextHandler(&logs, nil)), cfg, tg, &planned{d: d, p: &mover.Plan{}}, false, now,
		moveArgs{to: mover.ToSSD, untilArg: "1d", paths: []string{"/tank/d/proj"}})
	if code != 1 || !strings.Contains(logs.String(), `level=ERROR msg="cannot save the keep list: the next night may move them back"`) ||
		!strings.Contains(logs.String(), `fix="zfs-tierd move --yes --to ssd --until 1d /tank/d/proj   # once the error is fixed"`) {
		t.Errorf("unwritable keep list: exit %d\n%s", code, logs.String())
	}
	cfg.StateDir = t.TempDir()

	// The overview: until the first schedule after --until.
	d.Rules.MinAge = 0
	tg.Until = time.Now().Add(72 * time.Hour)
	plans := []*planned{{d: d, p: &mover.Plan{Pool: "tank"}}}
	var buf bytes.Buffer
	before := ui.WhenAt(movesAt(sched, tg.Until, time.Now()), time.Now())
	showOverview(log, ui.New(&buf, &buf, false, false, false), cfg, tg, plans)
	after := ui.WhenAt(movesAt(sched, tg.Until, time.Now()), time.Now())
	s := buf.String()
	if !strings.HasSuffix(s, "\nkept on SSD until "+before+"\n") && !strings.HasSuffix(s, "\nkept on SSD until "+after+"\n") {
		t.Errorf("overview with --until:\n%s", s)
	}
	if strings.Contains(s, "min_age") {
		t.Errorf("overview warns about min_age 0 with --until:\n%s", s)
	}

	// --until DATE expires at midnight: the overview names that day.
	y, m, dd := time.Now().Add(72 * time.Hour).Date()
	tg.Until = time.Date(y, m, dd, 0, 0, 0, 0, time.Local)
	last, layout := time.Date(y, m, dd-1, 12, 0, 0, 0, time.Local), "Mon 2 Jan"
	if last.Year() != time.Now().Year() {
		layout += " 2006"
	}
	buf.Reset()
	before = ui.WhenAt(movesAt(sched, tg.Until, time.Now()), time.Now())
	showOverview(log, ui.New(&buf, &buf, false, false, false), cfg, tg, plans)
	after = ui.WhenAt(movesAt(sched, tg.Until, time.Now()), time.Now())
	s = buf.String()
	if want := "\nkept on SSD through " + last.Format(layout) + ", moves "; !strings.HasSuffix(s, want+before+"\n") && !strings.HasSuffix(s, want+after+"\n") {
		t.Errorf("overview with --until at midnight lacks %q:\n%s", want+before, s)
	}
}

// move --to ssd with no room on the SSD (chaos 2026-12-18): refused with
// exit 1 and a fix, no keep entry for a target that did not move, and
// the overview does not say it is kept.
func TestMoveToSSDNoRoom(t *testing.T) {
	now := time.Now()
	cfg := &config.Config{StateDir: t.TempDir()}
	d := config.Dataset{Name: "tank/d", Rules: config.Rules{MinAge: config.Duration(24 * time.Hour)}}
	tg := &mover.Target{To: mover.ToSSD, Items: []mover.TargetItem{
		{Arg: "tank/d", Dataset: "tank/d", Whole: true, Ino: 1},
		{Arg: "/tank/d/there", Dataset: "tank/d", Ino: 2},
		{Arg: "/tank/d/part", Dataset: "tank/d", Ino: 3}}}
	p := &mover.Plan{Pool: "tank"}
	p.Selection.Targets = map[int]*mover.TargetTally{
		0: {Files: 2, HDD: 2 << 20, NoSpace: 2},                                              // cut entirely
		1: {Files: 1, SSD: 1 << 20, Already: 1},                                              // already there
		2: {Files: 2, HDD: 2 << 20, NoSpace: 1, Move: mover.Tally{Files: 1, Bytes: 1 << 20}}, // partly
	}
	p.Selection.Cut = &mover.Cut{ToSSD: true, SSDLimit: true, Files: 3}
	pd := &planned{d: d, p: p}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))

	inodes := func() []uint64 {
		t.Helper()
		es, err := mover.LoadKeep(cfg.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		var out []uint64
		for _, e := range es {
			out = append(out, e.Inode)
		}
		slices.Sort(out)
		return out
	}
	updateKeep(log, cfg, tg, pd, false, now, moveArgs{})
	if got := inodes(); !slices.Equal(got, []uint64{2, 3}) {
		t.Errorf("kept %v, want 2 3 (not the target that did not move)", got)
	}
	// The SSD filled up before the move: nothing moved, only what was
	// there already is kept.
	cfg.StateDir = t.TempDir()
	updateKeep(log, cfg, tg, pd, true, now, moveArgs{})
	if got := inodes(); !slices.Equal(got, []uint64{2}) {
		t.Errorf("full: kept %v, want 2", got)
	}

	// Every file cut: refused up front with the fix, nothing kept.
	p.Selection.Targets = map[int]*mover.TargetTally{0: {Files: 2, HDD: 2 << 20, NoSpace: 2}}
	tg.Items = tg.Items[:1]
	if code, done := refuseMove(log, []*planned{pd}); code != 1 || !done ||
		!strings.Contains(logs.String(), `level=ERROR msg="`+NoRoomMsg+`" fix="zfs-tierd run-once --emergency   # frees SSD space"`) {
		t.Errorf("refuse: %d %v\n%s", code, done, logs.String())
	}
	var buf bytes.Buffer
	showOverview(log, ui.New(&buf, &buf, false, false, false), cfg, tg, []*planned{pd})
	if strings.Contains(buf.String(), "kept on SSD") {
		t.Errorf("overview promises to keep what does not move:\n%s", buf.String())
	}
}

// A target the space guard cut entirely gets no keep entry, also when
// it is not the first target (Targets is keyed by the target's index).
func TestKeptCutTarget(t *testing.T) {
	pd := &planned{p: &mover.Plan{}}
	pd.p.Selection.Targets = map[int]*mover.TargetTally{
		1: {NoSpace: 3},
	}
	if kept(pd, 1, false) {
		t.Error("target 1, cut entirely, gets a keep entry")
	}
	if !kept(pd, 0, false) {
		t.Error("target 0 gets no keep entry")
	}
	if kept(pd, 0, true) {
		t.Error("target 0 gets a keep entry when nothing fitted")
	}
}
