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

// check --full reports what the plan logs: matches per pinned pattern, a
// path pattern matching nothing, pinned files larger than the special
// class holds for data and future ctimes.
func TestScanFindings(t *testing.T) {
	m := mover.NewMember("/tank/data", "tank/data", "/tank/data")
	m.Fold = true
	now := time.Now()
	m.Tree = scan.TreeOf("/tank/data", 0,
		scan.File{Ino: 1, Paths: []string{"DB/big.sqlite"}, Size: 3 << 30, Ctime: now},
		scan.File{Ino: 2, Paths: []string{"x.TMP"}, Size: 1, Ctime: now.Add(24 * time.Hour)},
	)
	d := config.Dataset{Name: "tank/data", Rules: config.Rules{Pinned: []string{"*.tmp", "db/", "projects/current"}}}
	sp := mover.Special{Size: 2 << 30, Alloc: 0, ReservePct: 25}
	r := &Report{}
	scanFindings(d, "/tank/data", []*mover.Member{m}, sp, r)
	var got []string
	for _, f := range r.Findings {
		got = append(got, f.Level.String()+" "+f.Text())
	}
	all := strings.Join(got, "\n")
	for _, want := range []string{
		`INFO ` + mover.PinnedCountsMsg,
		`"*.tmp": 1, "db/": 1, "projects/current": 0`,
		`WARN pinned pattern "projects/current" matches no file`,
		`WARN ` + mover.PinnedTooBigMsg,
		`WARN ` + mover.FutureCtimeMsg,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in\n%s", want, all)
		}
	}
	if r.Warnings() != 3 || r.Findings[0].Level != slog.LevelInfo {
		t.Errorf("warnings %d\n%s", r.Warnings(), all)
	}
}
