package check

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/scan"
)

// check --full reports what the plan logs: name patterns that match nothing, a
// path pattern matching nothing, pinned files larger than the special
// class holds for data and files created or modified in the future (a
// ctime there alone does not count).
func TestScanFindings(t *testing.T) {
	m := mover.NewMember("/tank/data", "tank/data", "/tank/data")
	m.Fold = true
	now := time.Now()
	m.Tree = scan.TreeOf("/tank/data", 0,
		scan.File{Ino: 1, Paths: []string{"DB/big.sqlite"}, Size: 3 << 30, Ctime: now},
		scan.File{Ino: 2, Paths: []string{"x.TMP"}, Size: 1, Ctime: now.Add(24 * time.Hour)},
		scan.File{Ino: 3, Paths: []string{"chmod"}, Size: 1, Btime: now.Add(-time.Hour), Mtime: now.Add(-time.Hour), Ctime: now.Add(24 * time.Hour)},
		scan.File{Ino: 4, Paths: []string{"touched"}, Size: 1, Btime: now.Add(-time.Hour), Mtime: now.Add(24 * time.Hour), Ctime: now},
	)
	d := config.Dataset{Name: "tank/data", Rules: config.Rules{Pinned: []string{"*.tmp", "db/", "projects/current", "*.part"}}}
	sp := mover.Special{Size: 2 << 30, Alloc: 0, ReservePct: 25}
	r := &Report{}
	scanFindings(d, "/tank/data", []*mover.Member{m}, sp, nil, r)
	var got []string
	for _, f := range r.Findings {
		got = append(got, f.Level.String()+" "+f.Text())
	}
	all := strings.Join(got, "\n")
	for _, want := range []string{
		`INFO pinned "*.part" matches no file`,
		`WARN pinned pattern "projects/current" matches no file`,
		`WARN ` + mover.PinnedTooBigMsg,
		`WARN ` + mover.FutureAgeMsg,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in\n%s", want, all)
		}
	}
	if !strings.Contains(all, mover.FutureAgeMsg+": 2 files (") || !strings.Contains(all, "touched") || strings.Contains(all, "chmod") {
		t.Errorf("future:\n%s", all)
	}
	if r.Warnings() != 3 || r.Findings[0].Level != slog.LevelInfo || !r.Findings[0].Note {
		t.Errorf("warnings %d\n%s", r.Warnings(), all)
	}
}

// Pins count as pinned bytes in check --full like in every plan: a
// pinned file no pattern matches can make the pinned files not fit;
// a file both pinned and matched counts once.
func TestScanFindingsCountsPins(t *testing.T) {
	m := mover.NewMember("/tank/data", "tank/data", "/tank/data")
	m.GUID = 7
	now := time.Now()
	m.Tree = scan.TreeOf("/tank/data", 0,
		scan.File{Ino: 9, Paths: []string{"vm/disk.raw"}, Size: 1 << 30, Ctime: now},
		scan.File{Ino: 10, Paths: []string{"a.tmp"}, Size: 3 << 29, Ctime: now},
		scan.File{Ino: 11, Paths: []string{"other"}, Size: 5 << 30, Ctime: now},
	)
	d := config.Dataset{Name: "tank/data", Rules: config.Rules{Pinned: []string{"*.tmp"}}}
	sp := mover.Special{Size: 4 << 30, ReservePct: 25} // room 3 GiB
	pin := func(ino uint64) mover.KeepEntry {
		return mover.KeepEntry{Dataset: "tank/data", Member: "tank/old", GUID: 7, Inode: ino, Pinned: true}
	}
	fits := func(keep []mover.KeepEntry) bool {
		r := &Report{}
		scanFindings(d, "/tank/data", []*mover.Member{m}, sp, keep, r)
		for _, f := range r.Findings {
			if strings.Contains(f.Text(), mover.PinnedTooBigMsg) {
				return false
			}
		}
		return true
	}
	if !fits(nil) || !fits([]mover.KeepEntry{pin(9), pin(10)}) {
		t.Error("1 GiB pin + 1.5 GiB pattern (also pinned) in 3 GiB: want no warning")
	}
	if fits([]mover.KeepEntry{pin(9), pin(11)}) {
		t.Errorf("pins (renamed member, by GUID) of 6 GiB + 1.5 GiB pattern in 3 GiB: want %q", mover.PinnedTooBigMsg)
	}
}
