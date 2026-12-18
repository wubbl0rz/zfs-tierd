package rewrite

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// Leased lists the inodes on the device that another process holds a
// lease on, breaking ones too; not delegations, waiters, other locks,
// other devices or the probe's own leases.
func TestLeasedTable(t *testing.T) {
	locks := filepath.Join(t.TempDir(), "locks")
	table := `1: POSIX  ADVISORY  WRITE 722 00:2d:10 0 EOF
2: FLOCK  ADVISORY  WRITE 794 00:2d:11 0 EOF
3: LEASE  ACTIVE    READ 900 00:2d:12 0 EOF
3: -> LEASE  BREAKER  UNLCK 901 00:2d:13 0 EOF
4: LEASE  BREAKING  UNLCK 900 00:2d:14 0 EOF
5: DELEG  ACTIVE    READ 77 00:2d:15 0 EOF
6: LEASE  ACTIVE    READ 900 00:2e:16 0 EOF
7: LEASE  ACTIVE    WRITE 4242 00:2d:17 0 EOF
8: LEASE  ACTIVE    READ 900 01:2d:18 0 EOF
9: LEASE  ACTIVE    READ 900 00:2d:123456789012 0 EOF
`
	if err := os.WriteFile(locks, []byte(table), 0o644); err != nil {
		t.Fatal(err)
	}
	oldLocks, oldPid := procLocks, selfPid
	procLocks, selfPid = locks, 4242
	defer func() { procLocks, selfPid = oldLocks, oldPid }()
	got, err := Leased(unix.Mkdev(0, 0x2d))
	if want := map[uint64]bool{12: true, 14: true, 123456789012: true}; err != nil || !maps.Equal(got, want) {
		t.Errorf("leased %v %v, want %v", got, err, want)
	}
	procLocks = filepath.Join(t.TempDir(), "none")
	if _, err := Leased(0); err == nil {
		t.Error("no table: no error")
	}
}

// A real lease shows in /proc/locks with the holder's pid and the file's
// device and inode.
func TestLeasedReal(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	ino := write(t, p)
	h := openFd(t, p, unix.O_RDONLY)
	if err := setLease(h, unix.F_RDLCK); err != nil {
		t.Skipf("no leases: %v", err)
	}
	var st unix.Stat_t
	if err := unix.Stat(p, &st); err != nil {
		t.Fatal(err)
	}
	if got, err := Leased(st.Dev); err != nil || got[ino] {
		t.Errorf("own lease listed: %v %v", got, err)
	}
	old := selfPid
	selfPid = -1
	defer func() { selfPid = old }()
	if got, err := Leased(st.Dev); err != nil || !got[ino] {
		t.Errorf("lease not listed: %v %v", got, err)
	}
}
