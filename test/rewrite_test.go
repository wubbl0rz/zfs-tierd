//go:build integration

package test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

// births maps every file (first path) of a dataset to the highest
// physical birth txg of its blocks: any rewrite raises it.
func births(t *testing.T, ds, mp string) map[string]uint64 {
	t.Helper()
	vs := topVdevs(t, itPool(t))
	poolSync(t)
	tree, err := scan.Walk(mp)
	if err != nil {
		t.Fatal(err)
	}
	inv := inventoryOf(t, itPool(t), ds, zfs.SpecialIDs(vs), tree)
	m := map[string]uint64{}
	for ino, f := range tree.Files() {
		for _, e := range inv[ino].Extents {
			m[f.Paths[0]] = max(m[f.Paths[0]], e.Birth)
		}
	}
	return m
}

// mkdirDeep creates n nested directories of 251-byte names below dir
// (step by step: the path passes PATH_MAX) and a file of size bytes in
// the deepest; it returns the relative path of the file.
func mkdirDeep(t *testing.T, dir string, n int, size int) string {
	t.Helper()
	fd, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	var rel []string
	for i := range n {
		name := strings.Repeat("d", 250) + string(rune('a'+i))
		rel = append(rel, name)
		if err := unix.Mkdirat(fd, name, 0o755); err != nil {
			t.Fatal(err)
		}
		nfd, err := unix.Openat(fd, name, unix.O_PATH|unix.O_DIRECTORY, 0)
		unix.Close(fd)
		if err != nil {
			t.Fatal(err)
		}
		fd = nfd
	}
	defer unix.Close(fd)
	f, err := unix.Openat(fd, "deep.bin", unix.O_CREAT|unix.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte(i*13 + 7)
	}
	if _, err := unix.Write(f, buf); err != nil {
		t.Fatal(err)
	}
	unix.Close(f)
	return strings.Join(rel, "/") + "/deep.bin"
}

// A file below a path longer than PATH_MAX (5 KB) is
// scanned, planned and moved like any other: the walk and the rewrite
// resolve it from directory fds.
func TestLongPathMoved(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "e2long")
	rel := mkdirDeep(t, mp, 20, 2*MiB)
	if len(mp)+1+len(rel) <= 4096 {
		t.Fatalf("path only %d bytes", len(mp)+1+len(rel))
	}
	writeRandom(t, mp+"/short.bin", MiB)
	poolSync(t)
	expectPlaces(t, placement(t, ds, mp), map[string]place{rel: onSSD, "short.bin": onSSD})
	r := runOnce(t, config(t, ds, ""))
	if d := r.must(t, "mover done"); d.num("moved.files") != 2 || d.num("skipped.failed") != 0 {
		t.Errorf("mover done: %v", d)
	}
	if strings.Contains(r.raw, "path_too_long") || strings.Contains(r.raw, "ENAMETOOLONG") || strings.Contains(r.raw, "file name too long") {
		t.Errorf("long path reported:\n%s", r.raw)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{rel: onHDD, "short.bin": onHDD})
}

// Between the plan and the rewrite a directory on the
// path of a planned file is swapped for a symlink to a directory
// outside the member (here by the rewrite hook while the file before it
// is rewritten). The rewrite does not follow it (RESOLVE_NO_SYMLINKS):
// the file outside keeps its blocks (birth txg unchanged), the planned
// file is skipped as changed with a warning. A planned file replaced by
// a FIFO is skipped without blocking.
func TestSymlinkSwapRace(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "e17swap")
	_, omp := dataset(t, "e17outside")
	ods := itPool(t) + "/it-e17outside"
	writeRandom(t, omp+"/d/f.bin", 2*MiB)
	writeRandom(t, mp+"/a.bin", MiB)
	writeRandom(t, mp+"/d/f.bin", 2*MiB)
	writeRandom(t, mp+"/fifo.bin", MiB)
	// a.bin first: the oldest mtime is moved first.
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(mp+"/a.bin", old, old); err != nil {
		t.Fatal(err)
	}
	poolSync(t)
	before := births(t, ods, omp)

	hook := rewriteHook(t, fmt.Sprintf(`case "$1" in
*/a.bin)
	mv %[1]q/d %[1]q/d.orig && ln -s %[2]q/d %[1]q/d
	rm -f %[1]q/fifo.bin && mkfifo %[1]q/fifo.bin ;;
esac
`, mp, omp))
	start := time.Now()
	r := cliEnv(t, []string{hook}, nil, "--config", config(t, ds, ""), "--now", "run-once")
	if r.code != 0 {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	if took := time.Since(start); took > time.Minute {
		t.Errorf("run took %v (blocked on the FIFO?)", took)
	}
	w := r.must(t, "file skipped: its path now leads through a symlink or another filesystem (a directory was replaced since the plan)")
	if w.str("level") != "WARN" || w.str("path") != "d/f.bin" {
		t.Errorf("warning %v", w)
	}
	if d := r.must(t, "mover done"); d.num("skipped.changed") != 2 || d.num("skipped.failed") != 0 {
		t.Errorf("mover done: %v", d)
	}
	after := births(t, ods, omp)
	if before["d/f.bin"] == 0 || after["d/f.bin"] != before["d/f.bin"] {
		t.Errorf("file outside the member rewritten: birth %d -> %d", before["d/f.bin"], after["d/f.bin"])
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"a.bin": onHDD, "d.orig/f.bin": onSSD})
}

// The watchdog kills the rewrite child (and what it runs) when a batch
// takes too long: max_seconds 1 + grace (10 s, shortened to 1 s here),
// then the window is closed and the dataset paused; nothing is left
// running.
func TestWatchdogKillsChild(t *testing.T) {
	ds, mp := dataset(t, "wdkill")
	writeRandom(t, mp+"/a.bin", MiB)
	poolSync(t)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("schedule: \"02:00-06:00\"\nbatch:\n  max_seconds: 1\ndatasets:\n  - name: "+ds+"\n    rules:\n      min_age: 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "hook-running")
	hook := rewriteHook(t, fmt.Sprintf("touch %q\nexec sleep 53\n", marker))
	start := time.Now()
	r := cliEnv(t, []string{hook, mover.WatchdogGraceEnv + "=1s"}, nil, "--config", cfg, "--now", "run-once")
	took := time.Since(start)
	if took > 20*time.Second {
		t.Errorf("run took %v", took)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("hook never ran")
	}
	if r.find("zfs rewrite stopped") == nil || !strings.Contains(r.raw, "watchdog") {
		t.Errorf("no watchdog stop:\n%s", r.raw)
	}
	if out, _ := exec.Command("pgrep", "-x", "-f", "sleep 53").Output(); len(out) > 0 {
		t.Errorf("hook still running: %s", out)
		exec.Command("pkill", "-x", "-f", "sleep 53").Run()
	}
	expectClosed(t, ds)
}

// SIGKILL ends a running ZFS_IOC_REWRITE promptly: zfs_rewrite checks
// for signals after every chunk (at most 32 MiB). A 2 GiB file is
// rewritten by the real child (our binary); the context ends after
// 200 ms.
func TestRewriteKilledPromptly(t *testing.T) {
	slow(t)
	ds, mp := dataset(t, "kill")
	writeRandom(t, mp+"/big.bin", 2048*MiB)
	poolSync(t)
	run(t, "zfs", "set", "special_small_blocks=0", ds)
	var st syscall.Stat_t
	if err := syscall.Stat(mp+"/big.bin", &st); err != nil {
		t.Fatal(err)
	}
	req := rewrite.Request{Members: []rewrite.Member{{Path: mp, Dev: st.Dev}}, Files: []rewrite.File{{Rel: "big.bin", Ino: st.Ino}}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	out, err := rewrite.Runner{Exe: bin}.Run(ctx, req)
	took := time.Since(start)
	if err == nil && out[0].Done {
		t.Skipf("the rewrite of 2 GiB finished in %v, before the kill", took)
	}
	if !errors.Is(err, rewrite.ErrKilled) {
		t.Fatalf("err %v outcomes %+v", err, out)
	}
	if took > 3*time.Second {
		t.Errorf("killed rewrite returned after %v", took)
	}
	t.Logf("killed after 200 ms, returned after %v", took)
}

// A rewrite child killed from outside (here kill -9 by the test hook,
// not the OOM killer): an ERROR that names the kill without claiming out
// of memory, the file in flight fails with that cause (no synthetic "no
// child processes"), the file after it is not reached, exit 1, the
// window is closed.
func TestRewriteChildKilledFromOutside(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "childkill")
	writeRandom(t, mp+"/a.bin", MiB)
	writeRandom(t, mp+"/b.bin", MiB)
	poolSync(t)
	hook := rewriteHook(t, "kill -9 $PPID\n")
	r := cliEnv(t, []string{hook}, nil, "--config", config(t, ds, ""), "--now", "run-once")
	if r.code != 1 {
		t.Errorf("exit %d", r.code)
	}
	var killed record
	for _, rec := range r.logs {
		if strings.HasPrefix(rec.msg(), "the rewrite child was killed by SIGKILL") {
			killed = rec
		}
	}
	if killed == nil || killed.str("level") != "ERROR" {
		t.Fatalf("no ERROR about the kill:\n%s", r.raw)
	}
	if strings.Contains(r.raw, "no child processes") || strings.Contains(r.raw, "most likely out of memory") || strings.Contains(r.raw, "OOM killer (signal 9)") {
		t.Errorf("misleading cause:\n%s", r.raw)
	}
	if f := r.must(t, "zfs rewrite failed"); f.num("files") != 1 || !strings.Contains(r.raw, "not finished: the rewrite child was killed by SIGKILL") {
		t.Errorf("failed: %v", f)
	}
	if d := r.must(t, "mover done"); d.num("moved.files") != 0 || d.num("skipped.failed") != 1 {
		t.Errorf("mover done: %v", d)
	}
	expectClosed(t, ds)
}
