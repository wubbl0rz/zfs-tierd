package mover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// objRunner answers `zdb -ddddd <fs> <obj>` like the first inventory of
// treeRunner: one 4K block on the SSD (vdev 1), born at txg 1.
type objRunner struct {
	*treeRunner
	objCalls int
}

func (r *objRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "zdb" && len(args) == 3 && args[0] == "-ddddd" {
		if _, ok := fakeFS[args[1]]; !ok {
			return nil, fmt.Errorf("zdb: no filesystem %q", args[1])
		}
		r.objCalls++
		return fmt.Appendf(nil, "Dataset %s [ZPL], ID 1\n\n    Object  lvl   iblk   dblk  dsize  dnsize  lsize   %%full  type\n"+
			"%10s    1   128K     4K     4K     512     4K  100.00  ZFS plain file\n\tpath\t/x\nIndirect blocks:\n"+
			"               0 L0 1:1000:1000 1000L/1000P F=1 B=1/1 cksum=0:0:0:0\n\n\t\tsegment [0, 1000) size 4K\n", args[1], args[2]), nil
	}
	return r.treeRunner.Run(ctx, name, args...)
}

// explain gives every file of a directory the verdict of a night's plan,
// and a single file read on its own (zdb -ddddd of that object only, no
// pool-wide inventory) the same verdict.
func TestExplainAgreesWithNight(t *testing.T) {
	const name = "tiertest/a"
	dir := t.TempDir()
	inoMove := write(t, filepath.Join(dir, "sub", "old.bin"), 4096)
	inoPin := write(t, filepath.Join(dir, "sub", "main.db"), 4096)
	write(t, filepath.Join(dir, "other.bin"), 4096)
	registerFS(t, name, dir)
	resp := map[string]string{
		"zpool status -j --json-int tiertest": readFixture(t, "zpool-status-j.json"),
		"zdb -C tiertest":                     readFixture(t, "zdb-C.txt"),
		planPropsCmd + name:                   planPropsOut(name, dir),
		"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + name: treeOut(
			nodeSpec{name, "filesystem", "1048576", "local", "yes", "-", dir, "on"}),
	}
	d := config.Dataset{Name: name, SSDValue: 1 << 20, Rules: config.Rules{Pinned: []string{"*.db"}}}
	newEnv := func() (*Env, *objRunner) {
		r := &objRunner{treeRunner: &treeRunner{resp: resp}}
		env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		env.Now = func() time.Time { return time.Now().Add(time.Hour) }
		return env, r
	}
	ctx := context.Background()

	// The night.
	env, _ := newEnv()
	env.RecordFiles = true
	night, err := env.MakePlan(ctx, d, []string{name})
	if err != nil {
		t.Fatal(err)
	}
	want := map[uint64]string{}
	for _, c := range night.Selection.Move {
		want[c.Ino] = "move"
	}
	for _, o := range night.Selection.SkippedFiles {
		want[o.key.ino] = "skip " + string(o.Reason)
	}
	if want[inoMove] != "move" || want[inoPin] != "skip "+string(SkipPinned) {
		t.Fatalf("night: %v", want)
	}

	// The directory.
	env, _ = newEnv()
	sub := TargetItem{Arg: filepath.Join(dir, "sub"), Dataset: name, Member: name, Rel: "sub", IsDir: true}
	sub.Ino = ino(t, filepath.Join(dir, "sub"))
	got := map[uint64]Explained{}
	if _, err := env.Explain(ctx, d, []string{name}, &Target{Items: []TargetItem{sub}}, func(x Explained) { got[x.File.Ino] = x }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("explained %d files, want the 2 of sub: %+v", len(got), got)
	}
	verdict := func(x Explained) string {
		if x.Action == ActMove {
			return "move"
		}
		return "skip " + x.Reason.Word()
	}
	for ino, x := range got {
		if verdict(x) != want[ino] || x.SSD != 4096 || !x.Placed {
			t.Errorf("dir %s: %s, SSD %d; the night: %s", x.Shown, verdict(x), x.SSD, want[ino])
		}
	}
	if x := got[inoPin]; x.Pinned != "*.db" {
		t.Errorf("pinned by %q, want *.db", x.Pinned)
	}

	// One file: zdb reads only its object.
	for _, f := range []struct {
		rel string
		ino uint64
	}{{"sub/old.bin", inoMove}, {"sub/main.db", inoPin}} {
		env, r := newEnv()
		it := TargetItem{Arg: f.rel, Dataset: name, Member: name, Rel: f.rel, Ino: f.ino}
		x, _, err := env.ExplainFile(ctx, d, []string{name}, it)
		if err != nil {
			t.Fatal(err)
		}
		if verdict(x) != want[f.ino] || x.SSD != 4096 {
			t.Errorf("file %s: %s, SSD %d; the night: %s", f.rel, verdict(x), x.SSD, want[f.ino])
		}
		if r.inv != 0 || r.objCalls != 1 {
			t.Errorf("file %s: %d pool inventories, %d object reads; want 0 and 1", f.rel, r.inv, r.objCalls)
		}
	}
}

// explain of a file with a block-cloned block: with clone_shared move it
// moves, with skip the block stays (block_cloned) and so does the file.
// A block reference table that cannot be read stops explain only with
// skip.
func TestExplainCloneShared(t *testing.T) {
	const name = "tiertest/a"
	dir := t.TempDir()
	inode := write(t, filepath.Join(dir, "clone.bin"), 4096)
	registerFS(t, name, dir)
	for _, tc := range []struct {
		mode     string
		readable bool
		want     string // verdict, or "error"
	}{
		{config.CloneMove, true, "move"},
		{config.CloneSkip, true, "skip " + SkipBlockCloned.Word()},
		{config.CloneMove, false, "move"},
		{config.CloneSkip, false, "error"},
	} {
		resp := map[string]string{
			"zpool status -j --json-int tiertest": readFixture(t, "zpool-status-j.json"),
			"zdb -C tiertest":                     readFixture(t, "zdb-C.txt"),
			planPropsCmd + name:                   planPropsOut(name, dir),
			"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + name: treeOut(
				nodeSpec{name, "filesystem", "1048576", "local", "yes", "-", dir, "on"}),
		}
		if tc.readable {
			// objRunner's one block is at <1:1000>.
			resp["zpool get -Hp -o value bcloneused,bclonesaved tiertest"] = "4096\n4096\n"
			resp["zdb -TTTT tiertest"] = "DVA REFCNT\n1:1000 2\n"
		}
		r := &objRunner{treeRunner: &treeRunner{resp: resp}}
		env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		env.Now = func() time.Time { return time.Now().Add(time.Hour) }
		d := config.Dataset{Name: name, SSDValue: 1 << 20, Rules: config.Rules{CloneShared: tc.mode}}
		it := TargetItem{Arg: "clone.bin", Dataset: name, Member: name, Rel: "clone.bin", Ino: inode}
		x, _, err := env.ExplainFile(context.Background(), d, []string{name}, it)
		got := "error"
		switch {
		case err != nil:
			if !strings.Contains(err.Error(), "block reference table unreadable") {
				t.Errorf("%s readable %v: %v", tc.mode, tc.readable, err)
			}
		case x.Action == ActMove:
			got = "move"
		default:
			got = "skip " + x.Reason.Word()
		}
		if got != tc.want {
			t.Errorf("%s readable %v: %s, want %s (err %v)", tc.mode, tc.readable, got, tc.want, err)
		}
		if wantWhy := tc.want != "move" && tc.want != "error"; err == nil && (x.SharedWhy == SkipBlockCloned) != wantWhy {
			t.Errorf("%s readable %v: shared %d why %q", tc.mode, tc.readable, x.Shared, x.SharedWhy)
		}
	}
}

func ino(t *testing.T, path string) uint64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

// explain resolves a mountpoint as its whole member, and marks paths
// outside every usable tree (not in one, a skipped member) as answers,
// not errors; move keeps both as they were.
func TestResolveForExplain(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	write(t, filepath.Join(outside, "x"), 1)
	const ds = "tank/d"
	r := &treeRunner{resp: map[string]string{
		"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + ds: treeOut(
			nodeSpec{ds, "filesystem", "1048576", "local", "yes", "-", root, "on"},
			nodeSpec{ds + "/locked", "filesystem", "1048576", "inherited from " + ds, "no", "unavailable", filepath.Join(root, "locked"), "on"},
		),
	}}
	ctx := context.Background()
	res := &Resolver{ZFS: &zfs.Client{R: zfstest.Plain(r)}, Datasets: []config.Dataset{{Name: ds}}, Mountpoints: true}
	it, err := res.Path(ctx, root)
	if err != nil || !it.Whole || it.Member != ds || it.Arg != root {
		t.Errorf("mountpoint: %+v %v", it, err)
	}
	write(t, filepath.Join(root, "locked/y"), 1)
	for _, p := range []string{filepath.Join(outside, "x"), filepath.Join(root, "locked/y")} {
		var te *TargetError
		if _, err := res.Path(ctx, p); !errors.As(err, &te) || !te.Outside {
			t.Errorf("%s: %v, want outside", p, err)
		}
	}
	res.Mountpoints = false
	if _, err := res.Path(ctx, root); err == nil {
		t.Error("move: mountpoint accepted")
	}
}
