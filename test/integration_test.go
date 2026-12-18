//go:build integration

package test

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const MiB = 1 << 20

func sha(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	io.Copy(h, f)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Rules, hard links, embedded files, dry run, second run.
func TestBasics(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "basics")
	writeRandom(t, mp+"/a.bin", 3*MiB)
	writeRandom(t, mp+"/sub/b.bin", 5*MiB)
	writeRandom(t, mp+"/keep/pinned.bin", 2*MiB)
	writeRandom(t, mp+"/sub/x.tmp", MiB)
	if err := os.Link(mp+"/a.bin", mp+"/sub/a-link.bin"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(mp+"/tiny.txt", []byte("tiny"), 0o644)
	sums := map[string]string{"a.bin": sha(t, mp+"/a.bin"), "sub/b.bin": sha(t, mp+"/sub/b.bin")}
	poolSync(t)
	cfg := config(t, ds, "    rules:\n      pinned: [\"keep/**\", \"*.tmp\"]\n")

	// dry run changes nothing.
	before := placement(t, ds, mp)
	dr := cli(t, nil, "--config", cfg, "run-once", "--dry-run")
	if dr.code != 0 {
		t.Fatalf("dry run: %s", dr.raw)
	}
	plan := dr.must(t, "plan")
	if plan.num("move.files") != 2 { // a.bin (+link, one inode), sub/b.bin
		t.Errorf("dry run plan: %v", plan)
	}
	if after := placement(t, ds, mp); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("dry run changed placement: %v -> %v", before, after)
	}

	r := runOnce(t, cfg)
	if done := r.must(t, "mover done"); done.num("moved.files") != 2 {
		t.Errorf("mover done: %v", done)
	}
	got := placement(t, ds, mp)
	expectPlaces(t, got, map[string]place{
		"a.bin":           onHDD,
		"sub/b.bin":       onHDD,
		"keep/pinned.bin": onSSD,
		"sub/x.tmp":       onSSD,
		"tiny.txt":        embedded,
	})
	for p, s := range sums {
		if sha(t, mp+"/"+p) != s {
			t.Errorf("%s: content changed", p)
		}
	}
	if v, src := prop(t, ds, "special_small_blocks"); v != "1048576" || src != "local" {
		t.Errorf("special_small_blocks after run: %s %s", v, src)
	}

	// Second run: nothing left to move, no window opened.
	r = runOnce(t, cfg)
	if p := r.must(t, "plan"); p.num("move.files") != 0 || p.num("already_on_hdd") != 2 {
		t.Errorf("second run plan: %v", p)
	}
	if d := r.must(t, "mover done"); d.num("windows.count") != 0 {
		t.Errorf("second run opened windows: %v", d)
	}
}

// Files open for writing or running as a program are skipped – also from
// another mount namespace (like an LXC container). Files open for reading
// are moved.
func TestOpenFiles(t *testing.T) {
	ds, mp := dataset(t, "open")
	for _, f := range []string{"w.bin", "ns.bin", "r.bin"} {
		writeRandom(t, mp+"/"+f, 2*MiB)
	}
	sum := sha(t, mp+"/r.bin")
	poolSync(t)
	hold(t, ">>", mp+"/w.bin", "")
	hold(t, ">>", mp+"/ns.bin", "/mnt/zfs-tierd-it-container")
	hold(t, "<", mp+"/r.bin", "")
	// A running program: the kernel refuses to open it for writing
	// (ETXTBSY), so zfs rewrite would fail on it (seen with the
	// busybox of a running LXC container). The program is a copy of the
	// test binary: a copy of a multi-call binary such as /bin/sleep may
	// not run under another name.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run(t, "cp", self, mp+"/prog")
	poolSync(t)
	prog := exec.Command(mp + "/prog")
	prog.Env = append(os.Environ(), idleEnv+"=1")
	out, err := prog.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := prog.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { prog.Process.Kill(); prog.Wait() })
	if line, _ := bufio.NewReader(out).ReadString('\n'); strings.TrimSpace(line) != "ready" {
		t.Fatalf("prog did not start: %q", line)
	}

	r := runOnce(t, config(t, ds, ""))
	// Without a running prog the check below would only report a
	// misplaced file.
	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", prog.Process.Pid)); err != nil || exe != mp+"/prog" {
		t.Fatalf("prog is not running during the run: exe %q, %v", exe, err)
	}
	// The writers and the running program (rewrite.Running) are seen by
	// the probe at plan time, so the dry run plans the same.
	if p := r.must(t, "plan"); !strings.HasPrefix(p.str("skipped.open_for_writing"), "3 ") {
		t.Errorf("plan: %v", p)
	}
	if d := r.must(t, "mover done"); d.num("skipped.open_for_writing") != 0 || d.num("skipped.failed") != 0 {
		t.Errorf("mover done: %v", d)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"w.bin": onSSD, "ns.bin": onSSD, "r.bin": onHDD, "prog": onSSD})
	if sha(t, mp+"/r.bin") != sum {
		t.Error("r.bin content changed")
	}
}

// idleEnv makes the test binary a program that only keeps running.
const idleEnv = "ZFS_TIERD_IT_IDLE"

// idle is the helper process of TestOpenFiles.
func idle() {
	fmt.Println("ready")
	for {
		time.Sleep(time.Hour)
	}
}

// Writes of other processes during the windows land on the HDDs; the
// correction run brings them back.
func TestForeignWritesCorrected(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "foreign")
	writeRandom(t, mp+"/big.bin", 400*MiB)
	poolSync(t)

	var (
		wg      sync.WaitGroup
		stop    = make(chan struct{})
		started atomic.Bool
		n       atomic.Int32
	)
	writer := func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			writeRandom(t, fmt.Sprintf("%s/foreign/f%04d.bin", mp, i), 256<<10)
			n.Add(1)
			time.Sleep(50 * time.Millisecond)
		}
	}
	r := cli(t, func(rec record, _ *os.Process) {
		if rec.msg() == "plan" && !started.Swap(true) {
			wg.Add(1)
			go writer()
		}
		if rec.msg() == "mover done" && started.Load() {
			close(stop)
		}
	}, "--config", config(t, ds, ""), "--now", "run-once")
	if started.Load() {
		select {
		case <-stop:
		default:
			close(stop)
		}
	}
	wg.Wait()
	if r.code != 0 {
		t.Fatalf("run-once: %s", r.raw)
	}
	done := r.must(t, "mover done")
	if done.num("windows.count") < 5 || done.num("to_ssd.files") == 0 {
		t.Fatalf("expected several windows and corrections: %v", done)
	}
	got := placement(t, ds, mp)
	bad := 0
	for p, pl := range got {
		if strings.HasPrefix(p, "foreign/") && pl != onSSD {
			t.Errorf("%s: %s", p, pl)
			bad++
		}
	}
	if got["big.bin"] != onHDD {
		t.Errorf("big.bin: %s", got["big.bin"])
	}
	t.Logf("%d foreign files written, %d windows, %d corrected, %d misplaced", n.Load(),
		done.num("windows.count"), done.num("to_ssd.files"), bad)
}

// SIGTERM mid-run closes the window; the next run moves only the rest.
func TestSigtermAndResume(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "sigterm")
	writeRandom(t, mp+"/huge.bin", 300*MiB)
	poolSync(t)
	cfg := config(t, ds, "")
	var once sync.Once
	r := cli(t, func(rec record, p *os.Process) {
		if rec.msg() == "batch done" {
			once.Do(func() { p.Signal(syscall.SIGTERM) })
		}
	}, "--config", cfg, "--now", "run-once")
	if d := r.must(t, "mover done"); d.str("stopped") != "interrupted" {
		t.Fatalf("mover done: %v", d)
	}
	// A deliberate stop: 128 + SIGTERM, one WARN, no ERROR.
	if s := r.must(t, "stopped by signal"); r.code != 143 || s.str("level") != "WARN" || s.str("signal") != "SIGTERM" {
		t.Errorf("exit %d, %v", r.code, s)
	}
	for _, rec := range r.logs {
		if rec.str("level") == "ERROR" {
			t.Errorf("ERROR after SIGTERM: %v", rec)
		}
	}
	if _, src := prop(t, ds, "zfs-tierd:window"); src == "local" {
		t.Fatal("window journal left behind")
	}
	if v, src := prop(t, ds, "special_small_blocks"); v != "1048576" || src != "local" {
		t.Fatalf("special_small_blocks: %s %s", v, src)
	}
	if pl := placement(t, ds, mp)["huge.bin"]; pl != mixed {
		t.Fatalf("huge.bin after SIGTERM: %s", pl)
	}

	r = runOnce(t, cfg)
	if p := r.must(t, "plan"); p.num("move.partial") != 1 {
		t.Errorf("resume plan: %v", p)
	}
	if pl := placement(t, ds, mp)["huge.bin"]; pl != onHDD {
		t.Errorf("huge.bin after resume: %s", pl)
	}
}

// A stop always exits 128 + the signal: a dataset that failed (ERROR)
// before the SIGTERM does not change it to 1, the WARN `stopped by
// signal` names the code.
func TestSigtermAfterFailure(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "sigfail")
	writeRandom(t, mp+"/huge.bin", 300*MiB)
	poolSync(t)
	p := filepath.Join(t.TempDir(), "config.yaml")
	c := "schedule: \"02:00-06:00\"\nbatch:\n  max_bytes: 32M\n  max_seconds: 5\ndatasets:\n" +
		"  - name: " + itPool(t) + "/it-sigfail-missing\n    rules:\n      min_age: 0\n" +
		"  - name: " + ds + "\n    rules:\n      min_age: 0\n"
	if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	r := cli(t, func(rec record, p *os.Process) {
		if rec.msg() == "batch done" {
			once.Do(func() { p.Signal(syscall.SIGTERM) })
		}
	}, "--config", p, "--now", "run-once")
	if d := r.must(t, "mover done"); d.str("stopped") != "interrupted" {
		t.Fatalf("mover done: %v", d)
	}
	if s := r.must(t, "stopped by signal"); r.code != 143 || s.str("level") != "WARN" || s.num("exit_code") != 143 ||
		!strings.Contains(r.raw, `"level":"ERROR"`) {
		t.Errorf("exit %d, %v", r.code, s)
	}
	expectClosed(t, ds)
}

// A changed big file: only the changed blocks go back to the HDDs.
func TestChangedBigFile(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "changed")
	writeRandom(t, mp+"/big.bin", 64*MiB)
	poolSync(t)
	cfg := config(t, ds, "")
	runOnce(t, cfg)

	f, err := os.OpenFile(mp+"/big.bin", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2*MiB)
	for i := range buf {
		buf[i] = byte(i * 7)
	}
	if _, err := f.WriteAt(buf, 10*MiB); err != nil {
		t.Fatal(err)
	}
	f.Close()
	poolSync(t)
	if pl := placement(t, ds, mp)["big.bin"]; pl != mixed {
		t.Fatalf("after change: %s", pl)
	}
	time.Sleep(1100 * time.Millisecond) // ctime must be before the next inventory start

	r := runOnce(t, cfg)
	p := r.must(t, "plan")
	if p.num("move.partial") != 1 || p.str("move.bytes") != "2M" {
		t.Errorf("plan: %v", p)
	}
	if pl := placement(t, ds, mp)["big.bin"]; pl != onHDD {
		t.Errorf("after run: %s", pl)
	}
}

// A new file that gets the object number of a deleted, already moved file
// is still moved (no stale bookkeeping).
func TestObjectNumberReuse(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "reuse")
	cfg := config(t, ds, "")
	writeRandom(t, mp+"/old.bin", 2*MiB)
	poolSync(t)
	runOnce(t, cfg)
	var st syscall.Stat_t
	if err := syscall.Stat(mp+"/old.bin", &st); err != nil {
		t.Fatal(err)
	}
	os.Remove(mp + "/old.bin")
	poolSync(t)
	poolSync(t)
	// Create files until one gets the freed object number.
	reused := ""
	for i := 0; i < 2000 && reused == ""; i++ {
		p := fmt.Sprintf("%s/n%04d", mp, i)
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		var st2 syscall.Stat_t
		syscall.Stat(p, &st2)
		if st2.Ino == st.Ino {
			reused = p
		}
	}
	if reused == "" {
		t.Skip("ZFS did not reuse the object number")
	}
	writeRandom(t, reused, 2*MiB) // same inode, new content on the SSD
	poolSync(t)
	time.Sleep(1100 * time.Millisecond)
	runOnce(t, cfg)
	if pl := placement(t, ds, mp)[filepath.Base(reused)]; pl != onHDD {
		t.Errorf("%s with reused object number %d: %s", reused, st.Ino, pl)
	}
}

// Locked encrypted dataset: skipped. Unlocked: moved.
func TestEncrypted(t *testing.T) {
	t.Parallel()
	key := filepath.Join(t.TempDir(), "key")
	os.WriteFile(key, []byte(strings.Repeat("ab", 32)), 0o600)
	ds, mp := dataset(t, "enc", "-o", "encryption=on", "-o", "keyformat=hex", "-o", "keylocation=file://"+key)
	writeRandom(t, mp+"/e.bin", 4*MiB)
	poolSync(t)
	cfg := config(t, ds, "")

	run(t, "zfs", "unmount", ds)
	run(t, "zfs", "unload-key", ds)
	r := runOnce(t, cfg)
	if s := r.must(t, "dataset skipped"); !strings.Contains(s.str("reason"), "locked") {
		t.Errorf("skip: %v", s)
	}
	if r.find("plan") != nil {
		t.Error("locked dataset was planned")
	}

	run(t, "zfs", "load-key", ds)
	run(t, "zfs", "mount", ds)
	runOnce(t, cfg)
	if pl := placement(t, ds, mp)["e.bin"]; pl != onHDD {
		t.Errorf("e.bin: %s", pl)
	}
}

// Snapshots keep the old blocks on the SSD until they are destroyed.
func TestSnapshotsHoldSSDSpace(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "snap")
	writeRandom(t, mp+"/s.bin", 128*MiB)
	poolSync(t)
	base := specialAlloc(t)
	run(t, "zfs", "snapshot", ds+"@keep")

	runOnce(t, config(t, ds, ""))
	if pl := placement(t, ds, mp)["s.bin"]; pl != onHDD {
		t.Fatalf("s.bin: %s", pl)
	}
	held := specialAlloc(t)
	if held+16*MiB < base {
		t.Errorf("SSD space freed despite snapshot: %d -> %d", base, held)
	}

	run(t, "zfs", "destroy", ds+"@keep")
	var freed uint64
	for i := 0; i < 20; i++ { // frees are asynchronous
		freed = specialAlloc(t)
		if freed+100*MiB < base {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if freed+100*MiB >= base {
		t.Errorf("SSD space not freed after destroying the snapshot: %d -> %d", base, freed)
	}
	t.Logf("special alloc: before %d MiB, with snapshot %d MiB, after destroy %d MiB",
		base/MiB, held/MiB, freed/MiB)
}

// recover closes crashed windows (local and inherited) and leaves the
// windows of a running mover alone.
func TestRecover(t *testing.T) {
	t.Parallel()
	ds, _ := dataset(t, "recover")
	child := ds + "/child"
	run(t, "zfs", "create", child)
	lock := filepath.Join(t.TempDir(), "lock")
	// The config limits recover to the pool of the test.
	cfg := config(t, ds, "")
	run(t, "zfs", "set", "zfs-tierd:window=1048576,local", "special_small_blocks=0", ds)
	run(t, "zfs", "set", "zfs-tierd:window=1048576,inherited", "special_small_blocks=0", child)

	// Lock held: a mover runs, nothing must change.
	holder := exec.Command("flock", "-o", lock, "sleep", "30") // -o: sleep must not inherit the lock
	holder.Start()
	time.Sleep(300 * time.Millisecond)
	out, err := tierd(t, "--config", cfg, "--lock", lock, "recover").CombinedOutput()
	holder.Process.Kill()
	holder.Wait()
	if err != nil {
		t.Fatalf("recover with lock held: %v %s", err, out)
	}
	if v, _ := prop(t, ds, "special_small_blocks"); v != "0" {
		t.Fatal("recover touched a window while the lock was held")
	}

	out, err = tierd(t, "--config", cfg, "--lock", lock, "recover").CombinedOutput()
	if err != nil {
		t.Fatalf("recover: %v %s", err, out)
	}
	if v, src := prop(t, ds, "special_small_blocks"); v != "1048576" || src != "local" {
		t.Errorf("%s: %s %s", ds, v, src)
	}
	if v, src := prop(t, child, "special_small_blocks"); v != "1048576" || src != "inherited from "+ds {
		t.Errorf("%s: %s %s", child, v, src)
	}
	for _, d := range []string{ds, child} {
		if _, src := prop(t, d, "zfs-tierd:window"); src == "local" {
			t.Errorf("%s: journal left", d)
		}
	}
}

// Unknown zdb output: the dataset is skipped, no window is opened
// (without the inventory nothing knows where a file's blocks live).
func TestZdbFormatUnknown(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "zdbfail")
	writeRandom(t, mp+"/a.bin", 2*MiB)
	fake := t.TempDir()
	// zdb -C (vdev IDs) must keep working: pass it through.
	os.WriteFile(filepath.Join(fake, "zdb"), []byte(`#!/bin/sh
case " $* " in *" -C "*) exec /usr/sbin/zdb "$@" ;; esac
echo 'something completely different'
`), 0o755)
	r := cliEnv(t, []string{"PATH=" + fake + ":" + os.Getenv("PATH")}, nil, "--config", config(t, ds, ""), "--now", "run-once")
	if r.code == 0 {
		t.Fatalf("expected failure:\n%s", r.raw)
	}
	if !strings.Contains(r.raw, "inventory of "+ds+" failed") {
		t.Errorf("no inventory error:\n%s", r.raw)
	}
	if r.find("batch done") != nil {
		t.Error("mover ran without inventory")
	}
	if pl := placement(t, ds, mp)["a.bin"]; pl != onSSD {
		t.Errorf("a.bin: %s", pl)
	}
}

// zdb prints holes with a birth time after a truncate or a hole punch
// ("20000L B=13702"); the inventory must accept them (else
// churn with truncates makes every run skip the dataset).
func TestHolesAfterTruncate(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "holes")
	for _, f := range []string{"trunc.bin", "punch.bin", "zero.bin"} {
		writeRandom(t, mp+"/"+f, 10*MiB)
	}
	poolSync(t)
	run(t, "truncate", "-s", "3M", mp+"/trunc.bin")
	run(t, "sh", "-c", `head -c 1048576 /dev/urandom >> "$1"`, "sh", mp+"/trunc.bin")
	run(t, "fallocate", "-p", "-o", "4M", "-l", "1M", mp+"/punch.bin")
	run(t, "truncate", "-s", "0", mp+"/zero.bin")
	run(t, "sh", "-c", `head -c 204800 /dev/urandom >> "$1"`, "sh", mp+"/zero.bin")
	poolSync(t)
	sums := map[string]string{}
	for _, f := range []string{"trunc.bin", "punch.bin", "zero.bin"} {
		sums[f] = sha(t, mp+"/"+f)
	}

	runOnce(t, config(t, ds, ""))
	expectPlaces(t, placement(t, ds, mp), map[string]place{"trunc.bin": onHDD, "punch.bin": onHDD, "zero.bin": onHDD})
	for f, s := range sums {
		if sha(t, mp+"/"+f) != s {
			t.Errorf("%s: content changed", f)
		}
	}
}
