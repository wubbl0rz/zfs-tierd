//go:build integration

package test

import (
	"context"
	"crypto/rand"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

// hddBytes returns the bytes of a file that zdb shows on the HDDs.
func hddBytes(t *testing.T, ds, path string) uint64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	c := zfs.New()
	vs := topVdevs(t, itPool(t))
	poolSync(t)
	size, btime, blksize, ok := scan.Info(filepath.Dir(path), st.Dev, filepath.Base(path), st.Ino)
	if !ok {
		t.Fatalf("%s gone", path)
	}
	fi := zfs.FileInfo{Size: uint64(size), Btime: btime, Blksize: uint64(blksize)}
	inv, err := c.Inventory(context.Background(), itPool(t), zfs.Placement{Special: zfs.SpecialIDs(vs)}, []zfs.Want{{Name: ds,
		File: func(o uint64) (zfs.FileInfo, bool) { return fi, o == st.Ino }}})
	if err != nil || inv.Err[0] != nil {
		t.Fatal(err, inv.Err)
	}
	var n uint64
	for _, e := range inv.Files[0][st.Ino].Extents {
		if e.Class == zfs.ClassHDD {
			n += e.Length
		}
	}
	return n
}

// Files written all the time – during the
// windows of a run and on after it – lose no blocks to the HDDs. A pinned
// "database" rewritten at random offsets by short-lived opens (like
// sqlite with a new process per insert), a pinned one held open for
// writing all the time, and a log that is appended to (below min_size,
// not pinned: only its blocks from the windows come back); a big
// file makes the run open many windows. The writers go on after the last
// window, through the correction run; when the run is done zdb shows none
// of their bytes on the HDDs, and the next run has nothing to correct.
func TestConstantWritersCorrected(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "constant")
	writeRandom(t, mp+"/big.bin", 400*MiB)
	const dbSize = 32 * MiB
	writeRandom(t, mp+"/db/live.db", dbSize)
	writeRandom(t, mp+"/db/held.db", dbSize)
	writeRandom(t, mp+"/logs/app.tmp", MiB)
	poolSync(t)

	held, err := os.OpenFile(mp+"/db/held.db", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	var (
		wg     sync.WaitGroup
		stop   = make(chan struct{})
		writes atomic.Int64
	)
	buf := make([]byte, 64<<10)
	rand.Read(buf)
	off := func() int64 {
		n, _ := rand.Int(rand.Reader, big.NewInt(dbSize-int64(len(buf))))
		return n.Int64()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			// Short-lived open, write, close.
			if f, err := os.OpenFile(mp+"/db/live.db", os.O_WRONLY, 0); err == nil {
				f.WriteAt(buf, off())
				f.Close()
			}
			// The file held open.
			held.WriteAt(buf, off())
			// Append to the log.
			if f, err := os.OpenFile(mp+"/logs/app.tmp", os.O_WRONLY|os.O_APPEND, 0); err == nil {
				f.Write(buf[:4096])
				f.Close()
			}
			writes.Add(1)
			time.Sleep(5 * time.Millisecond)
		}
	}()
	var once sync.Once
	stopOnce := func() { once.Do(func() { close(stop) }) }
	defer func() {
		stopOnce()
		wg.Wait()
	}()

	cfg := config(t, ds, "    rules:\n      pinned: [\"db/**\"]\n      min_size: 8M\n")
	// The writers go on after the last window, through the correction
	// run, and stop when the run is done: then none of their blocks may
	// be left on the HDDs (later writes would replace blocks that were
	// left behind and hide them).
	r := cli(t, func(rec record, _ *os.Process) {
		if rec.msg() == "mover done" {
			stopOnce()
		}
	}, "--config", cfg, "--now", "run-once")
	wg.Wait()
	if r.code != 0 {
		t.Fatalf("run-once: %s", r.raw)
	}
	done := r.must(t, "mover done")
	if done.num("windows.count") < 5 {
		t.Fatalf("expected several windows: %v", done)
	}
	for _, f := range []string{"db/live.db", "db/held.db", "logs/app.tmp"} {
		if n := hddBytes(t, ds, mp+"/"+f); n > 0 {
			t.Errorf("%s: %d bytes on the HDD", f, n)
		}
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{
		"big.bin":      onHDD,
		"db/live.db":   onSSD,
		"db/held.db":   onSSD,
		"logs/app.tmp": onSSD,
	})
	t.Logf("%d writes, %d windows, corrected %d files (%s)", writes.Load(), done.num("windows.count"),
		done.num("corrected.files"), done.str("corrected.bytes"))
	if done.num("corrected.files") == 0 {
		t.Errorf("nothing corrected: %v", done)
	}

	// The next run (writers stopped) finds nothing left to correct.
	r = runOnce(t, cfg)
	if p := r.must(t, "plan"); p.num("correct.files") != 0 {
		t.Errorf("leftovers for the next night: %v", p)
	}
}
