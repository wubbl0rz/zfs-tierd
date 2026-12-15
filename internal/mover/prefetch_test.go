package mover

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// poolRunner is a treeRunner whose inventory of a pool lists the files
// of the pool's registered filesystems as they are now: one block of
// the file's size, on the HDDs (vdev 0) for names starting with "hdd",
// on the SSD (vdev 1) otherwise.
type poolRunner struct {
	*treeRunner
	invs []string // pools inventoried, in order
}

func (r *poolRunner) Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error {
	cmd := strings.Join(append([]string{name}, args...), " ")
	if !isInventory(cmd) {
		return r.treeRunner.Stream(ctx, fn, name, args...)
	}
	pool := args[len(args)-1]
	r.invs = append(r.invs, pool)
	var blocks []fakeBlock
	for fs, dir := range fakeFS {
		if fs != pool && !strings.HasPrefix(fs, pool+"/") {
			continue
		}
		tree, err := scan.Walk(dir)
		if err != nil {
			return err
		}
		for ino, f := range tree.Files() {
			vdev := 1
			if strings.HasPrefix(filepath.Base(f.Paths[0]), "hdd") {
				vdev = 0
			}
			if f.Size > 0 {
				blocks = append(blocks, fakeBlock{fs, ino, 0, vdev, uint64(f.Size+4095) &^ 4095, 1})
			}
		}
	}
	return fn(strings.NewReader(bbbbbOut(blocks...)))
}

// Planning every pool up front (Prefetch, as a run does for its total)
// selects the same files in the same order as planning pool by pool
// when each dataset's turn comes, and its estimate is what the
// selection then moves.
func TestPrefetchSameSelection(t *testing.T) {
	status := readFixture(t, "zpool-status-j.json")
	zdbC := readFixture(t, "zdb-C.txt")
	resp := map[string]string{}
	for _, pool := range []string{"tiertest", "other"} {
		resp["zpool status -j --json-int "+pool] = strings.ReplaceAll(status, "tiertest", pool)
		resp["zdb -C "+pool] = strings.ReplaceAll(zdbC, "tiertest", pool)
	}
	names := []string{"tiertest/a", "other/x", "tiertest/b", "other/off"}
	var ds []config.Dataset
	base := time.Now().Add(-48 * time.Hour)
	for i, name := range names {
		dir := t.TempDir()
		for j, f := range []struct {
			name string
			size int
		}{{"big.bin", 64 << 10}, {"small.bin", 1024}, {"keep/pin.bin", 16 << 10}, {"hdd.bin", 32 << 10},
			{"mid.bin", 24 << 10}, {"sub/old.bin", 8 << 10}} {
			p := filepath.Join(dir, f.name)
			write(t, p, f.size+i*4096)
			// Distinct mtimes, not in name order: the selection sorts by them.
			mt := base.Add(time.Duration((j*7+i*3)%11) * time.Minute)
			if err := os.Chtimes(p, mt, mt); err != nil {
				t.Fatal(err)
			}
		}
		registerFS(t, name, dir)
		resp[planPropsCmd+name] = planPropsOut(name, dir)
		resp["zfs get -j -p -r -t filesystem,volume "+strings.Join(zfs.TreePropNames, ",")+" "+name] = treeOut(
			nodeSpec{name, "filesystem", "1048576", "local", "yes", "-", dir, "on"})
		d := config.Dataset{Name: name, SSDValue: 1 << 20,
			Rules: config.Rules{MinSize: 4096, Pinned: []string{"keep/**"}}}
		if name == "other/off" {
			d.Enabled = new(bool)
		}
		ds = append(ds, d)
	}
	now := time.Now().Add(time.Hour)
	newEnv := func() (*Env, *poolRunner) {
		r := &poolRunner{treeRunner: &treeRunner{resp: resp}}
		env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		env.Now = func() time.Time { return now }
		env.Datasets = ds
		return env, r
	}
	// What a plan selected, in order.
	shape := func(p *Plan) string {
		var b strings.Builder
		for _, c := range p.Selection.Move {
			fmt.Fprintf(&b, "move %s %d\n", c.rel(), c.Bytes)
		}
		for _, c := range p.Selection.Correct {
			fmt.Fprintf(&b, "correct %s %d\n", c.rel(), c.Bytes)
		}
		reasons := make([]string, 0, len(p.Selection.Skipped))
		for r, n := range p.Selection.Skipped {
			reasons = append(reasons, fmt.Sprintf("skip %s %d %d", r, n.Files, n.Bytes))
		}
		slices.Sort(reasons)
		b.WriteString(strings.Join(reasons, "\n"))
		return b.String()
	}
	ctx := context.Background()
	enabled := ds[:3]

	// Today: each dataset planned when its turn comes.
	before, rb := newEnv()
	want := map[string]string{}
	for _, d := range enabled {
		p, err := before.MakePlan(ctx, d, names)
		if err != nil {
			t.Fatal(d.Name, err)
		}
		want[d.Name] = shape(p)
		if len(p.Selection.Move) == 0 {
			t.Fatalf("%s moves nothing: the test shows nothing", d.Name)
		}
	}

	after, ra := newEnv()
	after.Prefetch(ctx, "tiertest", names)
	after.Prefetch(ctx, "other", names)
	if !slices.Equal(ra.invs, []string{"tiertest", "other"}) {
		t.Fatalf("inventories up front: %v", ra.invs)
	}
	est := map[string]uint64{}
	for _, d := range enabled {
		b, ok := after.Estimate(d.Name, false)
		if !ok {
			t.Fatalf("%s: no estimate", d.Name)
		}
		est[d.Name] = b
	}
	if _, ok := after.Estimate("other/off", false); ok {
		t.Errorf("estimate of a disabled dataset")
	}
	for _, d := range enabled {
		p, err := after.MakePlan(ctx, d, names)
		if err != nil {
			t.Fatal(d.Name, err)
		}
		if got := shape(p); got != want[d.Name] {
			t.Errorf("%s selected\n%s\nwant\n%s", d.Name, got, want[d.Name])
		}
		if b := Bytes(p.Selection.Move); est[d.Name] != b {
			t.Errorf("%s: estimate %d, moves %d", d.Name, est[d.Name], b)
		}
	}
	if !slices.Equal(ra.invs, rb.invs) {
		t.Errorf("inventories %v, before %v", ra.invs, rb.invs)
	}
}
