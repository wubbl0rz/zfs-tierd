package rewrite

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// ErrNoLease: file leases are not available (fs.leases-enable=0, no
// CAP_LEASE and not the owner): open files cannot be probed.
var ErrNoLease = errors.New("file leases are not available")

// setLease wraps F_SETLEASE; a variable for tests.
var setLease = func(fd, typ int) error {
	_, err := unix.FcntlInt(uintptr(fd), unix.F_SETLEASE, typ)
	return err
}

// Probe reports whether someone else has the file rel (inode ino) open
// for writing, without reading or changing it: the open-file detection of
// the plan and of every batch. A read lease (F_SETLEASE F_RDLCK) on an
// O_RDONLY fd is granted only if nobody has the file open for writing –
// processes (also in containers), shared writable mappings after close,
// the kernel NFS server's file cache, ksmbd, loop devices – and it is
// released at once. An open that meets another holder's write lease or an
// NFSv4 write delegation (EAGAIN) counts as open for writing too. A file
// that is not the planned one (anymore) gives ErrMismatch; leases that
// are not available give an error wrapping ErrNoLease.
//
// Not seen: running programs (they deny writes, they are not writers;
// Running lists them, the rewrite skips them with ETXTBSY), another
// holder's read lease (it does not conflict with ours; Leased lists it,
// the rewrite's open fails with EAGAIN) and which process holds the file.
func (r *Root) Probe(rel string, ino uint64) (bool, error) {
	pfd, err := r.openPath(rel)
	if err != nil {
		return false, err
	}
	defer unix.Close(pfd)
	var st unix.Stat_t
	if err := unix.Fstat(pfd, &st); err != nil {
		return false, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Ino != ino || st.Dev != r.Dev {
		return false, ErrMismatch
	}
	fd, err := reopen(pfd, unix.O_RDONLY|unix.O_NOATIME)
	if err == unix.EPERM {
		fd, err = reopen(pfd, unix.O_RDONLY)
	}
	switch {
	case err == unix.EAGAIN:
		return true, nil
	case err != nil:
		return false, err
	}
	defer unix.Close(fd)
	switch err := setLease(fd, unix.F_RDLCK); err {
	case nil:
		_ = setLease(fd, unix.F_UNLCK)
		return false, nil
	case unix.EAGAIN:
		return true, nil
	default:
		return false, fmt.Errorf("%w: %w", ErrNoLease, err)
	}
}
