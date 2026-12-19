package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// When a young file moves: the first window start at or after ctime +
// min_age, by the wall clock of the schedule, also across a DST change;
// the next run once it is old enough.
func TestMovesAt(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip(err)
	}
	s, _ := config.ParseSchedule("02:00-06:00")
	at := func(y int, m time.Month, d, h, min int) time.Time { return time.Date(y, m, d, h, min, 0, 0, berlin) }
	for _, tc := range []struct {
		name     string
		due, now time.Time
		want     time.Time
	}{
		{"old enough", at(2026, 12, 15, 10, 0), at(2026, 12, 15, 19, 0), at(2026, 12, 16, 2, 0)},
		{"due tonight", at(2026, 12, 16, 1, 0), at(2026, 12, 15, 19, 0), at(2026, 12, 16, 2, 0)},
		{"due at the start", at(2026, 12, 16, 2, 0), at(2026, 12, 15, 19, 0), at(2026, 12, 16, 2, 0)},
		{"due in the window", at(2026, 12, 16, 3, 0), at(2026, 12, 15, 19, 0), at(2026, 12, 17, 2, 0)},
		{"two nights", at(2026, 12, 17, 1, 59), at(2026, 12, 15, 19, 0), at(2026, 12, 17, 2, 0)},
		// 29 Mar 2026: 02:00 CET does not exist, the window starts at
		// 03:00 CEST.
		{"spring forward", at(2026, 3, 29, 1, 30), at(2026, 3, 28, 12, 0), at(2026, 3, 29, 3, 0)},
		{"after spring forward", at(2026, 3, 29, 3, 30), at(2026, 3, 28, 12, 0), at(2026, 3, 30, 2, 0)},
		// 25 Oct 2026: the night is an hour longer, the start stays 02:00.
		{"fall back", at(2026, 10, 24, 23, 0), at(2026, 10, 24, 12, 0), at(2026, 10, 25, 2, 0)},
	} {
		if got := movesAt(s, tc.due, tc.now); !got.Equal(tc.want) {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// The words of a verdict: where the bytes are, what the next run does,
// the rule that keeps a file (with its pattern, keep entry or snapshot)
// and when a young file moves.
func TestExplainWords(t *testing.T) {
	now := time.Date(2026, 12, 15, 19, 0, 0, 0, time.Local)
	s, _ := config.ParseSchedule("02:00-06:00")
	cfg := &config.Config{Schedule: s}
	x := &explainer{cfg: cfg, now: now}
	d := config.Dataset{Name: "tank/data", Rules: config.Rules{MinAge: config.Duration(48 * time.Hour), Pinned: []string{"*.db"}}}
	m := &mover.Member{Name: "tank/data", Mountpoint: "/tank/data"}
	file := func(ctime time.Time) *scan.File { return &scan.File{Paths: []string{"a"}, Size: 4 << 20, Ctime: ctime} }

	young := mover.Explained{Member: m, File: file(now.Add(-time.Hour)), SSD: 4 << 20, Action: mover.ActSkip, Reason: mover.SkipYoung}
	v := x.verdict(d, young)
	if got, want := nextText(v), "stays: young, changed Tue 15 Dec 18:00"; got != want {
		t.Errorf("young: %q, want %q", got, want)
	}
	if want := time.Date(2026, 12, 18, 2, 0, 0, 0, time.Local); !v.at.Equal(want) || v.next {
		t.Errorf("young moves at %s (next %v), want %s", v.at, v.next, want)
	}

	// The age, not the ctime: a copy is young from its creation, a
	// written file from its last write; chmod's ctime does not count.
	cp := &scan.File{Paths: []string{"a"}, Size: 4 << 20, Btime: now.Add(-time.Hour), Mtime: now.Add(-72 * time.Hour), Ctime: now.Add(-time.Hour)}
	v = x.verdict(d, mover.Explained{Member: m, File: cp, SSD: 4 << 20, Action: mover.ActSkip, Reason: mover.SkipYoung})
	if got, want := nextText(v), "stays: young, created Tue 15 Dec 18:00"; got != want {
		t.Errorf("copy: %q, want %q", got, want)
	}
	if a := fileAttrs(v); !slices.Contains(a, any("created")) || !slices.Contains(a, any(now.Add(-time.Hour).Format("2006-01-02 15:04-07:00"))) {
		t.Errorf("copy, log attributes: %v", a)
	}
	wr := &scan.File{Paths: []string{"a"}, Size: 4 << 20, Btime: now.Add(-90 * time.Hour), Mtime: now.Add(-47 * time.Hour), Ctime: now.Add(-time.Hour)}
	v = x.verdict(d, mover.Explained{Member: m, File: wr, SSD: 4 << 20, Action: mover.ActSkip, Reason: mover.SkipYoung})
	if got, want := nextText(v), "stays: young, modified Sun 13 Dec 20:00"; got != want {
		t.Errorf("written: %q, want %q", got, want)
	}
	if want := time.Date(2026, 12, 16, 2, 0, 0, 0, time.Local); !v.at.Equal(want) {
		t.Errorf("written moves at %s, want %s", v.at, want)
	}

	move := mover.Explained{Member: m, File: file(now.Add(-72 * time.Hour)), SSD: 1 << 20, HDD: 3 << 20, Action: mover.ActMove, Move: 1 << 20, Partial: true}
	v = x.verdict(d, move)
	if got, want := nextText(v), "moves 1M to the HDDs, Wed 16 Dec 02:00"; got != want {
		t.Errorf("move: %q, want %q", got, want)
	}
	if got, want := where(move), "split: 1M on the SSD (25%), 3M on the HDDs (75%)"; got != want {
		t.Errorf("where: %q, want %q", got, want)
	}

	pinned := mover.Explained{Member: m, File: file(now), HDD: 1 << 20, ToSSD: 1 << 20, Pinned: "*.db"}
	if got, want := nextText(x.verdict(d, pinned)), `brings 1M back to the SSD: pinned by "*.db"`; got != want {
		t.Errorf("pinned on the HDDs: %q, want %q", got, want)
	}
	pinEntry := &mover.KeepEntry{Path: "/tank/data/proj", Pinned: true}
	pinned = mover.Explained{Member: m, File: file(now), HDD: 1 << 20, ToSSD: 1 << 20, Kept: pinEntry, Pin: pinEntry}
	if got, want := nextText(x.verdict(d, pinned)), "brings 1M back to the SSD: pinned by /tank/data/proj"; got != want {
		t.Errorf("pin on the HDDs: %q, want %q", got, want)
	}
	pinned = mover.Explained{Member: m, File: file(now), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipPinned, Pinned: "*.db"}
	if got, want := nextText(x.verdict(d, pinned)), "stays: pinned"; got != want {
		t.Errorf("pinned: %q, want %q", got, want)
	}

	until := time.Date(2026, 12, 20, 10, 0, 0, 0, time.Local)
	kept := mover.Explained{Member: m, File: file(now.Add(-72 * time.Hour)), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipKept,
		Kept: &mover.KeepEntry{Path: "/tank/data/proj", Until: until}}
	v = x.verdict(d, kept)
	if got, want := v.stay, "kept on SSD"; got != want {
		t.Errorf("kept: %q, want %q", got, want)
	}
	if want := time.Date(2026, 12, 21, 2, 0, 0, 0, time.Local); !v.at.Equal(want) {
		t.Errorf("kept moves at %s, want %s", v.at, want)
	}

	// The note line: the exact time, or the last day for a midnight.
	if got, want := extraLines(kept, now), [][2]string{{"kept on SSD", "/tank/data/proj until Sun 20 Dec 10:00"}}; !slices.Equal(got, want) {
		t.Errorf("kept note: %q, want %q", got, want)
	}
	kept.Kept.Until = time.Date(2027, 1, 1, 0, 0, 0, 0, time.Local)
	if got, want := extraLines(kept, now), [][2]string{{"kept on SSD", "/tank/data/proj through Thu 31 Dec"}}; !slices.Equal(got, want) {
		t.Errorf("kept note at midnight: %q, want %q", got, want)
	}

	// A pin: its own word, never moves, the note names the pin.
	pin := mover.Explained{Member: m, File: file(now), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipPinnedOnSSD,
		Kept: &mover.KeepEntry{Path: "/tank/data/db", Pinned: true}}
	if v := x.verdict(d, pin); v.stay != "pinned on SSD" || !v.at.IsZero() || nextText(v) != "stays: pinned on SSD" {
		t.Errorf("pin: %+v %q", v, nextText(v))
	}
	if got, want := extraLines(pin, now), [][2]string{{"pinned on SSD", "/tank/data/db until zfs-tierd unpin"}}; !slices.Equal(got, want) {
		t.Errorf("pin note: %q, want %q", got, want)
	}

	// Kept, but young for longer than the entry: min_age decides.
	kept.File, kept.Kept.Until = file(now), time.Date(2026, 12, 16, 10, 0, 0, 0, time.Local)
	if v := x.verdict(d, kept); !v.at.Equal(time.Date(2026, 12, 18, 2, 0, 0, 0, time.Local)) {
		t.Errorf("kept and young moves at %s, want 18 Dec 02:00", v.at)
	}

	snap := mover.Explained{Member: m, File: file(now), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipSharedSnapshot, SharedWith: "tank/data@daily"}
	if got, want := x.verdict(d, snap).stay, "in snapshot"; got != want {
		t.Errorf("snapshot: %q, want %q", got, want)
	}

	hdd := mover.Explained{Member: m, File: file(now), HDD: 4 << 20}
	if got, want := nextText(x.verdict(d, hdd)), "nothing to move: already on the HDDs"; got != want {
		t.Errorf("on the HDDs: %q, want %q", got, want)
	}
	if got, want := where(mover.Explained{Reason: mover.SkipInMetadata}), "SSD, in metadata"; got != want {
		t.Errorf("in metadata: %q, want %q", got, want)
	}
}

// A directory sums its files: bytes by place, what moves, and the files
// that stay grouped by reason (pattern included), most files first, each
// group with its earliest move.
func TestDirSum(t *testing.T) {
	now := time.Date(2026, 12, 15, 19, 0, 0, 0, time.Local)
	s, _ := config.ParseSchedule("02:00-06:00")
	x := &explainer{cfg: &config.Config{Schedule: s}, now: now}
	d := config.Dataset{Name: "tank/data", Rules: config.Rules{MinAge: config.Duration(24 * time.Hour)}}
	m := &mover.Member{Name: "tank/data", Mountpoint: "/tank/data"}
	f := func(ctime time.Time) *scan.File { return &scan.File{Paths: []string{"a"}, Size: 100, Ctime: ctime} }
	sum := &dirSum{}
	for _, e := range []mover.Explained{
		{Member: m, File: f(now.Add(-time.Hour)), SSD: 100, Action: mover.ActSkip, Reason: mover.SkipYoung},
		{Member: m, File: f(now.Add(-20 * time.Hour)), SSD: 100, Action: mover.ActSkip, Reason: mover.SkipYoung},
		{Member: m, File: f(now), SSD: 100, Action: mover.ActSkip, Reason: mover.SkipPinned, Pinned: "*.db"},
		{Member: m, File: f(now.Add(-48 * time.Hour)), SSD: 100, Action: mover.ActMove, Move: 100},
		{Member: m, File: f(now.Add(-48 * time.Hour)), HDD: 100},
	} {
		sum.add(x.verdict(d, e))
	}
	if sum.files != 5 || sum.ssd != 400 || sum.hdd != 100 || sum.move.Files != 1 || sum.move.Bytes != 100 {
		t.Errorf("sum: %+v", sum)
	}
	order := sum.stayOrder()
	if len(order) != 2 || order[0] != "young" || order[1] != "pinned" {
		t.Fatalf("stays: %q", order)
	}
	// The file changed 20 h ago is old enough at the window start
	// tomorrow 02:00 (24 h after 23:00).
	if g := sum.stays[order[0]]; g.files != 2 || !g.at.Equal(time.Date(2026, 12, 16, 2, 0, 0, 0, time.Local)) {
		t.Errorf("young group: %+v", g)
	}
	if len(sum.list) != 0 {
		t.Error("files listed without --verbose")
	}
}

// One line per reason in the summary of a directory, the run-once word
// as its label: when young files first move, that pinned files and data
// in metadata never move, until when held files stay.
func TestExplainDirLines(t *testing.T) {
	now := time.Date(2026, 12, 15, 19, 0, 0, 0, time.Local)
	s, _ := config.ParseSchedule("02:00-06:00")
	var o bytes.Buffer
	x := &explainer{out: ui.New(&o, &o, false, false, false), cfg: &config.Config{Schedule: s}, now: now}
	d := config.Dataset{Name: "tank/data", Rules: config.Rules{MinAge: config.Duration(24 * time.Hour)}}
	m := &mover.Member{Name: "tank/data", Mountpoint: "/tank/data"}
	f := func(ctime time.Time) *scan.File { return &scan.File{Paths: []string{"a"}, Size: 1 << 20, Ctime: ctime} }
	old := now.Add(-72 * time.Hour)
	sum := &dirSum{}
	for _, e := range []mover.Explained{
		{Member: m, File: f(now.Add(-time.Hour)), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipYoung},
		{Member: m, File: f(now.Add(-20 * time.Hour)), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipYoung},
		{Member: m, File: f(now.Add(-time.Hour)), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipYoung},
		{Member: m, File: f(old), SSD: 3 << 20, Action: mover.ActSkip, Reason: mover.SkipPinned, Pinned: "*.db"},
		{Member: m, File: f(old), Action: mover.ActSkip, Reason: mover.SkipInMetadata},
		{Member: m, File: f(old), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipKept,
			Kept: &mover.KeepEntry{Path: "/tank/data/a", Until: now.Add(48 * time.Hour)}},
		{Member: m, File: f(old), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipKept,
			Kept: &mover.KeepEntry{Path: "/tank/data/b", Until: now.Add(24 * time.Hour)}},
	} {
		sum.add(x.verdict(d, e))
	}
	x.showDir("/tank/data/x", mover.TargetItem{IsDir: true, Member: "tank/data"}, d, sum, newWrites{})
	want := `/tank/data/x/
  files        7, 7M
  where        8M on the SSD, 0B on the HDDs
  next run     nothing to move
  young        3 files, 3M, first move Wed 16 Dec 02:00
  kept on SSD  2 files, 2M, until Thu 17 Dec 02:00 (first)
  in metadata  1 file, never moves
  pinned       1 file, 3M, never moves
  dataset      tank/data
`
	if got := o.String(); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// The verdict of one file: the run-once word, the ctime only for a young
// file, and when it moves.
func TestExplainFileLines(t *testing.T) {
	now := time.Date(2026, 12, 15, 19, 0, 0, 0, time.Local)
	s, _ := config.ParseSchedule("02:00-06:00")
	d := config.Dataset{Name: "tank/data", Rules: config.Rules{MinAge: config.Duration(24 * time.Hour)}}
	m := &mover.Member{Name: "tank/data", Mountpoint: "/tank/data"}
	nw := newWrites{ssb: 1 << 20, recordsize: 128 << 10, known: true}
	for _, tc := range []struct {
		e    mover.Explained
		want string
	}{
		{mover.Explained{Member: m, File: &scan.File{Paths: []string{"a"}, Size: 1 << 20, Ctime: time.Date(2026, 12, 15, 17, 20, 0, 0, time.Local), Blksize: 128 << 10},
			SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipYoung}, `/tank/data/a
  where       SSD, 1M
  next run    stays: young, changed Tue 15 Dec 17:20
  moves       Thu 17 Dec 02:00
  dataset     tank/data
  new writes  SSD
`},
		{mover.Explained{Member: m, File: &scan.File{Paths: []string{"a"}, Size: 1 << 20, Ctime: now.Add(-72 * time.Hour), Blksize: 4 << 20},
			SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipPinned, Pinned: "*.db"}, `/tank/data/a
  where       SSD, 1M
  next run    stays: pinned
  dataset     tank/data
  new writes  HDDs: block size 4M > special_small_blocks 1M
`},
		// A modification time in the future: old at once, said so.
		{mover.Explained{Member: m, File: &scan.File{Paths: []string{"a"}, Size: 1 << 20, Ctime: now.Add(-time.Hour),
			Btime: now.Add(-time.Hour), Mtime: time.Date(2030, 1, 1, 0, 0, 0, 0, time.Local), Blksize: 128 << 10},
			SSD: 1 << 20, Action: mover.ActMove, Move: 1 << 20}, `/tank/data/a
  where       SSD, 1M
  next run    moves 1M to the HDDs, Wed 16 Dec 02:00
  age         modified Tue 1 Jan 2030 00:00, in the future: treated as old
  dataset     tank/data
  new writes  SSD
`},
	} {
		var o bytes.Buffer
		x := &explainer{out: ui.New(&o, &o, false, false, false), cfg: &config.Config{Schedule: s}, now: now}
		x.showFile("/tank/data/a", d, tc.e, nw)
		if got := o.String(); got != tc.want {
			t.Errorf("got\n%s\nwant\n%s", got, tc.want)
		}
	}
}

// A file whose age lies in the future says so in JSON and the log; one
// within mover.FutureSlack does not.
func TestExplainFutureAge(t *testing.T) {
	now := time.Date(2026, 12, 15, 19, 0, 0, 0, time.Local)
	s, _ := config.ParseSchedule("02:00-06:00")
	d := config.Dataset{Name: "tank/data", Rules: config.Rules{MinAge: config.Duration(24 * time.Hour)}}
	m := &mover.Member{Name: "tank/data", Mountpoint: "/tank/data"}
	x := &explainer{cfg: &config.Config{Schedule: s}, now: now, js: newExplainDoc(now)}
	file := func(mtime time.Time) mover.Explained {
		return mover.Explained{Member: m, File: &scan.File{Paths: []string{"a"}, Size: 1 << 20, Ctime: now.Add(-time.Hour),
			Btime: now.Add(-48 * time.Hour), Mtime: mtime}, SSD: 1 << 20, Action: mover.ActMove, Move: 1 << 20}
	}
	future, near := file(now.Add(time.Hour)), file(now.Add(4*time.Minute))
	for _, tc := range []struct {
		e    mover.Explained
		want bool
	}{{future, true}, {near, false}} {
		v := x.verdict(d, tc.e)
		if v.future != tc.want {
			t.Errorf("mtime %s: future %v, want %v", tc.e.File.Mtime, v.future, tc.want)
		}
		if doc := fileDocOf("/tank/data/a", d, v, newWrites{}); doc.AgeFuture != tc.want {
			t.Errorf("mtime %s: age_future %v, want %v", tc.e.File.Mtime, doc.AgeFuture, tc.want)
		}
		a := fileAttrs(v)
		if got := slices.Contains(a, any("age_future")) && slices.Contains(a, any("modified")); got != tc.want {
			t.Errorf("mtime %s: log attributes %v", tc.e.File.Mtime, a)
		}
	}
}

// Where new writes go: the SSD, the HDDs when blocks are larger than
// special_small_blocks (ZFS short sizes), the HDDs when the SSD is full.
func TestNewWritesText(t *testing.T) {
	for _, tc := range []struct {
		n     newWrites
		block uint64
		want  string
	}{
		{newWrites{ssb: 1 << 20, recordsize: 128 << 10, known: true}, 0, "SSD"},
		{newWrites{ssb: 1 << 20, recordsize: 4 << 20, known: true}, 0, "HDDs: recordsize 4M > special_small_blocks 1M"},
		{newWrites{ssb: 512 << 10, recordsize: 128 << 10, known: true}, 16 << 20, "HDDs: block size 16M > special_small_blocks 512K"},
		{newWrites{ssb: 1 << 20, recordsize: 128 << 10, full: true, known: true}, 0, "HDDs: SSD full"},
		{newWrites{}, 0, ""},
	} {
		if got := tc.n.text(tc.block); got != tc.want {
			t.Errorf("%+v %d: %q, want %q", tc.n, tc.block, got, tc.want)
		}
	}
}

// outsideFake is poolFake with the mounts of its filesystems; the
// encrypted tiertest/enc is locked.
func outsideFake(t *testing.T) *zfstest.Fake {
	f := poolFake(t)
	var b strings.Builder
	for _, n := range []string{"tiertest", "tiertest/data", "tiertest/data/own", "tiertest/media", "tiertest/big", "tiertest/big/c",
		"tiertest/enc", "tiertest/nossb", "tiertest/data/subvol-101-disk-0", "tiertest/data/subvol-102-disk-0"} {
		mounted, key := "yes", "-"
		if n == "tiertest/enc" {
			mounted, key = "no", "unavailable"
		}
		for _, p := range [][2]string{{"mountpoint", "/" + n}, {"mounted", mounted}, {"canmount", "on"}, {"keystatus", key}} {
			b.WriteString(n + "\t" + p[0] + "\t" + p[1] + "\t-\n")
		}
	}
	f.On("zfs get -j -p -r -t filesystem mountpoint,mounted,canmount,keystatus tiertest", zfstest.GetJSON(b.String()))
	f.On("zfs get -j -p -r -t filesystem mountpoint,mounted,canmount,keystatus plain",
		zfstest.GetJSON("plain\tmountpoint\t/plain\t-\nplain\tmounted\tyes\t-\nplain\tcanmount\ton\t-\nplain\tkeystatus\t-\t-\n"))
	return f
}

// A path outside every enabled tree says why, with the words of dataset
// add, and the one fix.
func TestExplainOutside(t *testing.T) {
	mi := filepath.Join(t.TempDir(), "mountinfo")
	text := "1 0 0:1 / / rw - ext4 /dev/root rw\n"
	for i, n := range []string{"tiertest", "tiertest/data", "tiertest/data/own", "tiertest/media", "tiertest/big", "tiertest/big/c", "tiertest/nossb", "plain"} {
		text += fmt.Sprintf("%d 1 0:%d / /%s rw - zfs %s rw\n", i+2, i+2, n, n)
	}
	if err := os.WriteFile(mi, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	x := &explainer{log: slog.New(slog.DiscardHandler), c: &zfs.Client{R: outsideFake(t)}, mountinfo: mi,
		cfg: &config.Config{Datasets: []config.Dataset{{Name: "tiertest/gone"}}}}
	for _, tc := range []struct{ path, why, ds, fix string }{
		{"/etc/passwd", "not on ZFS (ext4 at /)", "", ""},
		{"/tiertest/enc/a", "locked", "tiertest/enc", "zfs mount -l tiertest/enc"},
		{"/tiertest/media/a", "not configured", "tiertest/media", "zfs-tierd dataset add tiertest/media"},
		{"/tiertest/data", "not configured", "tiertest/data", "zfs-tierd dataset add tiertest/data"},
		{"/tiertest/nossb/a", "special_small_blocks not set", "tiertest/nossb", "zfs-tierd dataset add tiertest/nossb"},
		{"/tiertest/data/own/a", "special_small_blocks=0: opted out", "tiertest/data/own", ""},
		{"/tiertest/big/c/a", "part of the tree of tiertest/big", "tiertest/big/c", "zfs-tierd dataset add tiertest/big"},
		{"/plain/a", "pool has no special vdev", "plain", ""},
	} {
		r := x.whyOutside(context.Background(), tc.path)
		why, ds, fix := r.why, r.ds, r.fix
		if why != tc.why || ds != tc.ds || fix != tc.fix {
			t.Errorf("%s: %q, %q, %q; want %q, %q, %q", tc.path, why, ds, fix, tc.why, tc.ds, tc.fix)
		}
	}
}

// A path in an unconfigured tree that holds a configured dataset: the
// fix removes that one first, adding the tree alone would overlap.
func TestExplainOutsideOverlap(t *testing.T) {
	mi := filepath.Join(t.TempDir(), "mountinfo")
	text := "1 0 0:1 / / rw - ext4 /dev/root rw\n"
	for i, n := range []string{"tiertest", "tiertest/data", "tiertest/data/subvol-101-disk-0", "tiertest/data/subvol-102-disk-0"} {
		text += fmt.Sprintf("%d 1 0:%d / /%s rw - zfs %s rw\n", i+2, i+2, n, n)
	}
	if err := os.WriteFile(mi, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	var o, e, logs bytes.Buffer
	x := &explainer{log: slog.New(slog.NewTextHandler(&logs, nil)), c: &zfs.Client{R: outsideFake(t)}, mountinfo: mi,
		cfg: &config.Config{Datasets: []config.Dataset{{Name: "tiertest/data/subvol-102-disk-0"}}}}
	const path = "/tiertest/data/subvol-101-disk-0/a"
	r := x.whyOutside(context.Background(), path)
	if r.why != "part of the tree of tiertest/data" || r.fix != "zfs-tierd dataset remove tiertest/data/subvol-102-disk-0" ||
		!slices.Equal(r.then, []string{"zfs-tierd dataset add tiertest/data"}) {
		t.Fatalf("%+v", r)
	}

	x.outside(path, r)
	if want := `fix="zfs-tierd dataset remove tiertest/data/subvol-102-disk-0" fix="zfs-tierd dataset add tiertest/data"`; !strings.Contains(logs.String(), want) {
		t.Errorf("log: want %s in\n%s", want, &logs)
	}
	x.out = ui.New(&o, &e, false, false, false)
	x.outside(path, r)
	want := path + "\n" +
		"  never moved  part of the tree of tiertest/data\n" +
		"  dataset      tiertest/data/subvol-101-disk-0\n" +
		"  fix          zfs-tierd dataset remove tiertest/data/subvol-102-disk-0\n" +
		"               zfs-tierd dataset add tiertest/data\n"
	if o.String() != want {
		t.Errorf("got\n%s\nwant\n%s", &o, want)
	}
	x.js = newExplainDoc(time.Now())
	x.outside(path, r)
	if d := x.js.Paths[0].(explainOutsideDoc); d.Fix == nil ||
		*d.Fix != "zfs-tierd dataset remove tiertest/data/subvol-102-disk-0 && zfs-tierd dataset add tiertest/data" {
		t.Errorf("json: %+v", d)
	}
}

// A path in a disabled dataset names the fix; a path that does not exist
// is no usage error (exit 1).
func TestExplainDisabled(t *testing.T) {
	dir := t.TempDir()
	f := zfstest.New(t)
	f.On("zfs get -j -p mountpoint tiertest/data", zfstest.GetJSON("tiertest/data\tmountpoint\t"+dir+"\t-\n"))
	off := false
	cfg := &config.Config{Datasets: []config.Dataset{{Name: "tiertest/data", Enabled: &off}}}
	c := &zfs.Client{R: f}
	var o, e bytes.Buffer
	x := &explainer{log: slog.New(slog.NewTextHandler(&e, nil)), out: ui.New(&o, &e, false, false, false), c: c, cfg: cfg,
		res: &mover.Resolver{ZFS: c, Datasets: cfg.Datasets, Mountpoints: true}}
	if code := x.explain(context.Background(), dir); code != 0 {
		t.Fatalf("exit %d\n%s", code, &e)
	}
	want := dir + "\n" +
		"  never moved  disabled in the config\n" +
		"  dataset      tiertest/data\n" +
		"  fix          zfs-tierd config set tiertest/data enabled yes\n"
	if o.String() != want {
		t.Errorf("got\n%s\nwant\n%s", o.String(), want)
	}
	if code := x.explain(context.Background(), filepath.Join(dir, "nope")); code != 1 || !strings.Contains(e.String(), "no such file or directory") {
		t.Errorf("missing path: exit %d\n%s", code, &e)
	}
}

// The summary of a mountpoint names its dataset once.
func TestExplainDirHeader(t *testing.T) {
	var o bytes.Buffer
	s, _ := config.ParseSchedule("02:00-06:00")
	x := &explainer{out: ui.New(&o, &o, false, false, false), cfg: &config.Config{Schedule: s}, now: time.Now()}
	x.showDir("/tank/data", mover.TargetItem{Whole: true, IsDir: true, Member: "tank/data"}, config.Dataset{Name: "tank/data"}, &dirSum{}, newWrites{})
	if got := o.String(); !strings.HasPrefix(got, "/tank/data\n") || strings.Count(got, "tank/data") != 2 {
		t.Errorf("got\n%s", got)
	}
}
