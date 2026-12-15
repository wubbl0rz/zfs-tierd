package main

import (
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/scan"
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
	if got, want := nextText(v), "stays on the SSD: younger than min_age (2d)"; got != want {
		t.Errorf("young: %q, want %q", got, want)
	}
	if want := time.Date(2026, 12, 18, 2, 0, 0, 0, time.Local); !v.at.Equal(want) || v.next {
		t.Errorf("young moves at %s (next %v), want %s", v.at, v.next, want)
	}

	move := mover.Explained{Member: m, File: file(now.Add(-72 * time.Hour)), SSD: 1 << 20, HDD: 3 << 20, Action: mover.ActMove, Move: 1 << 20, Partial: true}
	v = x.verdict(d, move)
	if got, want := nextText(v), "moves 1.0 MiB to the HDDs (its SSD part), Wed 16 Dec 02:00"; got != want {
		t.Errorf("move: %q, want %q", got, want)
	}
	if got, want := where(move), "split: 1.0 MiB on the SSD (25%), 3.0 MiB on the HDDs (75%)"; got != want {
		t.Errorf("where: %q, want %q", got, want)
	}

	pinned := mover.Explained{Member: m, File: file(now), HDD: 1 << 20, Back: 1 << 20, Pinned: "*.db"}
	if got, want := nextText(x.verdict(d, pinned)), `brings 1.0 MiB back to the SSD: pinned by "*.db"`; got != want {
		t.Errorf("pinned on the HDDs: %q, want %q", got, want)
	}
	pinned = mover.Explained{Member: m, File: file(now), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipPinned, Pinned: "*.db"}
	if got, want := nextText(x.verdict(d, pinned)), `stays on the SSD: pinned by "*.db"`; got != want {
		t.Errorf("pinned: %q, want %q", got, want)
	}

	until := time.Date(2026, 12, 20, 10, 0, 0, 0, time.Local)
	kept := mover.Explained{Member: m, File: file(now.Add(-72 * time.Hour)), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipKept,
		Kept: &mover.KeepEntry{Path: "/tank/data/proj", Until: until}}
	v = x.verdict(d, kept)
	if got, want := v.stay, "kept by move --target ssd /tank/data/proj"; got != want {
		t.Errorf("kept: %q, want %q", got, want)
	}
	if want := time.Date(2026, 12, 21, 2, 0, 0, 0, time.Local); !v.at.Equal(want) {
		t.Errorf("kept moves at %s, want %s", v.at, want)
	}

	// Kept, but young for longer than the entry: min_age decides.
	kept.File, kept.Kept.Until = file(now), time.Date(2026, 12, 16, 10, 0, 0, 0, time.Local)
	if v := x.verdict(d, kept); !v.at.Equal(time.Date(2026, 12, 18, 2, 0, 0, 0, time.Local)) {
		t.Errorf("kept and young moves at %s, want 18 Dec 02:00", v.at)
	}

	snap := mover.Explained{Member: m, File: file(now), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipSharedSnapshot, SharedWith: "tank/data@daily"}
	if got, want := x.verdict(d, snap).stay, "shared with snapshot tank/data@daily"; got != want {
		t.Errorf("snapshot: %q, want %q", got, want)
	}

	hdd := mover.Explained{Member: m, File: file(now), HDD: 4 << 20}
	if got, want := nextText(x.verdict(d, hdd)), "nothing to move: already on the HDDs"; got != want {
		t.Errorf("on the HDDs: %q, want %q", got, want)
	}
	if got, want := where(mover.Explained{Reason: mover.SkipInMetadata}), "SSD (data in metadata)"; got != want {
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
	if len(order) != 2 || order[0] != "younger than min_age (24h)" || order[1] != `pinned by "*.db"` {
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
