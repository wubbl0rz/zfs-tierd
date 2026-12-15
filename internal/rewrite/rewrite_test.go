package rewrite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/zfs"
)

// The test binary is also the child of Runner (Exe = os.Args[0]); the
// child accepts any filesystem (the tests run on tmpfs or ext4) and its
// ioctl fails with ENOTTY there.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == ChildCommand {
		fsMagic = func(int) (int64, error) { return zfsSuperMagic, nil }
		os.Exit(Main())
	}
	os.Exit(m.Run())
}

// anyFS lets OpenRoot accept the test's filesystem.
func anyFS(t *testing.T) {
	old := fsMagic
	fsMagic = func(int) (int64, error) { return zfsSuperMagic, nil }
	t.Cleanup(func() { fsMagic = old })
}

// zfs_rewrite_args_t is four uint64 and ZFS_IOC_REWRITE is
// _IOW(0x83, 3, zfs_rewrite_args_t) (include/sys/fs/zfs.h of 2.4.1,
// 2.4.4, 2.4.5 and master).
func TestArgsLayout(t *testing.T) {
	var a Args
	if unsafe.Sizeof(a) != 32 || unsafe.Offsetof(a.Off) != 0 || unsafe.Offsetof(a.Len) != 8 ||
		unsafe.Offsetof(a.Flags) != 16 || unsafe.Offsetof(a.Arg) != 24 {
		t.Fatal("zfs_rewrite_args_t layout")
	}
	if IocRewrite != 0x40208303 {
		t.Fatalf("ZFS_IOC_REWRITE = %#x", IocRewrite)
	}
	if FlagPhysical != 1 || FlagSkipSnapshot != 2 || FlagSkipBRT != 4 {
		t.Fatal("flag values")
	}
}

func TestFlags(t *testing.T) {
	for fl, want := range map[Flags]uint64{{}: 0, {Physical: true}: 1, {SkipCloned: true}: 4, {Physical: true, SkipCloned: true}: 5} {
		if fl.Bits() != want {
			t.Errorf("%+v: %#x", fl, fl.Bits())
		}
	}
	if s := (Flags{Physical: true, SkipCloned: true}).String(); s != "-C -P" {
		t.Errorf("String %q", s)
	}
	v := func(a, b, c int) zfs.Version { return zfs.Version{Major: a, Minor: b, Patch: c} }
	// The kmod gates the skip flags: 2.4.4 returns EINVAL for them
	// (measured 2026-12-05).
	if got := CapabilitiesFor(v(2, 4, 4)); got != (Capabilities{Physical: true}) {
		t.Errorf("2.4.4: %+v", got)
	}
	all := Capabilities{Physical: true, SkipCloned: true, SkipSnapshot: true}
	for _, k := range []zfs.Version{v(2, 4, 5), v(2, 5, 0), v(3, 0, 0)} {
		if got := CapabilitiesFor(k); got != all {
			t.Errorf("%s: %+v", k, got)
		}
	}
	if (Capabilities{Physical: true}).Check(Flags{SkipCloned: true}) == nil || (Capabilities{}).Check(Flags{Physical: true}) == nil ||
		all.Check(Flags{Physical: true, SkipCloned: true}) != nil {
		t.Error("Check")
	}
}

func ino(t *testing.T, p string) uint64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

func write(t *testing.T, p string) uint64 {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	return ino(t, p)
}

// Files are opened beneath the member root only: a symlink anywhere on
// the path, "..", an absolute path fail; a FIFO, a directory or another
// inode are a mismatch and never opened for writing (a FIFO would block).
// Paths longer than PATH_MAX open.
func TestOpen(t *testing.T) {
	anyFS(t)
	root, outside := t.TempDir(), t.TempDir()
	a := write(t, filepath.Join(root, "dir/a.bin"))
	o := write(t, filepath.Join(outside, "dir/a.bin"))
	if err := os.Symlink(filepath.Join(outside, "dir"), filepath.Join(root, "evil")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.bin", filepath.Join(root, "dir/link")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := OpenRoot(root, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	f, err := r.Open("dir/a.bin", a)
	if err != nil {
		t.Fatal(err)
	}
	if f.St.Ino != a {
		t.Errorf("ino %d", f.St.Ino)
	}
	if fl, _ := unix.FcntlInt(uintptr(f.Fd), unix.F_GETFL, 0); fl&unix.O_ACCMODE != unix.O_RDWR {
		t.Errorf("flags %#x", fl)
	}
	unix.Close(f.Fd)

	for rel, want := range map[string]error{
		"evil/a.bin":     unix.ELOOP,  // directory swapped for a symlink
		"dir/link":       ErrMismatch, // O_PATH|O_NOFOLLOW opens the link itself
		"../x/dir/a.bin": errBadPath,
		"/etc/passwd":    errBadPath,
		"dir//a.bin":     errBadPath,
		"missing":        unix.ENOENT,
		"dir/a.bin/x":    unix.ENOTDIR,
	} {
		if _, err := r.Open(rel, o); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", rel, err, want)
		}
	}
	start := time.Now()
	if _, err := r.Open("fifo", ino(t, filepath.Join(root, "fifo"))); !errors.Is(err, ErrMismatch) || time.Since(start) > time.Second {
		t.Errorf("fifo: %v after %v", err, time.Since(start))
	}
	if _, err := r.Open("dir", ino(t, filepath.Join(root, "dir"))); !errors.Is(err, ErrMismatch) {
		t.Errorf("directory: %v", err)
	}
	if _, err := r.Open("dir/a.bin", a+1); !errors.Is(err, ErrMismatch) {
		t.Errorf("other inode: %v", err)
	}

	// 20 directories of 251 bytes: a 5 KB path, created step by step.
	var rel []string
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		n := strings.Repeat("d", 250) + string(rune('a'+i))
		rel = append(rel, n)
		if err := unix.Mkdirat(fd, n, 0o755); err != nil {
			t.Fatal(err)
		}
		nfd, err := unix.Openat(fd, n, unix.O_PATH|unix.O_DIRECTORY, 0)
		unix.Close(fd)
		if err != nil {
			t.Fatal(err)
		}
		fd = nfd
	}
	unix.Close(fd)
	longRel := strings.Join(rel, "/") + "/deep.bin"
	if err := mkfileAt(root, longRel); err != nil {
		t.Fatal(err)
	}
	dino, err := statAt(root, longRel)
	if err != nil {
		t.Fatal(err)
	}
	if f, err := r.Open(longRel, dino); err != nil {
		t.Fatalf("long path (%d bytes): %v", len(longRel), err)
	} else {
		unix.Close(f.Fd)
	}
	t.Cleanup(func() { removeAt(root, rel[0]) })
}

// mkfileAt creates rel below root step by step (rel may exceed PATH_MAX).
func mkfileAt(root, rel string) error {
	dir, name := filepath.Split(rel)
	fd, err := openDirs(root, strings.TrimSuffix(dir, "/"))
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	f, err := unix.Openat(fd, name, unix.O_CREAT|unix.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return unix.Close(f)
}

func statAt(root, rel string) (uint64, error) {
	dir, name := filepath.Split(rel)
	fd, err := openDirs(root, strings.TrimSuffix(dir, "/"))
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	err = unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	return st.Ino, err
}

func openDirs(root, rel string) (int, error) {
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		return -1, err
	}
	for c := range strings.SplitSeq(rel, "/") {
		nfd, err := unix.Openat(fd, c, unix.O_PATH|unix.O_DIRECTORY, 0)
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = nfd
	}
	return fd, nil
}

// removeAt removes the deep tree (os.RemoveAll handles long paths).
func removeAt(root, first string) { os.RemoveAll(filepath.Join(root, first)) }

// OpenRoot refuses a root that is not ZFS or on another device.
func TestOpenRoot(t *testing.T) {
	dir := t.TempDir()
	if _, err := OpenRoot(dir, 0); !errors.Is(err, ErrNotZFS) {
		t.Errorf("tmpfs root: %v", err)
	}
	anyFS(t)
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRoot(dir, st.Dev+1); !errors.Is(err, ErrOtherDevice) {
		t.Errorf("other device: %v", err)
	}
	r, err := OpenRoot(dir, st.Dev)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
}

// runChild runs Child in process with a fake ioctl.
func runChild(t *testing.T, req Request, fake func(fd int, a *Args) error) []Outcome {
	t.Helper()
	anyFS(t)
	old := ioctl
	ioctl = fake
	t.Cleanup(func() { ioctl = old })
	in, _ := json.Marshal(req)
	var out bytes.Buffer
	if err := Child(bytes.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	var res []Outcome
	dec := json.NewDecoder(&out)
	for dec.More() {
		var o Outcome
		if err := dec.Decode(&o); err != nil {
			t.Fatal(err)
		}
		res = append(res, o)
	}
	return res
}

// The child reports one line per file: rewritten, failed with the errno
// of the step, mismatch; the after-check rewrites a file changed during a
// physical rewrite again without the flag, on the same fd; an I/O error
// stops it.
func TestChild(t *testing.T) {
	root := t.TempDir()
	a := write(t, filepath.Join(root, "a"))
	grow := write(t, filepath.Join(root, "grow"))
	q := write(t, filepath.Join(root, "quota"))
	eio := write(t, filepath.Join(root, "eio"))
	after := write(t, filepath.Join(root, "after"))
	type call struct {
		ino   uint64
		args  Args
		flags uint64
	}
	var calls []call
	fake := func(fd int, args *Args) error {
		var st unix.Stat_t
		unix.Fstat(fd, &st)
		calls = append(calls, call{st.Ino, *args, args.Flags})
		switch {
		case st.Ino == grow && args.Flags&FlagPhysical != 0:
			unix.Write(fd, []byte("appended")) // a racing writer
		case st.Ino == q:
			return unix.EDQUOT
		case st.Ino == eio:
			return unix.EIO
		}
		return nil
	}
	req := Request{Members: []Member{{Path: root}}, Files: []File{
		{Rel: "a", Ino: a, Flags: FlagPhysical | FlagSkipBRT},
		{Rel: "a", Ino: a, Off: 4096, Len: 8192},
		{Rel: "grow", Ino: grow, Flags: FlagPhysical},
		{Rel: "a", Ino: a + 100},
		{Rel: "missing", Ino: 1},
		{Rel: "quota", Ino: q},
		{Member: 7, Rel: "a", Ino: a},
		{Rel: "eio", Ino: eio},
		{Rel: "after", Ino: after},
	}}
	got := runChild(t, req, fake)
	want := []Outcome{
		{I: 0},
		{I: 1},
		{I: 2, Raced: true},
		{I: 3, Op: OpOpen, Errno: syscall.ESTALE, Mismatch: true},
		{I: 4, Op: OpOpen, Errno: syscall.ENOENT},
		{I: 5, Op: OpRewrite, Errno: syscall.EDQUOT},
		{I: 6, Op: OpRoot, Errno: syscall.EINVAL},
		{I: 7, Op: OpRewrite, Errno: syscall.EIO},
	}
	if len(got) != len(want) {
		t.Fatalf("outcomes %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: %+v, want %+v", i, got[i], want[i])
		}
	}
	if len(calls) != 6 || calls[0].args != (Args{Flags: 5}) || calls[1].args != (Args{Off: 4096, Len: 8192}) ||
		calls[2].args.Flags != FlagPhysical || calls[3].ino != grow || calls[3].args.Flags != 0 {
		t.Errorf("calls %+v", calls)
	}
}

// ENOSPC stops the child like an I/O error: the pool is full, the parent
// stops it for the night.
func TestChildStopsOnNoSpace(t *testing.T) {
	root := t.TempDir()
	a := write(t, filepath.Join(root, "a"))
	b := write(t, filepath.Join(root, "b"))
	calls := 0
	got := runChild(t, Request{Members: []Member{{Path: root}}, Files: []File{{Rel: "a", Ino: a}, {Rel: "b", Ino: b}}},
		func(int, *Args) error { calls++; return unix.ENOSPC })
	if len(got) != 1 || calls != 1 || got[0] != (Outcome{I: 0, Op: OpRewrite, Errno: syscall.ENOSPC}) {
		t.Fatalf("outcomes %+v, calls %d", got, calls)
	}
}

// Runner: the child is a separate process (here the test binary), its
// results come back per file; cancelling kills it at once, also while
// it waits for something (the hook here, a long rewrite in production).
func TestRunner(t *testing.T) {
	root := t.TempDir()
	a := write(t, filepath.Join(root, "a"))
	r := Runner{Exe: os.Args[0]}
	req := Request{Members: []Member{{Path: root}}, Files: []File{{Rel: "a", Ino: a}, {Rel: "a", Ino: a + 1}}}
	out, err := r.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// tmpfs/ext4 know no ZFS_IOC_REWRITE.
	if !out[0].Done || out[0].Op != OpRewrite || (out[0].Errno != syscall.ENOTTY && out[0].Errno != syscall.EOPNOTSUPP) ||
		!out[1].Done || !out[1].Mismatch {
		t.Fatalf("outcomes %+v", out)
	}

	// A hanging child is killed (needs the test hook: go test -tags testhook).
	if hookEnabled {
		hook := filepath.Join(t.TempDir(), "hook")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(HookEnv, hook)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		out, err = r.Run(ctx, req)
		if !errors.Is(err, ErrKilled) || out[0].Done || time.Since(start) > 3*time.Second {
			t.Fatalf("killed: %v %+v after %v", err, out, time.Since(start))
		}
	}

	// A child that cannot start.
	if _, err := (Runner{Exe: "/nonexistent"}).Run(context.Background(), req); err == nil {
		t.Fatal("no error")
	}
}

// A child SIGKILLed from outside is reported as killed, as out of memory
// only if the cgroup's oom_kill count went up (here: it does not, or it
// cannot be read).
func TestRunnerKilled(t *testing.T) {
	req := Request{Members: []Member{{Path: t.TempDir()}}, Files: []File{{Rel: "a", Ino: 1}}}
	_, err := (Runner{Exe: "/bin/sh", Args: []string{"-c", "kill -9 $$"}}).Run(context.Background(), req)
	msg, _, ok := zfs.Killed(err)
	var ke *zfs.KilledError
	if !ok || !errors.As(err, &ke) || ke.OOM == zfs.OOMYes || !strings.HasPrefix(msg, "the rewrite child was killed by SIGKILL") {
		t.Fatalf("got %q %v (err %v)", msg, ok, err)
	}
}

// A child whose stdout outlives it (here a grandchild in its own session
// that reports late) makes Run give up with ErrHung; outcomes reported
// after that must not change what Run returned (no data race with the
// reader).
func TestRunnerHungKeepsOutcomes(t *testing.T) {
	req := Request{Members: []Member{{Path: t.TempDir()}}, Files: []File{{Rel: "a", Ino: 1}}}
	script := `setsid sh -c 'sleep 0.5; echo "{\"i\":0}"' & exec sleep 30`
	r := Runner{Exe: "/bin/sh", Args: []string{"-c", script}, KillWait: 100 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	out, err := r.Run(ctx, req)
	if !errors.Is(err, ErrHung) {
		t.Fatalf("err %v", err)
	}
	time.Sleep(time.Second) // the grandchild reports now
	if out[0].Done {
		t.Fatalf("outcome changed after Run returned: %+v", out[0])
	}
}
