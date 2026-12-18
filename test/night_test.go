//go:build integration

package test

import (
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/mover"
)

// hddAlloc returns the bytes allocated on the normal (non-special) vdevs.
func hddAlloc(t *testing.T) uint64 {
	t.Helper()
	poolSync(t)
	vs := topVdevs(t, itPool(t))
	var n uint64
	for _, v := range vs {
		if v.Class != "special" {
			n += v.Alloc
		}
	}
	return n
}

// windowWriter calls write whenever the window of ds is open
// (special_small_blocks is 0), until stop is called. write gets the
// number of the call.
type windowWriter struct {
	stop   chan struct{}
	wg     sync.WaitGroup
	once   sync.Once
	writes atomic.Int32
}

func startWindowWriter(ds string, write func(i int)) *windowWriter {
	w := &windowWriter{stop: make(chan struct{})}
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		for i := 0; ; {
			select {
			case <-w.stop:
				return
			default:
			}
			out, _ := exec.Command("zfs", "get", "-H", "-p", "-o", "value", "special_small_blocks", ds).Output()
			if strings.TrimSpace(string(out)) == "0" {
				write(i)
				i++
				w.writes.Add(1)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	return w
}

func (w *windowWriter) halt() {
	w.once.Do(func() { close(w.stop) })
	w.wg.Wait()
}

// appendRandom appends n random bytes to path.
func appendRandom(path string, n int) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	buf := make([]byte, n)
	rand.Read(buf)
	f.Write(buf)
}

// (a) kill -9 after windows, before the correction run: the next
// run-once corrects the unfinished night first (no window), and the
// window blocks of a pinned file and of a new file end up on the SSD;
// the partly moved big file is not pulled back (it is in the night
// state's moved list).
func TestCrashCorrectionPass(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "crash")
	writeRandom(t, mp+"/big.bin", 400*MiB)
	writeRandom(t, mp+"/db/pinned.tmp", 8*MiB)
	poolSync(t)
	cfg := config(t, ds, "    rules:\n      pinned: [\"db/**\"]\n")
	state := filepath.Join(filepath.Dir(cfg), "night-"+itPool(t)+".jsonl")

	w := startWindowWriter(ds, func(i int) {
		appendRandom(mp+"/new.bin", MiB)
		if f, err := os.OpenFile(mp+"/db/pinned.tmp", os.O_WRONLY, 0); err == nil {
			buf := make([]byte, MiB)
			rand.Read(buf)
			f.WriteAt(buf, int64(i%8)*MiB)
			f.Close()
		}
	})
	defer w.halt()
	var batches atomic.Int32
	r := cli(t, func(rec record, p *os.Process) {
		if rec.msg() == "batch done" && batches.Add(1) == 4 {
			p.Signal(syscall.SIGKILL)
		}
	}, "--config", cfg, "--now", "run-once")
	w.halt()
	if r.code != -1 || r.find("mover done") != nil {
		t.Fatalf("run-once was not killed (exit %d):\n%s", r.code, r.raw)
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatalf("no night state after the crash: %v", err)
	}
	pinHDD, newHDD := hddBytes(t, ds, mp+"/db/pinned.tmp"), hddBytes(t, ds, mp+"/new.bin")
	bigHDD := hddBytes(t, ds, mp+"/big.bin")
	t.Logf("after the crash: %d window writes; on the HDDs: pinned %d MiB, new %d MiB, big %d MiB",
		w.writes.Load(), pinHDD/MiB, newHDD/MiB, bigHDD/MiB)
	if pinHDD == 0 || newHDD == 0 || bigHDD == 0 {
		t.Fatal("no window blocks on the HDDs: nothing to test")
	}

	// Same config file (the night state lives next to it); min_age
	// keeps new.bin away from the moves of this run.
	young := config(t, ds, "    rules:\n      pinned: [\"db/**\"]\n      min_age: 1h\n")
	b, err := os.ReadFile(young)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, b, 0o644); err != nil {
		t.Fatal(err)
	}
	r = runOnce(t, cfg)
	pend := r.must(t, mover.PendingMsg)
	if pend.str("dataset") != ds {
		t.Errorf("pending: %v", pend)
	}
	done := r.must(t, "correction of the unfinished night done")
	if done.num("to_ssd.files") != 2 || done["finished"] != true {
		t.Errorf("correction pass: %v", done)
	}
	// The pass came first: the plan finds nothing left to correct.
	if p := r.must(t, "plan"); p.num("to_ssd.files") != 0 {
		t.Errorf("plan after the pass: %v", p)
	}
	for _, f := range []string{"db/pinned.tmp", "new.bin"} {
		if n := hddBytes(t, ds, mp+"/"+f); n != 0 {
			t.Errorf("%s: %d bytes still on the HDDs", f, n)
		}
	}
	// big.bin is young now (min_age 1h, written just now): the run left
	// it alone; the pass did not pull its moved part back.
	if n := hddBytes(t, ds, mp+"/big.bin"); n < bigHDD {
		t.Errorf("big.bin: %d MiB on the HDDs, was %d before the pass", n/MiB, bigHDD/MiB)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("night state left after the run: %v", err)
	}
}

// (b) A big old file on the HDDs appended to during the windows keeps
// its window blocks on the HDDs (window blocks follow the rest of the
// file); a new file written across the windows comes back to the SSD.
// A later run with min_age treats the appended (young) file's old HDD
// blocks as staying on the HDDs, also after a rename.
func TestWindowBlocksFollowFile(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "follow")
	writeRandom(t, mp+"/old.bin", 64*MiB)
	poolSync(t)
	runOnce(t, config(t, ds, ""))
	if pl := placement(t, ds, mp)["old.bin"]; pl != onHDD {
		t.Fatalf("old.bin after the first run: %s", pl)
	}

	writeRandom(t, mp+"/fresh.bin", 400*MiB)
	poolSync(t)
	w := startWindowWriter(ds, func(int) {
		appendRandom(mp+"/old.bin", MiB)
		appendRandom(mp+"/new.bin", MiB)
	})
	defer w.halt()
	r := cli(t, func(rec record, _ *os.Process) {
		if rec.msg() == "mover done" {
			go w.halt()
		}
	}, "--config", config(t, ds, ""), "--now", "run-once")
	w.halt()
	if r.code != 0 {
		t.Fatalf("run-once: %s", r.raw)
	}
	if w.writes.Load() == 0 {
		t.Fatal("no write during a window")
	}
	oldHDD := hddBytes(t, ds, mp+"/old.bin")
	if oldHDD <= 64*MiB {
		t.Errorf("old.bin: %d MiB on the HDDs, its window blocks were pulled back", oldHDD/MiB)
	}
	if n := hddBytes(t, ds, mp+"/new.bin"); n != 0 {
		t.Errorf("new.bin: %d bytes on the HDDs", n)
	}
	t.Logf("%d window writes; old.bin %d MiB on the HDDs", w.writes.Load(), oldHDD/MiB)

	// mv + min_age: the young file's HDD blocks from before stay there.
	if err := os.Rename(mp+"/old.bin", mp+"/renamed.bin"); err != nil {
		t.Fatal(err)
	}
	r = runOnce(t, config(t, ds, "    rules:\n      min_age: 1h\n"))
	if p := r.must(t, "plan"); p.num("to_ssd.files") != 0 {
		t.Errorf("young file pulled back: %v", p)
	}
	if n := hddBytes(t, ds, mp+"/renamed.bin"); n != oldHDD {
		t.Errorf("renamed.bin: %d MiB on the HDDs, was %d", n/MiB, oldHDD/MiB)
	}
}

// (c) snapshot_shared: skip leaves every block born before the newest
// snapshot on the SSD; blocks written after it move.
func TestSnapshotSharedSkip(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "snapskip")
	writeRandom(t, mp+"/before.bin", 16*MiB)
	writeRandom(t, mp+"/grow.bin", 8*MiB)
	poolSync(t)
	run(t, "zfs", "snapshot", ds+"@s1")
	writeRandom(t, mp+"/after.bin", 16*MiB)
	appendRandom(mp+"/grow.bin", 8*MiB)
	poolSync(t)
	time.Sleep(1100 * time.Millisecond) // the files must be older than the inventory

	r := runOnce(t, config(t, ds, "    rules:\n      snapshot_shared: skip\n"))
	expectPlaces(t, placement(t, ds, mp), map[string]place{"before.bin": onSSD, "after.bin": onHDD, "grow.bin": mixed})
	if n := hddBytes(t, ds, mp+"/grow.bin"); n != 8*MiB {
		t.Errorf("grow.bin: %d MiB on the HDDs, want 8", n/MiB)
	}
	p := r.must(t, "plan")
	if p.str("skipped.shared_with_snapshot") == "" || p.str("kept_shared.shared_with_snapshot") == "" {
		t.Errorf("plan: %v", p)
	}
	r.must(t, mover.SnapshotsMsg)
	r.must(t, mover.SnapSkipMsg)

	// move (default): the rest moves too.
	runOnce(t, config(t, ds, ""))
	expectPlaces(t, placement(t, ds, mp), map[string]place{"before.bin": onHDD, "grow.bin": onHDD})
}

// (d) A template with a 64 MiB file, a snapshot and three clones in the
// tree (like Proxmox linked clones): the shared blocks stay where they
// are (moving them would write the 64 MiB for the template and each
// clone, 256 MiB), only what a clone wrote itself moves.
func TestCloneOriginShared(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "clones")
	run(t, "zfs", "create", ds+"/tmpl")
	writeRandom(t, mp+"/tmpl/rootfs.img", 64*MiB)
	poolSync(t)
	run(t, "zfs", "snapshot", ds+"/tmpl@__base__")
	for _, c := range []string{"c1", "c2", "c3"} {
		run(t, "zfs", "clone", ds+"/tmpl@__base__", ds+"/"+c)
	}
	writeRandom(t, mp+"/c1/own.bin", 4*MiB)
	appendRandom(mp+"/c2/rootfs.img", 2*MiB)
	poolSync(t)
	time.Sleep(1100 * time.Millisecond)
	before := hddAlloc(t)

	r := runOnce(t, config(t, ds, ""))
	grown := hddAlloc(t) - before
	t.Logf("HDD alloc grew by %.1f MiB", float64(grown)/MiB)
	if grown > 16*MiB {
		t.Errorf("HDD usage grew by %d MiB: shared blocks were copied", grown/MiB)
	}
	p := r.must(t, "plan")
	if p.str("skipped.shared_with_clone_origin") == "" || p.num("move.files") != 2 {
		t.Errorf("plan: %v", p)
	}
	r.must(t, mover.CloneOriginMsg)
	r.must(t, mover.CloneSnapsMsg)
	expectPlaces(t, placement(t, ds+"/c1", mp+"/c1"), map[string]place{"own.bin": onHDD, "rootfs.img": onSSD})
	expectPlaces(t, placement(t, ds+"/c2", mp+"/c2"), map[string]place{"rootfs.img": mixed})
	expectPlaces(t, placement(t, ds+"/tmpl", mp+"/tmpl"), map[string]place{"rootfs.img": onSSD})

	// check names the clones.
	c := cli(t, nil, "--config", config(t, ds, ""), "check")
	if !strings.Contains(c.raw, mover.CloneSnapsMsg) || !strings.Contains(c.raw, ds+"/c1") {
		t.Errorf("check:\n%s", c.raw)
	}
}

// A clone file with more than 64 scattered SSD ranges between blocks it
// shares with the clone origin on the HDDs: moved by its ranges, not as
// a whole file (that would rewrite the origin's blocks too and store them
// a second time).
func TestCloneManyRanges(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "manyranges")
	run(t, "zfs", "create", "-o", "special_small_blocks=0", ds+"/tmpl")
	const blocks = 160 // 1M records
	writeRandom(t, mp+"/tmpl/disk.img", blocks*MiB)
	poolSync(t)
	run(t, "zfs", "snapshot", ds+"/tmpl@base")
	run(t, "zfs", "clone", ds+"/tmpl@base", ds+"/c1")
	f, err := os.OpenFile(mp+"/c1/disk.img", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, MiB)
	const rewritten = 70 // every other block: 70 ranges on the SSD
	for i := 0; i < rewritten; i++ {
		rand.Read(buf)
		if _, err := f.WriteAt(buf, int64(2*i)*MiB); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	poolSync(t)
	time.Sleep(1100 * time.Millisecond)
	before := hddAlloc(t)

	r := runOnce(t, config(t, ds, ""))
	grown := hddAlloc(t) - before
	t.Logf("HDD alloc grew by %.1f MiB (%d MiB rewritten)", float64(grown)/MiB, rewritten)
	if grown > (rewritten+20)*MiB {
		t.Errorf("HDD usage grew by %d MiB: blocks shared with the clone origin were copied", grown/MiB)
	}
	if p := r.must(t, "plan"); p.num("move.files") != 1 {
		t.Errorf("plan: %v", p)
	}
	expectPlaces(t, placement(t, ds+"/c1", mp+"/c1"), map[string]place{"disk.img": onHDD})
}

// A state directory the night state cannot be written to: no window
// opens, the dataset fails (exit 1) with the ERROR, nothing is on the
// HDDs.
func TestNightStateUnwritable(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "nostate")
	writeRandom(t, mp+"/a.bin", 64*MiB)
	poolSync(t)
	cfg := config(t, ds, "")
	dir := filepath.Dir(cfg)
	if out, err := exec.Command("chattr", "+i", dir).CombinedOutput(); err != nil {
		t.Skipf("chattr +i: %v %s", err, out)
	}
	t.Cleanup(func() { exec.Command("chattr", "-i", dir).Run() })
	before := hddAlloc(t)
	r := cli(t, nil, "--config", cfg, "--now", "run-once")
	if r.code != 1 {
		t.Errorf("exit %d", r.code)
	}
	e := r.must(t, mover.NightSaveMsg)
	if e["level"] != "ERROR" || e.str("dataset") != ds || e.str("fix") == "" {
		t.Errorf("night state error: %v", e)
	}
	if d := r.must(t, "mover done"); d.num("windows.count") != 0 || d.num("moved.files") != 0 {
		t.Errorf("mover done: %v", d)
	}
	if v, src := prop(t, ds, "special_small_blocks"); v != "1048576" || src != "local" {
		t.Errorf("special_small_blocks %s (%s)", v, src)
	}
	if after := hddAlloc(t); after > before+8*MiB {
		t.Errorf("HDDs grew by %d MiB", (after-before)/MiB)
	}
}
