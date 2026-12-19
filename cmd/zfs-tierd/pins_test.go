package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/ui"
)

// pinsTestSrc: tank/data is GUID 7 at /tank/data; stat knows the files
// of idents (inode, btime, dir).
func pinsTestSrc(idents map[string][3]int64) pinsSrc {
	return pinsSrc{
		places: func(context.Context, string) (map[uint64]mover.KeepPlace, error) {
			return map[uint64]mover.KeepPlace{7: {Name: "tank/data", Mountpoint: "/tank/data"}}, nil
		},
		stat: func(path string) (uint64, int64, bool, error) {
			id, ok := idents[path]
			if !ok {
				return 0, 0, false, os.ErrNotExist
			}
			return uint64(id[0]), id[1], id[2] == 1, nil
		},
	}
}

// pins lists the pins first, then the keep entries by date, each with
// where its files were and a status: all on SSD, partly with the share,
// not yet, not found (deleted or another file at the path, also a
// reused inode), not checked yet; the rules.pinned patterns below.
// Expired entries are left out. --json has the same facts.
func TestPins(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	cfg.Datasets[0].Rules.Pinned = []string{"*.iso", "cache/"}
	at := now.Add(-10 * time.Hour)
	placed := func(files int, ssd, hdd uint64) *mover.KeepPlaced {
		return &mover.KeepPlaced{At: at, Files: files, SSD: ssd, HDD: hdd}
	}
	e := func(path string, ino uint64, dir, pinned bool, until time.Time, p *mover.KeepPlaced) mover.KeepEntry {
		return mover.KeepEntry{Dataset: "tank/data", Member: "tank/data", GUID: 7, Path: path, Rel: strings.TrimPrefix(path, "/tank/data/"),
			Inode: ino, Btime: 100, IsDir: dir, Pinned: pinned, Until: until, Placed: p}
	}
	writeKeep(t, cfg, now,
		e("/tank/data/proj", 2, true, false, now.Add(48*time.Hour), placed(3, 3<<20, 0)),
		e("/tank/data/db", 3, true, true, time.Time{}, placed(12, 3<<30, 0)),
		e("/tank/data/vm.img", 4, false, true, time.Time{}, placed(1, 3<<30, 1<<30)),
		e("/tank/data/del", 5, false, true, time.Time{}, placed(1, 1<<20, 0)),
		e("/tank/data/reused", 6, false, true, time.Time{}, nil),
		e("/tank/data/new", 8, false, true, time.Time{}, nil),
		e("/tank/data/cold", 9, false, true, time.Time{}, placed(1, 0, 1<<20)),
		e("/tank/data/swapped", 11, false, true, time.Time{}, placed(1, 1<<20, 0)),
		e("/tank/data/old", 10, false, false, now.Add(-time.Hour), nil))
	src := pinsTestSrc(map[string][3]int64{
		"/tank/data/proj": {2, 100, 1}, "/tank/data/db": {3, 100, 1}, "/tank/data/vm.img": {4, 100, 0},
		"/tank/data/reused": {6, 999, 0}, "/tank/data/new": {8, 100, 0}, "/tank/data/cold": {9, 0, 0},
		"/tank/data/swapped": {12, 100, 0},
	})
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if code := pins(context.Background(), log, ui.New(&buf, &buf, false, false, false), nil, cfg, src, now); code != 0 {
		t.Fatalf("exit %d\n%s", code, &buf)
	}
	want := `TARGET              UNTIL             FILES  ON SSD  ON HDD  STATUS
/tank/data/cold     pinned                1      0B      1M  not yet
/tank/data/db/      pinned               12      3G      0B  all on SSD
/tank/data/del      pinned                -       -       -  not found
/tank/data/new      pinned                -       -       -  not checked yet
/tank/data/reused   pinned                -       -       -  not found
/tank/data/swapped  pinned                -       -       -  not found
/tank/data/vm.img   pinned                1      3G      1G  partly, 75% on SSD
/tank/data/proj/    Fri 18 Dec 02:00      3      3M      0B  all on SSD

placement as of the last run; now: zfs-tierd explain PATH

rules.pinned
DATASET    PINNED
tank/data  *.iso cache/
`
	if got := buf.String(); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}

	buf.Reset()
	var js bytes.Buffer
	if code := pins(context.Background(), log, nil, &js, cfg, src, now); code != 0 {
		t.Fatalf("json: exit %d\n%s", code, &buf)
	}
	var doc struct {
		Entries  []map[string]any `json:"entries"`
		Patterns []struct {
			Dataset string   `json:"dataset"`
			Pinned  []string `json:"pinned"`
		} `json:"patterns"`
	}
	if err := json.Unmarshal(js.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Entries) != 8 || len(doc.Patterns) != 1 || doc.Patterns[0].Pinned[1] != "cache/" {
		t.Fatalf("json: %s", &js)
	}
	first, last := doc.Entries[0], doc.Entries[7]
	if first["kind"] != "pin" || first["status"] != "not_yet" || first["until"] != nil || first["hdd_bytes"] != float64(1<<20) ||
		last["kind"] != "kept" || last["status"] != "on_ssd" || last["moves_at"] != "2026-12-18T02:00:00Z" || last["is_dir"] != true {
		t.Errorf("json entries: %v ... %v", first, last)
	}
	if d := doc.Entries[2]; d["status"] != "not_found" || d["files"] != nil || d["checked"] != nil {
		t.Errorf("json of a gone entry: %v", d)
	}
}

// pins without entries says so and how to pin; a keep list that does not
// parse is an error with the fix (exit 1).
func TestPinsEmpty(t *testing.T) {
	cfg := statusCfg(t)
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	pins(context.Background(), log, ui.New(&buf, &buf, false, false, false), nil, cfg, pinsTestSrc(nil), time.Now())
	if got := buf.String(); !strings.HasPrefix(got, "no pinned or kept paths\n  zfs-tierd pin PATH") ||
		!strings.HasSuffix(got, "rules.pinned: no patterns\n") {
		t.Errorf("got\n%s", got)
	}
	os.WriteFile(cfg.StateDir+"/"+mover.KeepFile, []byte("{nope"), 0o600)
	buf.Reset()
	if code := pins(context.Background(), log, nil, io.Discard, cfg, pinsTestSrc(nil), time.Now()); code != 1 ||
		!strings.Contains(buf.String(), `level=ERROR msg="cannot read the keep list"`) || !strings.Contains(buf.String(), "drops all pins") {
		t.Errorf("corrupt: exit %d\n%s", code, &buf)
	}
}

// unpin removes the pin and a timed keep entry of the same target and
// moves nothing; it names the command that moves them now. A path inside
// a pinned directory, a path without an entry or a wrong path changes
// nothing: an error naming the fix. A pinned path that no longer exists
// is found by its path.
func TestUnpin(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	item := func(arg string, ino uint64, dir bool) mover.TargetItem {
		return mover.TargetItem{Arg: arg, Dataset: "tank/data", Member: "tank/data", GUID: 7, Rel: strings.TrimPrefix(arg, "/tank/data/"),
			Ino: ino, Btime: 100, IsDir: dir}
	}
	items := map[string]mover.TargetItem{
		"/tank/data/proj":     item("/tank/data/proj", 2, true),
		"/tank/data/proj/sub": item("/tank/data/proj/sub", 20, true),
		"/tank/data/free":     item("/tank/data/free", 30, false),
		"/tank/data/kept":     item("/tank/data/kept", 3, false),
	}
	resolve := func(_ context.Context, arg string) (mover.TargetItem, error) {
		if it, ok := items[arg]; ok {
			return it, nil
		}
		return mover.TargetItem{}, &mover.TargetError{Arg: arg, Msg: "no such file or directory"}
	}
	proj := items["/tank/data/proj"].Pin()
	kept := items["/tank/data/kept"].Keep(now.Add(time.Hour))
	gone := item("/tank/data/gone", 4, false).Pin()
	other := item("/tank/data/other", 5, false).Pin()
	writeKeep(t, cfg, now, proj, kept, gone, other)
	src := pinsTestSrc(nil)
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	out := ui.New(&buf, &buf, false, false, false)
	left := func() []string {
		es, _ := mover.LoadKeep(cfg.StateDir)
		var ps []string
		for _, e := range es {
			ps = append(ps, e.Path)
		}
		return ps
	}

	for _, tc := range []struct {
		arg, want string
		code      int
	}{
		{"/tank/data/proj/sub", `level=ERROR msg="/tank/data/proj/sub: inside the pinned or kept /tank/data/proj, nothing changed" fix="zfs-tierd unpin /tank/data/proj"`, 1},
		{"/tank/data/free", `level=ERROR msg="/tank/data/free: not pinned or kept, nothing changed" fix="zfs-tierd pins"`, 1},
		{"/tank/data/nope", `level=ERROR msg="/tank/data/nope: no such file or directory"`, 2},
	} {
		buf.Reset()
		if code := unpin(context.Background(), log, out, cfg, resolve, src, []string{"/tank/data/proj", tc.arg}, now); code != tc.code ||
			!strings.Contains(buf.String(), tc.want) {
			t.Errorf("%s: exit %d\n%s", tc.arg, code, &buf)
		}
		if l := left(); len(l) != 4 {
			t.Fatalf("%s: changed the list: %q", tc.arg, l)
		}
	}

	buf.Reset()
	if code := unpin(context.Background(), log, out, cfg, resolve, src, []string{"/tank/data/proj", "/tank/data/kept", "/tank/data/gone"}, now); code != 0 {
		t.Fatalf("exit %d\n%s", code, &buf)
	}
	want := "/tank/data/proj: pin removed, the nightly runs move it by the rules\n" +
		"/tank/data/kept: keep entry removed, the nightly runs move it by the rules\n" +
		"/tank/data/gone: pin removed, the nightly runs move it by the rules\n" +
		"  zfs-tierd move --to hdd /tank/data/proj /tank/data/kept /tank/data/gone   # moves them now\n"
	if buf.String() != want {
		t.Errorf("got\n%s\nwant\n%s", &buf, want)
	}
	if l := left(); len(l) != 1 || l[0] != "/tank/data/other" {
		t.Errorf("left: %q", l)
	}

	// A keep list that cannot be read: nothing changes, exit 1.
	os.WriteFile(cfg.StateDir+"/"+mover.KeepFile, []byte("{nope"), 0o600)
	buf.Reset()
	if code := unpin(context.Background(), log, out, cfg, resolve, src, []string{"/tank/data/other"}, now); code != 1 ||
		!strings.Contains(buf.String(), "cannot read the keep list: nothing changed") {
		t.Errorf("corrupt list: exit %d\n%s", code, &buf)
	}
}

// pin writes a pin, not an entry until min_age, also with min_age 0; a
// later move --to ssd of the target keeps the pin; move --to hdd removes
// a timed entry. The overview of a pin says it stays.
func TestPinKeep(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.Local)
	sched, _ := config.ParseSchedule("02:00-06:00")
	cfg := &config.Config{StateDir: t.TempDir(), Schedule: sched}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	item := mover.TargetItem{Arg: "/tank/d/proj", Dataset: "tank/d", Member: "tank/d", Ino: 10, Btime: 77, IsDir: true}
	d := config.Dataset{Name: "tank/d"}
	pd := &planned{d: d, p: &mover.Plan{Pool: "tank"}}
	kept := func() []mover.KeepEntry {
		es, _ := mover.LoadKeep(cfg.StateDir)
		return es
	}
	pinT := &mover.Target{To: mover.ToSSD, Items: []mover.TargetItem{item}, Pin: true}
	if code := updateKeep(log, cfg, pinT, pd, false, now, moveArgs{pin: true}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if es := kept(); len(es) != 1 || !es[0].Pinned || !es[0].Until.IsZero() || es[0].Expired(now.AddDate(100, 0, 0)) {
		t.Fatalf("pin: %+v", es)
	}
	d.Rules.MinAge = config.Duration(24 * time.Hour)
	ssd := &mover.Target{To: mover.ToSSD, Items: []mover.TargetItem{item}, Until: now.Add(time.Hour)}
	updateKeep(log, cfg, ssd, &planned{d: d, p: &mover.Plan{}}, false, now, moveArgs{})
	if es := kept(); len(es) != 1 || !es[0].Pinned || !strings.Contains(logs.String(), `msg="already pinned: pin kept"`) {
		t.Fatalf("move --to ssd of a pinned target: %+v\n%s", es, &logs)
	}
	// move --to hdd still ends a timed entry (a pin it refuses before,
	// refusePinned).
	other := mover.TargetItem{Arg: "/tank/d/other", Dataset: "tank/d", Member: "tank/d", Ino: 11, Btime: 78}
	updateKeep(log, cfg, &mover.Target{To: mover.ToSSD, Items: []mover.TargetItem{other}, Until: now.Add(time.Hour)},
		&planned{d: d, p: &mover.Plan{}}, false, now, moveArgs{})
	hdd := &mover.Target{To: mover.ToHDD, Items: []mover.TargetItem{other}}
	updateKeep(log, cfg, hdd, pd, false, now, moveArgs{})
	if es := kept(); len(es) != 1 || !es[0].Pinned {
		t.Fatalf("move --to hdd of a kept target: %+v\n%s", es, &logs)
	}

	var buf bytes.Buffer
	ov := &mover.Plan{Pool: "tank"}
	showOverview(log, ui.New(&buf, &buf, false, false, false), cfg, pinT, []*planned{{d: config.Dataset{Name: "tank/d"}, p: ov}})
	if s := buf.String(); !strings.HasSuffix(s, "\npinned on SSD: stays until zfs-tierd unpin\n") || strings.Contains(s, "min_age") {
		t.Errorf("overview of a pin:\n%s", s)
	}
	// move --to ssd --until of a pinned target: the overview says the
	// pin stays, not until when it is kept (chaos 2026-12-19).
	buf.Reset()
	ssd.Until = time.Now().Add(24 * time.Hour)
	showOverview(log, ui.New(&buf, &buf, false, false, false), cfg, ssd, []*planned{{d: d, p: ov}})
	if s := buf.String(); !strings.HasSuffix(s, "\npinned on SSD: stays until zfs-tierd unpin\n") || strings.Contains(s, "kept on SSD") {
		t.Errorf("overview of move --to ssd of a pin:\n%s", s)
	}
	// Next to a target that is not pinned: one line per dataset.
	d2 := config.Dataset{Name: "tank/e", Rules: d.Rules}
	both := &mover.Target{To: mover.ToSSD, Until: ssd.Until, Items: []mover.TargetItem{item,
		{Arg: "/tank/e/x", Dataset: "tank/e", Member: "tank/e", Ino: 12, Btime: 79}}}
	buf.Reset()
	showOverview(log, ui.New(&buf, &buf, false, false, false), cfg, both, []*planned{{d: d, p: ov}, {d: d2, p: ov}})
	if s := buf.String(); !strings.Contains(s, "\npinned on SSD: tank/d\n") || !strings.Contains(s, "\nkept on SSD until ") ||
		!strings.HasSuffix(s, ": tank/e\n") {
		t.Errorf("overview of a pinned and a kept target:\n%s", s)
	}
	if q := moveQuestion(overview{files: 2, bytes: 2 << 20}, pinT); q != "Move 2 files (2M) to the SSD and pin them?" {
		t.Errorf("question: %q", q)
	}
	if c := moveCommand(moveArgs{pin: true, to: mover.ToSSD, paths: []string{"/tank/d/a b"}}); c != "zfs-tierd pin --yes '/tank/d/a b'" {
		t.Errorf("fix: %q", c)
	}
}

// status shows the pins apart from the timed keep entries: a count,
// every path with -v, in the log too, and in --json.
func TestStatusPinned(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	writeKeep(t, cfg, now,
		mover.KeepEntry{Dataset: "tank/data", Member: "tank/data", Path: "/tank/data/vm", Inode: 2, Until: now.Add(2 * 24 * time.Hour)},
		mover.KeepEntry{Dataset: "tank/data", Member: "tank/data", Path: "/tank/data/db", Inode: 3, Pinned: true},
		mover.KeepEntry{Dataset: "tank/data", Member: "tank/data", Path: "/tank/data/a", Inode: 4, Pinned: true})
	got, _ := runStatusV(t, cfg, fakeSources(), 0, true, now)
	want := `pinned on SSD:  2 paths
                /tank/data/a
                /tank/data/db
kept on SSD:    1 path, until Fri 18 Dec 02:00
                Fri 18 Dec 02:00  /tank/data/vm
`
	if !strings.HasSuffix(got, want) {
		t.Errorf("want at the end:\n%s\ngot:\n%s", want, got)
	}
	var buf bytes.Buffer
	statusWith(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), nil, cfg, fakeSources(), 0, true, now)
	for _, w := range []string{`msg="pinned on SSD" paths=2`, `msg="pinned on SSD" path=/tank/data/db`, `msg="kept on SSD" paths=1`} {
		if !strings.Contains(buf.String(), w) {
			t.Errorf("log lacks %q:\n%s", w, &buf)
		}
	}
	si := gatherStatus(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, fakeSources(), 0, now)
	d := si.doc()
	if len(d.PinnedOnSSD) != 2 || d.PinnedOnSSD[0].Path != "/tank/data/a" || len(d.KeptOnSSD) != 1 {
		t.Errorf("json: pinned %+v kept %+v", d.PinnedOnSSD, d.KeptOnSSD)
	}
}

// pin takes paths, --yes or --dry-run (not both), -v; no --to or --until.
func TestPinFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		err  string
	}{
		{[]string{"pin", "/tank/d/x"}, ""},
		{[]string{"pin", "--yes", "-v", "/tank/d/x", "/tank/d/y"}, ""},
		{[]string{"pin"}, "zfs-tierd: pin needs PATH ..."},
		{[]string{"pin", "--yes", "--dry-run", "/x"}, "zfs-tierd: --yes and --dry-run exclude each other: drop one"},
		{[]string{"pin", "--to", "hdd", "/x"}, "zfs-tierd: flag --to is not valid for pin"},
		{[]string{"pin", "--until", "7d", "/x"}, "zfs-tierd: flag --until is not valid for pin"},
		{[]string{"unpin"}, "zfs-tierd: unpin needs PATH ..."},
		{[]string{"unpin", "--yes", "/x"}, "zfs-tierd: flag --yes is not valid for unpin"},
		{[]string{"pins", "/x"}, `zfs-tierd: pins takes no arguments (got "/x")`},
		{[]string{"pins", "--json"}, ""},
	} {
		_, code, done, _, errs := parse(tc.args...)
		switch {
		case tc.err == "" && (done || code != 0):
			t.Errorf("%v: code %d done %v\n%s", tc.args, code, done, errs)
		case tc.err != "" && (code != 2 || !strings.HasPrefix(errs, tc.err+"\n")):
			t.Errorf("%v: code %d\n%s", tc.args, code, errs)
		}
	}
}
