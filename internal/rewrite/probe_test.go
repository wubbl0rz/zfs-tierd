package rewrite

import (
	"errors"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// Probe sees every kind of writer the kernel counts (real leases on the
// test's filesystem, generic_setlease like ZFS): an O_WRONLY fd, a
// writable shared mapping after close, another holder's write lease; not
// readers or read-only mappings. Another inode is a mismatch; leases
// that are not available are an error.
func TestProbe(t *testing.T) {
	anyFS(t)
	root := t.TempDir()
	path := func(n string) string { return filepath.Join(root, n) }
	inos := map[string]uint64{}
	for _, n := range []string{"free", "reader", "writer", "mapro", "maprw", "leased"} {
		inos[n] = write(t, path(n))
	}
	openFd(t, path("reader"), unix.O_RDONLY)
	openFd(t, path("writer"), unix.O_WRONLY)
	mapClosed(t, path("mapro"), false)
	mapClosed(t, path("maprw"), true)
	h := openFd(t, path("leased"), unix.O_RDONLY)
	if err := setLease(h, unix.F_WRLCK); err != nil {
		t.Fatal(err)
	}
	r, err := OpenRoot(root, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for n, want := range map[string]bool{"free": false, "reader": false, "writer": true, "mapro": false, "maprw": true, "leased": true} {
		got, err := r.Probe(n, inos[n])
		if err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", n, got, err, want)
		}
	}
	if _, err := r.Probe("free", inos["free"]+1000); !errors.Is(err, ErrMismatch) {
		t.Errorf("other inode: %v", err)
	}
	old := setLease
	setLease = func(int, int) error { return unix.EINVAL }
	defer func() { setLease = old }()
	if _, err := r.Probe("free", inos["free"]); !errors.Is(err, ErrNoLease) {
		t.Errorf("no leases: %v", err)
	}
}

// mapClosed maps p shared (writable or not) and closes its fd: only
// the mapping keeps the file open.
func mapClosed(t *testing.T, p string, writable bool) {
	t.Helper()
	flags, prot := unix.O_RDONLY, unix.PROT_READ
	if writable {
		flags, prot = unix.O_RDWR, unix.PROT_READ|unix.PROT_WRITE
	}
	fd, err := unix.Open(p, flags|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	m, err := unix.Mmap(fd, 0, 4, prot, unix.MAP_SHARED)
	unix.Close(fd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Munmap(m) })
}
