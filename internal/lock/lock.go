// Package lock provides the global lock that keeps two movers, or a mover
// and recover, from running at the same time.
package lock

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// DefaultPath is fixed and independent of the config, so recover works
// without one.
const DefaultPath = "/run/zfs-tierd.lock"

// ErrLocked means another process holds the lock.
var ErrLocked = errors.New("another zfs-tierd process holds the lock")

// Lock is a held flock. The kernel releases it when the process exits,
// even on SIGKILL, so it never goes stale.
type Lock struct {
	f *os.File
}

// TryLock takes the lock without waiting. It returns ErrLocked if it is
// held.
func TryLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("flock %s: %w", path, err)
	}
	return &Lock{f: f}, nil
}

// Unlock releases the lock.
func (l *Lock) Unlock() error {
	return l.f.Close()
}

// procLocks is the kernel's table of file locks; a variable for the
// tests.
var procLocks = "/proc/locks"

// Holder reports whether a process holds the lock at path and its PID,
// without taking the lock: check and a dry run must not make a run that
// starts at the same moment fail with ErrLocked. It reads /proc/locks
// (FLOCK entries of the lock file's device and inode). A missing lock
// file is not held.
func Holder(path string) (pid int, held bool, err error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("stat lock file: %w", err)
	}
	b, err := os.ReadFile(procLocks)
	if err != nil {
		return 0, false, err
	}
	pid, held = holder(string(b), uint64(unix.Major(st.Dev)), uint64(unix.Minor(st.Dev)), st.Ino)
	return pid, held, nil
}

// holder finds the flock on dev major:minor, inode ino in the text of
// /proc/locks: "1: FLOCK  ADVISORY  WRITE 1211 00:19:1226 0 EOF".
// Waiters ("1: -> FLOCK ...") do not hold it.
func holder(locks string, major, minor, ino uint64) (int, bool) {
	for _, line := range strings.Split(locks, "\n") {
		f := strings.Fields(line)
		if len(f) < 6 || f[1] != "FLOCK" {
			continue
		}
		id := strings.Split(f[5], ":")
		if len(id) != 3 {
			continue
		}
		ma, err1 := strconv.ParseUint(id[0], 16, 64)
		mi, err2 := strconv.ParseUint(id[1], 16, 64)
		in, err3 := strconv.ParseUint(id[2], 10, 64)
		pid, err4 := strconv.Atoi(f[4])
		if err1 == nil && err2 == nil && err3 == nil && err4 == nil && ma == major && mi == minor && in == ino {
			return pid, true
		}
	}
	return 0, false
}
