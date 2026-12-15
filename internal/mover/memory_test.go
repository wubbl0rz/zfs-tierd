package mover

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// Memory at scale: a synthetic pool of n files – a
// directory tree like a photo or document archive, a few blocks per file
// – is planned through the real code (tree as the walk builds it, the
// zdb stream parsed by zfs.Inventory, planInventory, planSelect). The
// benchmark reports the heap per file: after the walk, the peak while
// planning and what the plan holds during the run.

// benchPool describes the synthetic pool.
type benchPool struct {
	files int
	// ssdEvery: every ssdEvery-th file lies on the special vdev (10: 10 %
	// candidates, the usual night; 1: everything, the first night).
	ssdEvery int
}

const (
	benchDirFiles = 40 // files per leaf directory
	benchFanout   = 30 // subdirectories per directory above the leaves
	benchRecord   = 128 << 10
	benchHead     = 300 // objset IDs
	benchSnap     = 301
	benchSnapTxg  = 900
	benchBtime    = 1700000000
	benchSnapTime = 1750000000
)

// benchFile is file i of the pool.
type benchFile struct {
	dir   string // relative directory path
	name  string
	obj   uint64
	size  int64
	lsize uint64 // block size
	nblk  int
}

// each calls fn for every directory (its relative path and object number,
// parents first) and every file of the pool, in walk order.
func (bp benchPool) each(dirFn func(rel string, obj uint64), fileFn func(i int, f *benchFile)) {
	leaves := (bp.files + benchDirFiles - 1) / benchDirFiles
	obj := uint64(34) // the first objects are ZFS's own
	i := 0
	var f benchFile
	for l := 0; i < bp.files; l++ {
		_ = leaves
		a, b, c := l/(benchFanout*benchFanout), l/benchFanout%benchFanout, l%benchFanout
		if b == 0 && c == 0 {
			obj++
			if dirFn != nil {
				dirFn(fmt.Sprintf("archive-%04d", a), obj)
			}
		}
		if c == 0 {
			obj++
			if dirFn != nil {
				dirFn(fmt.Sprintf("archive-%04d/album-%03d", a, b), obj)
			}
		}
		obj++
		dir := fmt.Sprintf("archive-%04d/album-%03d/day-%03d", a, b, c)
		if dirFn != nil {
			dirFn(dir, obj)
		}
		for k := 0; k < benchDirFiles && i < bp.files; k++ {
			obj++
			f = benchFile{dir: dir, name: fmt.Sprintf("IMG_20231105_%06d_%07d.jpg", (i*7919)%1000000, i), obj: obj}
			switch m := i % 20; {
			case m < 14: // one block
				f.size = int64(4096 + (i*7919)%120000)
				f.lsize = uint64(f.size+511) / 512 * 512
				f.nblk = 1
			case m < 19: // a few blocks
				f.nblk = 2 + i%3
				f.size = int64(f.nblk)*benchRecord - int64(i%1000)
				f.lsize = benchRecord
			default: // larger
				f.nblk = 16 + i%48
				f.size = int64(f.nblk) * benchRecord
				f.lsize = benchRecord
			}
			fileFn(i, &f)
			i++
		}
	}
}

// tree builds the member's scan.Tree as the walk does (scan.Walk: AddDir,
// AddFile, Done).
func (bp benchPool) tree() *scan.Tree {
	t := scan.NewTree("/bench/data", 42)
	mt := time.Unix(benchBtime, 0)
	dirs := map[string]int32{}
	bp.each(func(rel string, _ uint64) {
		parent, name := scan.RootDir, rel
		if i := strings.LastIndexByte(rel, '/'); i >= 0 {
			parent, name = dirs[rel[:i]], rel[i+1:]
		}
		dirs[rel] = t.AddDir(parent, name)
	}, func(i int, f *benchFile) {
		t.AddFile(dirs[f.dir], f.name, &scan.File{
			Ino: f.obj, Size: f.size,
			Mtime: mt.Add(time.Duration(i) * time.Second), Ctime: mt.Add(time.Duration(i) * time.Second),
			Btime: time.Unix(benchBtime, 0), Blksize: uint32(f.lsize), Uid: 1000, Gid: 1000,
		}, 1)
	})
	t.Done()
	return t
}

// zdbReader produces `zdb -bbbbb -L` output for the pool on the fly (it
// is never held whole: 10M files are some 10 GB of text).
type zdbReader struct {
	buf  bytes.Buffer
	ch   chan []byte
	done bool
}

func (bp benchPool) zdb() io.Reader {
	r := &zdbReader{ch: make(chan []byte, 4)}
	go func() {
		var b bytes.Buffer
		flush := func(force bool) {
			if b.Len() > 256<<10 || force && b.Len() > 0 {
				r.ch <- bytes.Clone(b.Bytes())
				b.Reset()
			}
		}
		const cksum = "cksum=1a2b3c4d5e:6f7a8b9c0d1e:2f3a4b5c6d7e8f:9a0b1c2d3e4f5a6b"
		b.WriteString("\nTraversing all blocks ...\n\n")
		fmt.Fprintf(&b, "objset 0 object 0 level 0 offset 0x0 DVA[0]=<1:2000:1000> [L0 DMU dnode] fletcher4 lz4 unencrypted LE contiguous unique double size=4000L/1000P birth=1L/1P fill=32 %s\n", cksum)
		var off uint64 = 0x400000
		block := func(objset, obj uint64, lvl int, boff uint64, vdev int, typ string, lsize, birth uint64) {
			off += lsize
			fmt.Fprintf(&b, "objset %d object %d level %d offset 0x%x DVA[0]=<%d:%x:%x> [L%d %s] fletcher4 lz4 unencrypted LE contiguous unique single size=%xL/%xP birth=%dL/%dP fill=1 %s\n",
				objset, obj, lvl, boff, vdev, off, lsize, lvl, typ, lsize, lsize, birth, birth, cksum)
		}
		bp.each(func(rel string, obj uint64) {
			block(benchHead, obj, 0, 0, 1, "ZFS directory", 0x1000, 950)
		}, func(i int, f *benchFile) {
			vdev := 0
			if i%bp.ssdEvery == 0 {
				vdev = 1
			}
			birth := uint64(1000 + i%5000)
			if f.nblk > 1 {
				block(benchHead, f.obj, 1, 0, 1, "ZFS plain file", 0x20000, birth+7)
			}
			for k := 0; k < f.nblk; k++ {
				bb := birth
				if k == f.nblk-1 && f.nblk > 1 {
					bb = birth + 7 // appended later
				}
				block(benchHead, f.obj, 0, uint64(k)*f.lsize, vdev, "ZFS plain file", f.lsize, bb)
			}
			if i%50 == 0 { // overwritten since the snapshot
				block(benchSnap, f.obj, 0, 0, vdev, "ZFS plain file", f.lsize, 800)
			}
			flush(false)
		})
		b.WriteString("\n\tbp count:            1\n")
		flush(true)
		close(r.ch)
	}()
	return r
}

func (r *zdbReader) Read(p []byte) (int, error) {
	for r.buf.Len() == 0 {
		chunk, ok := <-r.ch
		if !ok {
			return 0, io.EOF
		}
		r.buf.Write(chunk)
	}
	return r.buf.Read(p)
}

// benchRunner answers the commands of planInventory for the pool.
type benchRunner struct{ bp benchPool }

func (r benchRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	cmd := name + " " + strings.Join(args, " ")
	switch {
	case strings.HasPrefix(cmd, "zfs list -H -p -t filesystem,volume,snapshot"):
		return []byte(fmt.Sprintf("bench\t54\t1\t%d\t-\nbench/data\t%d\t10\t%d\t-\nbench/data@s1\t%d\t%d\t%d\t-\n",
			benchBtime-100, benchHead, benchBtime-100, benchSnap, benchSnapTxg, benchSnapTime)), nil
	case strings.HasPrefix(cmd, "zpool sync"):
		return nil, nil
	case strings.HasPrefix(cmd, "zpool get -Hp -o value bcloneused,bclonesaved"):
		return []byte("0\n0\n"), nil
	case cmd == "zpool status -D -j --json-int bench":
		return []byte(`{"pools":{"bench":{"name":"bench"}}}`), nil
	}
	return nil, fmt.Errorf("unexpected command %s", cmd)
}

func (r benchRunner) Stream(_ context.Context, fn func(io.Reader) error, name string, args ...string) error {
	if cmd := name + " " + strings.Join(args, " "); !strings.HasPrefix(cmd, "zdb -bbbbb -L ") {
		return fmt.Errorf("unexpected command %s", cmd)
	}
	zr := r.bp.zdb().(*zdbReader)
	err := fn(zr)
	for range zr.ch { // drain the generator
	}
	return err
}

// heapPeak samples the heap until stop is called and returns the highest
// value of the heap objects (live and not yet swept: what the process
// holds) and of the live heap (marked by the last GC).
func heapPeak() (stop func() (heap, live uint64)) {
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/gc/heap/live:bytes"}}
	var peak, peakLive uint64
	var mu sync.Mutex
	quit := make(chan struct{})
	done := make(chan struct{})
	read := func() {
		metrics.Read(sample)
		mu.Lock()
		peak = max(peak, sample[0].Value.Uint64())
		peakLive = max(peakLive, sample[1].Value.Uint64())
		mu.Unlock()
	}
	go func() {
		defer close(done)
		t := time.NewTicker(5 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
				read()
			}
		}
	}()
	return func() (uint64, uint64) {
		close(quit)
		<-done
		read()
		return peak, peakLive
	}
}

// over returns a - b, 0 if b is larger (the heap may shrink below the
// baseline).
func over(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

// liveHeap returns the live heap after a full GC.
func liveHeap() uint64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// benchResult is the memory of one planning of a benchPool.
type benchResult struct {
	tree, inv, peak, live, held uint64 // bytes above the baseline
	walk, plan                  time.Duration
	moves                       int
}

// planBench builds the tree and plans the pool.
func planBench(tb testing.TB, bp benchPool) benchResult {
	base := liveHeap()
	t0 := time.Now()
	stopWalk := heapPeak()
	tree := bp.tree()
	walkPeak, walkLive := stopWalk()
	var r benchResult
	r.walk = time.Since(t0)
	r.tree = over(liveHeap(), base)

	e := &Env{ZFS: &zfs.Client{R: zfstest.Plain(benchRunner{bp})}, Log: slog.New(slog.DiscardHandler), ProcRoot: tb.TempDir(),
		Now: func() time.Time { return time.Unix(benchBtime+int64(bp.files)+3600, 0) }}
	p := &Plan{Dataset: config.Dataset{Name: "bench/data"}, Pool: "bench", Mountpoint: "/bench/data", HDDFree: -1,
		Special: map[uint64]bool{1: true}, InventoryStart: e.Now().Add(-time.Minute),
		Members: []*Member{{Name: "bench/data", Mountpoint: "/bench/data", Below: true, Tree: tree, Room: Room{Avail: -1}}}}
	t1 := time.Now()
	stop := heapPeak()
	if errs := e.planInventory(context.Background(), []*Plan{p}); errs[0] != nil {
		tb.Fatal(errs[0])
	}
	invPeak, invLive := stop()
	r.inv = over(liveHeap(), base)
	stop = heapPeak()
	if err := e.planSelect(p); err != nil {
		tb.Fatal(err)
	}
	peak, live := stop()
	r.peak, r.live = over(max(peak, walkPeak, invPeak), base), over(max(live, walkLive, invLive), base)
	r.plan = time.Since(t1)
	r.held = over(liveHeap(), base)
	r.moves = len(p.Selection.Move)
	runtime.KeepAlive(p)
	return r
}

// BenchmarkPlanMemory plans synthetic pools:
//
//	go test -run '^$' -bench PlanMemory -benchtime 1x ./internal/mover/
//
// 10M files only with ZFS_TIERD_BENCH_LARGE=1 (several GB of RAM).
func BenchmarkPlanMemory(b *testing.B) {
	sizes := []int{100_000, 1_000_000}
	if os.Getenv("ZFS_TIERD_BENCH_LARGE") != "" {
		sizes = append(sizes, 10_000_000)
	}
	for _, n := range sizes {
		for _, mix := range []struct {
			name  string
			every int
		}{{"usual", 10}, {"first-night", 1}} {
			b.Run(fmt.Sprintf("files=%d/%s", n, mix.name), func(b *testing.B) {
				var r benchResult
				for b.Loop() {
					r = planBench(b, benchPool{files: n, ssdEvery: mix.every})
				}
				f := float64(n)
				b.ReportMetric(float64(r.tree)/f, "tree-B/file")
				b.ReportMetric(float64(r.peak)/f, "peak-B/file")
				b.ReportMetric(float64(r.inv)/f, "inv-B/file")
				b.ReportMetric(float64(r.live)/f, "live-B/file")
				b.ReportMetric(float64(r.held)/f, "held-B/file")
				b.ReportMetric(float64(r.peak)/(1<<20), "peak-MiB")
				b.ReportMetric(r.walk.Seconds(), "walk-s")
				b.ReportMetric(r.plan.Seconds(), "plan-s")
				b.ReportMetric(float64(r.moves), "moves")
			})
		}
	}
}

// TestPlanMemory guards the memory per file of a plan
// on 100,000 synthetic files: the tree after the walk, the tree with the
// inventory the selection needs, and what the plan holds during the run.
// Measured 2026-12-05: 107, 114 and 125 bytes per file on the usual
// night, 107, 176 and 283 on the first night (before the compaction the
// tree alone was 248, the plan 274 and 498).
func TestPlanMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	for _, tc := range []struct {
		name            string
		every           int
		tree, inv, held float64 // bytes per file, at most
	}{
		{"usual", 10, 130, 150, 170},
		{"first-night", 1, 130, 215, 330},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const n = 100_000
			r := planBench(t, benchPool{files: n, ssdEvery: tc.every})
			if r.moves != n/tc.every {
				t.Fatalf("%d moves", r.moves)
			}
			for _, m := range []struct {
				what  string
				got   uint64
				limit float64
			}{{"tree", r.tree, tc.tree}, {"tree and inventory", r.inv, tc.inv}, {"plan", r.held, tc.held}} {
				if per := float64(m.got) / n; per > m.limit {
					t.Errorf("%s: %.0f bytes per file, more than %.0f", m.what, per, m.limit)
				} else {
					t.Logf("%s: %.0f bytes per file", m.what, per)
				}
			}
		})
	}
}
