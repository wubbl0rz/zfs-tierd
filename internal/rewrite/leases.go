package rewrite

import (
	"bufio"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// procLocks is the kernel's table of file locks and leases; a variable
// for tests.
var procLocks = "/proc/locks"

// selfPid is the pid whose leases Leased ignores (the probe's own); a
// variable for tests.
var selfPid = os.Getpid()

// Leased returns the inodes on device dev that another process holds a
// file lease on (F_SETLEASE: a process, Samba with kernel oplocks), from
// /proc/locks. A lease needs an open file, so these files are open. The
// probe counts them open without opening them: an open that conflicts
// with a lease starts its break (SIGIO to the holder, whose default
// action ends it; the kernel removes the lease after
// fs.lease-break-time). NFSv4 delegations (DELEG) are not listed: a
// client may keep one on a file it closed long ago; the rewrite's open
// recalls it and skips the file as open (EAGAIN).
func Leased(dev uint64) (map[uint64]bool, error) {
	f, err := os.Open(procLocks)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	major, minor := uint64(unix.Major(dev)), uint64(unix.Minor(dev))
	leased := map[uint64]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// "11: LEASE  ACTIVE    READ 927606 00:21:487199 0 EOF"; a
		// waiter's line has "->" after the id.
		fs := strings.Fields(sc.Text())
		if len(fs) < 6 || fs[1] != "LEASE" || fs[4] == strconv.Itoa(selfPid) {
			continue
		}
		id := strings.Split(fs[5], ":")
		if len(id) != 3 {
			continue
		}
		ma, err1 := strconv.ParseUint(id[0], 16, 32)
		mi, err2 := strconv.ParseUint(id[1], 16, 32)
		ino, err3 := strconv.ParseUint(id[2], 10, 64)
		if err1 == nil && err2 == nil && err3 == nil && ma == major && mi == minor {
			leased[ino] = true
		}
	}
	return leased, sc.Err()
}
