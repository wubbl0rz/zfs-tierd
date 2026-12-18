package rewrite

import (
	"strconv"

	"golang.org/x/sys/unix"
)

// A rewrite with FlagPhysical keeps the old logical birth time of a
// block; a write that dirties the same block during the call can keep it
// too and drop out of the next incremental send (OpenZFS #19368, fix PR
// #19370 unreleased). The child closes this per file with the
// after-check: the range is aligned to the file's block size
// (alignRange), so no write outside it can dirty a block inside it; after
// the call the block holding the EOF at open is read (its range lock
// waits for a writer inside it to finish publishing size and times), then
// ctime, mtime and size are compared with those at open (child.changed).
// A file that changed is rewritten again without FlagPhysical after a txg
// sync (child.redo). No file lease is taken: every open that meets a
// lease with O_NONBLOCK fails (GNU tar, borg, gzip, ksmbd; measured), and
// the after-check alone lost nothing in 12,000 racing calls.

// reopen opens the file of fd again through /proc/self/fd with flags
// (no path lookup: the same inode).
func reopen(fd, flags int) (int, error) {
	for {
		nfd, err := unix.Open("/proc/self/fd/"+strconv.Itoa(fd), flags|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
		if err != unix.EINTR {
			return nfd, err
		}
	}
}

// openRW opens the file of fd for reading and writing (the rewrite
// needs a write fd, the after-check reads), without updating the atime
// (O_NOATIME needs the owner or CAP_FOWNER). EAGAIN: someone else holds
// a lease on the file (a process, Samba with kernel oplocks, an NFSv4
// delegation); the caller skips the file as open. No retry: the holder
// may never let go, and every wait here is time of the batch's watchdog.
func openRW(fd int) (int, error) {
	w, err := reopen(fd, unix.O_RDWR|unix.O_NOATIME)
	if err == unix.EPERM {
		w, err = reopen(fd, unix.O_RDWR)
	}
	return w, err
}

// alignRange widens [off, off+length) to whole blocks of blk bytes
// (length 0: to the end of the file). zfs_rewrite rewrites whole blocks
// anyway, but its range lock covers the bytes asked for only: a write
// just outside an unaligned range dirties a block inside it without
// waiting for the rewrite – the race of OpenZFS #19368 without a size
// change: range locks are byte-granular, dirty buffers are per block.
func alignRange(off, length, blk uint64) (uint64, uint64) {
	if blk == 0 {
		return off, length
	}
	start := off - off%blk
	if length == 0 {
		return start, 0
	}
	end := off + length
	if r := end % blk; r != 0 {
		end += blk - r
	}
	return start, end - start
}
