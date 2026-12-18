package rewrite

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestAlignRange(t *testing.T) {
	for _, c := range []struct{ off, n, blk, wantOff, wantN uint64 }{
		{0, 0, 131072, 0, 0},
		{0, 65536, 131072, 0, 131072},
		{65536, 0, 131072, 0, 0},
		{100000, 50, 131072, 0, 131072},
		{3 << 20, 3 << 20, 4 << 20, 0, 8 << 20},
		{4 << 20, 4 << 20, 4 << 20, 4 << 20, 4 << 20},
		{5000, 100, 0, 5000, 100},
		{1000, 24, 1536, 0, 1536}, // single-block file of an odd size
	} {
		if off, n := alignRange(c.off, c.n, c.blk); off != c.wantOff || n != c.wantN {
			t.Errorf("alignRange(%d, %d, %d) = %d, %d; want %d, %d", c.off, c.n, c.blk, off, n, c.wantOff, c.wantN)
		}
	}
}

// physCall is one ioctl of the fake.
type physCall struct {
	ino  uint64
	args Args
}

// fakeIoctl records the calls; during a call with FlagPhysical it runs
// during(fd, ino), whose error it returns.
func fakeIoctl(calls *[]physCall, during func(fd int, ino uint64) error) func(int, *Args) error {
	return func(fd int, a *Args) error {
		var st unix.Stat_t
		unix.Fstat(fd, &st)
		*calls = append(*calls, physCall{st.Ino, *a})
		if a.Flags&FlagPhysical != 0 && during != nil {
			return during(fd, st.Ino)
		}
		return nil
	}
}

func openFd(t *testing.T, p string, flags int) int {
	t.Helper()
	fd, err := unix.Open(p, flags|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	return fd
}

// -P runs on every file with the after-check, whoever has it open (no
// lease is taken: O_NONBLOCK openers would fail): a write during the
// call makes the child rewrite the range again without -P after a txg
// sync; an untouched file keeps -P, also one another process holds open
// for reading or writing. Ranges with -P are aligned to the block size.
func TestPhysicalAfterCheck(t *testing.T) {
	root := t.TempDir()
	path := func(n string) string { return filepath.Join(root, n) }
	a := write(t, path("a"))
	grow := write(t, path("grow"))
	reader := write(t, path("reader"))
	writer := write(t, path("writer"))
	big := path("big")
	if err := os.WriteFile(big, make([]byte, 64<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	bigIno := ino(t, big)
	var st unix.Stat_t
	if err := unix.Stat(big, &st); err != nil {
		t.Fatal(err)
	}
	blk := uint64(st.Blksize)
	openFd(t, path("reader"), unix.O_RDONLY)
	openFd(t, path("writer"), unix.O_WRONLY)

	var calls []physCall
	synced := fakeSync(t, &calls)
	during := func(fd int, ino uint64) error {
		if ino == grow {
			unix.Pwrite(fd, []byte("appended"), 4)
		}
		return nil
	}
	got := runChild(t, Request{Pool: "tank", Members: []Member{{Path: root}}, Files: []File{
		{Rel: "a", Ino: a, Flags: FlagPhysical},
		{Rel: "grow", Ino: grow, Flags: FlagPhysical | FlagSkipBRT},
		{Rel: "reader", Ino: reader, Flags: FlagPhysical},
		{Rel: "writer", Ino: writer, Flags: FlagPhysical},
		{Rel: "big", Ino: bigIno, Off: blk + 100, Len: 50, Flags: FlagPhysical},
		{Rel: "big", Ino: bigIno, Off: blk + 100, Len: 50}, // without -P: as asked
	}}, fakeIoctl(&calls, during))
	want := []Outcome{{I: 0}, {I: 1, Raced: true}, {I: 2}, {I: 3}, {I: 4}, {I: 5}}
	if len(got) != len(want) {
		t.Fatalf("outcomes %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: %+v, want %+v", i, got[i], want[i])
		}
	}
	// The redo waits for a txg sync: in the txg of the race it would
	// skip the block (still dirty), which keeps its old birth time.
	wantCalls := []physCall{
		{a, Args{Flags: FlagPhysical}},
		{grow, Args{Flags: FlagPhysical | FlagSkipBRT}},
		{},
		{grow, Args{Flags: FlagSkipBRT}},
		{reader, Args{Flags: FlagPhysical}},
		{writer, Args{Flags: FlagPhysical}},
		{bigIno, Args{Off: blk, Len: blk, Flags: FlagPhysical}},
		{bigIno, Args{Off: blk + 100, Len: 50}},
	}
	if len(calls) != len(wantCalls) || *synced != 1 {
		t.Fatalf("calls %+v, syncs %d", calls, *synced)
	}
	for i := range wantCalls {
		if calls[i] != wantCalls[i] {
			t.Errorf("call %d: %+v, want %+v", i, calls[i], wantCalls[i])
		}
	}
}

// fakeSync replaces syncPool: it counts the syncs and records each as
// an empty call between the ioctls.
func fakeSync(t *testing.T, calls *[]physCall) *int {
	old := syncPool
	n := 0
	syncPool = func(pool string) error {
		if pool != "tank" {
			t.Errorf("sync of %q", pool)
		}
		n++
		*calls = append(*calls, physCall{})
		return nil
	}
	t.Cleanup(func() { syncPool = old })
	return &n
}

// Another holder's lease (a process, Samba with kernel oplocks, an
// NFSv4 delegation) makes the open fail with EAGAIN: the child skips the
// file at once and goes on; no wait may eat the batch's watchdog (the
// holder may never let go).
func TestOpenForeignLeaseFailsAtOnce(t *testing.T) {
	root := t.TempDir()
	var files []File
	for _, n := range []string{"l1", "l2", "free", "l3"} {
		p := filepath.Join(root, n)
		files = append(files, File{Rel: n, Ino: write(t, p)})
		if n == "free" {
			continue
		}
		h := openFd(t, p, unix.O_RDONLY)
		if _, err := unix.FcntlInt(uintptr(h), unix.F_SETLEASE, unix.F_RDLCK); err != nil {
			t.Fatal(err)
		}
	}
	var calls []physCall
	start := time.Now()
	got := runChild(t, Request{Members: []Member{{Path: root}}, Files: files}, fakeIoctl(&calls, nil))
	took := time.Since(start)
	leased := Outcome{Op: OpOpen, Errno: unix.EAGAIN}
	want := []Outcome{leased, leased, {}, leased}
	for i := range want {
		want[i].I = i
	}
	if len(got) != len(want) || len(calls) != 1 || took > time.Second {
		t.Fatalf("outcomes %+v calls %d after %v", got, len(calls), took)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("file %d: %+v, want %+v", i, got[i], want[i])
		}
	}
}
