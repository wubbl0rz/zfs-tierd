//go:build integration

package test

import (
	"fmt"
	"maps"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/mover"
)

// A 64 GiB sparse file with 2 MiB of data is moved by its extents: at
// most 2 windows (129 if moved by its apparent size), reported as 2 MiB
// moved.
func TestSparseFile(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "sparse")
	f, err := os.Create(mp + "/sparse.img")
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, MiB)
	for i := range data {
		data[i] = byte(i*7 + 1)
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(data, 40<<30); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(64 << 30); err != nil {
		t.Fatal(err)
	}
	f.Close()
	poolSync(t)
	cfg := config(t, ds, "")

	dr := cli(t, nil, "--config", cfg, "run-once", "--dry-run")
	if p := dr.must(t, "plan"); p.num("move.files") != 1 || p.str("move.bytes") != "2.0 MiB" || p.num("move.partial") != 1 {
		t.Errorf("dry run plan: %v", p)
	}
	r := runOnce(t, cfg)
	done := r.must(t, "mover done")
	if done.num("windows.count") > 2 || done.num("windows.count") == 0 || done.str("moved.bytes") != "2.0 MiB" {
		t.Errorf("mover done: %v", done)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"sparse.img": onHDD})
}

// Files of a few bytes have no data block: with compression ZFS keeps
// the data inside the block pointer (embedded), with the metadata. The
// plan counts them as in_metadata, not empty files or files of holes
// only; nothing of them is rewritten.
func TestInMetadata(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "inmeta", "-o", "compression=lz4")
	for name, data := range map[string]string{"a.txt": "abc\n", "b.txt": "nineteen bytes here"} {
		if err := os.WriteFile(mp+"/"+name, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(mp+"/empty", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(mp + "/holes.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(MiB); err != nil {
		t.Fatal(err)
	}
	f.Close()
	writeRandom(t, mp+"/big.bin", MiB)
	poolSync(t)
	cfg := config(t, ds, "")

	dr := cli(t, nil, "--config", cfg, "run-once", "--dry-run")
	p := dr.must(t, "plan")
	if p.num("skipped.in_metadata") != 2 || p.num("move.files") != 1 {
		t.Errorf("dry run plan: %v", p)
	}
	r := runOnce(t, cfg)
	if p := r.must(t, "plan"); p.num("skipped.in_metadata") != 2 {
		t.Errorf("run-once plan: %v", p)
	}
	if done := r.must(t, "mover done"); done.str("moved.bytes") != "1.0 MiB" {
		t.Errorf("mover done: %v", done)
	}
}

// Directory patterns (trailing "/", a directory named
// without wildcards), case folding on casesensitivity=mixed, counts per
// pattern and a warning for a path pattern matching nothing – in
// check --full, dry run and run-once alike; "./" is a config error.
func TestPinnedPatterns(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "pinned", "-o", "casesensitivity=mixed")
	writeRandom(t, mp+"/x/cache/a.bin", MiB)
	writeRandom(t, mp+"/projects/current/deep/p.bin", MiB)
	writeRandom(t, mp+"/BIG.TMP", MiB)
	writeRandom(t, mp+"/other.bin", MiB)
	poolSync(t)
	cfg := config(t, ds, "    rules:\n      pinned: [\"cache/\", \"projects/current\", \"*.tmp\", \"missing/dir/\"]\n")
	const counts = `"cache/": 1, "projects/current": 1, "*.tmp": 1, "missing/dir/": 0`

	expect := func(name string, r result) {
		t.Helper()
		var c record
		for _, l := range r.logs {
			if l.str("matches") != "" && strings.HasPrefix(l.msg(), mover.PinnedCountsMsg) {
				c = l
			}
		}
		if c == nil || c.str("matches") != counts || c.str("level") != "INFO" {
			t.Errorf("%s: counts %v\n%s", name, c, r.raw)
		}
		found := false
		for _, l := range r.logs {
			if l.str("level") == "WARN" && l.str("pattern") == "missing/dir/" && strings.Contains(l.msg(), "matches no file") {
				found = true
			}
			if l.str("level") == "WARN" && l.str("pattern") != "" && l.str("pattern") != "missing/dir/" {
				t.Errorf("%s: unexpected warning %v", name, l)
			}
		}
		if !found {
			t.Errorf("%s: no warning for missing/dir/:\n%s", name, r.raw)
		}
	}
	chk := cli(t, nil, "--config", cfg, "check", "--full")
	expect("check --full", chk)
	dr := cli(t, nil, "--config", cfg, "run-once", "--dry-run")
	expect("dry run", dr)
	if p := dr.must(t, "plan"); p.num("move.files") != 1 || !strings.HasPrefix(p.str("skipped.pinned"), "3 ") {
		t.Errorf("plan: %v", p)
	}
	expect("run-once", runOnce(t, cfg))
	expectPlaces(t, placement(t, ds, mp), map[string]place{
		"x/cache/a.bin":               onSSD,
		"projects/current/deep/p.bin": onSSD,
		"BIG.TMP":                     onSSD,
		"other.bin":                   onHDD,
	})

	bad := config(t, ds, "    rules:\n      pinned: [\"./projects/**\"]\n")
	r := cli(t, nil, "--config", bad, "check")
	if r.code == 0 || !strings.Contains(r.raw, `no \"./\"`) {
		t.Errorf("./ pattern: exit %d\n%s", r.code, r.raw)
	}
}

// fuseHang mounts a FUSE filesystem on dir whose server never answers
// (not even INIT): every access to it blocks, like a hard NFS mount whose
// server is gone. The returned func aborts the connection (blocked calls
// fail with ENOTCONN) and unmounts it.
func fuseHang(t *testing.T, dir string) func() {
	t.Helper()
	fd, err := unix.Open("/dev/fuse", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("no /dev/fuse: %v", err)
	}
	opts := fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0", fd)
	if err := unix.Mount("zfs-tierd-hang", dir, "fuse.hang", unix.MS_NOSUID|unix.MS_NODEV, opts); err != nil {
		unix.Close(fd)
		t.Skipf("cannot mount fuse: %v", err)
	}
	var done atomic.Bool
	release := func() {
		if done.Swap(true) {
			return
		}
		unix.Close(fd) // aborts the connection
		if err := unix.Unmount(dir, unix.MNT_DETACH); err != nil {
			t.Errorf("unmount %s: %v", dir, err)
		}
	}
	t.Cleanup(release)
	return release
}

// A mount inside the tree whose server hangs (here a FUSE mount that
// never answers) does not hang the directory scan: it is skipped by its
// path from the mount table, never stat()ed (an lstat() would block for
// good).
func TestHungMountInTree(t *testing.T) {
	slow(t)
	ds, mp := dataset(t, "hungmount")
	writeRandom(t, mp+"/a.bin", 2*MiB)
	if err := os.Mkdir(mp+"/nfs", 0o755); err != nil {
		t.Fatal(err)
	}
	poolSync(t)
	release := fuseHang(t, mp+"/nfs")
	cfg := config(t, ds, "")

	// A hang would block for good: after a minute the connection is
	// aborted, which unblocks the command, and the test fails.
	var hung atomic.Bool
	timer := time.AfterFunc(time.Minute, func() { hung.Store(true); release() })
	defer timer.Stop()
	start := time.Now()
	dr := cli(t, nil, "--config", cfg, "run-once", "--dry-run")
	r := runOnce(t, cfg)
	if hung.Load() {
		t.Fatalf("dry run/run-once hung on the FUSE mount (aborted after %v)", time.Since(start).Round(time.Second))
	}
	if p := dr.must(t, "plan"); p.num("move.files") != 1 {
		t.Errorf("plan: %v", p)
	}
	if d := r.must(t, "mover done"); d.num("moved.files") != 1 {
		t.Errorf("mover done: %v", d)
	}
}

// A hung mount over a member's mountpoint (child c) and over the
// mountpoint of member p, which hides its child p/inner too. The mount
// identity check resolves the paths in the mount table and never
// stat()s them (an lstat on a dead hard NFS mount hangs dry run,
// run-once and check); the three members are skipped, the root moves.
func TestHungMountOverMember(t *testing.T) {
	slow(t)
	ds, mp := dataset(t, "e10m")
	for _, c := range []string{"c", "p", "p/inner"} {
		run(t, "zfs", "create", ds+"/"+c)
		writeRandom(t, mp+"/"+c+"/f.bin", 2*MiB)
	}
	writeRandom(t, mp+"/a.bin", 2*MiB)
	poolSync(t)
	rc := fuseHang(t, mp+"/c")
	rp := fuseHang(t, mp+"/p")
	cfg := config(t, ds, "")

	var hung atomic.Bool
	timer := time.AfterFunc(time.Minute, func() { hung.Store(true); rc(); rp() })
	defer timer.Stop()
	start := time.Now()
	dr := cli(t, nil, "--config", cfg, "run-once", "--dry-run")
	ck := cli(t, nil, "--config", cfg, "check")
	r := runOnce(t, cfg)
	if hung.Load() {
		t.Fatalf("dry run/check/run-once hung on the FUSE mounts (aborted after %v)", time.Since(start).Round(time.Second))
	}
	want := map[string]string{
		ds + "/c":       "mountpoint " + mp + "/c shows zfs-tierd-hang (fuse.hang)",
		ds + "/p":       "mountpoint " + mp + "/p shows zfs-tierd-hang (fuse.hang)",
		ds + "/p/inner": "mountpoint " + mp + "/p/inner shows zfs-tierd-hang (fuse.hang) mounted on " + mp + "/p",
	}
	for _, res := range []result{dr, r} {
		got := map[string]string{}
		for _, l := range res.logs {
			if l.msg() == "tree member skipped" {
				got[l.str("member")] = l.str("reason")
			}
		}
		if !maps.Equal(got, want) {
			t.Errorf("skipped members %v, want %v", got, want)
		}
	}
	if p := dr.must(t, "plan"); p.num("move.files") != 1 {
		t.Errorf("plan: %v", p)
	}
	if d := r.must(t, "mover done"); d.num("moved.files") != 1 {
		t.Errorf("mover done: %v", d)
	}
	if !strings.Contains(ck.raw, want[ds+"/p/inner"]) {
		t.Errorf("check does not name the hidden member:\n%s", ck.raw)
	}
}
