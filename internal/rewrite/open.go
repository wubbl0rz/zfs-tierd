package rewrite

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/unix"
)

// zfsSuperMagic is ZFS_SUPER_MAGIC (statfs f_type of a ZFS filesystem).
const zfsSuperMagic = 0x2fc12fc1

// resolveFlags keep every lookup beneath the directory it starts from: no
// "..", no absolute symlinks, no symlinks at all, no mount crossing, no
// /proc magic links (openat2(2)). A container root that swaps a directory
// on the path for a symlink between the plan and the rewrite gets ELOOP
// instead of a file outside the member.
const resolveFlags = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_MAGICLINKS

// pathMax is PATH_MAX: the kernel refuses longer path arguments
// (ENAMETOOLONG). Longer relative paths are resolved in steps, one
// directory fd per step.
const pathMax = 4096

// fsMagic reads the filesystem type of fd; a variable for tests on
// tmpfs.
var fsMagic = func(fd int) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return 0, err
	}
	return st.Type, nil
}

// Root is the open mountpoint of a tree member: every file of the member
// is opened relative to it.
type Root struct {
	fd   int
	Path string
	Dev  uint64
}

// OpenRoot opens the mountpoint path of a member (O_PATH) and checks that
// it is a directory of a ZFS filesystem with device dev (st_dev of the
// member as the plan saw it, scan.Tree.Dev; 0 skips that check). The
// mount identity itself is checked before every batch (scan.CheckMount);
// this pins the directory for the whole call.
func OpenRoot(path string, dev uint64) (*Root, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	r := &Root{fd: fd, Path: path, Dev: dev}
	if err := r.verify(); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return r, nil
}

// OpenDir opens the directory path (O_PATH) as a root for Stat without
// the checks of OpenRoot: zfs-tierd move resolves its targets beneath a
// member's mountpoint whose identity it verified in the mount table
// (scan.CheckMount).
func OpenDir(path string) (*Root, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return &Root{fd: fd, Path: path, Dev: st.Dev}, nil
}

// ErrNotZFS: the member root is no ZFS filesystem (anymore).
var ErrNotZFS = errors.New("not a ZFS filesystem")

// ErrOtherDevice: the member root is on another device than planned.
var ErrOtherDevice = errors.New("mountpoint shows another filesystem")

func (r *Root) verify() error {
	magic, err := fsMagic(r.fd)
	if err != nil {
		return err
	}
	if magic != zfsSuperMagic {
		return ErrNotZFS
	}
	var st unix.Stat_t
	if err := unix.Fstat(r.fd, &st); err != nil {
		return err
	}
	if r.Dev != 0 && st.Dev != r.Dev {
		return ErrOtherDevice
	}
	r.Dev = st.Dev
	return nil
}

// Close closes the root.
func (r *Root) Close() error { return unix.Close(r.fd) }

// errBadPath: a relative path the scan never produces.
var errBadPath = errors.New("invalid relative path")

// checkRel rejects absolute paths, empty components, "." and "..": the
// scan lists clean relative paths only.
func checkRel(rel string) error {
	if rel == "" || strings.HasPrefix(rel, "/") {
		return errBadPath
	}
	for c := range strings.SplitSeq(rel, "/") {
		if c == "" || c == "." || c == ".." {
			return errBadPath
		}
	}
	return nil
}

func openat2(dir int, path string, flags int) (int, error) {
	for {
		fd, err := unix.Openat2(dir, path, &unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC), Resolve: resolveFlags})
		if err != unix.EINTR {
			return fd, err
		}
	}
}

// openPath opens rel beneath r with O_PATH|O_NOFOLLOW: nothing of the
// file is touched yet (no open of a device or FIFO). A rel of PATH_MAX
// bytes or more is resolved in steps: each step opens the directories of
// a prefix below PATH_MAX (same resolve flags) and goes on from there.
func (r *Root) openPath(rel string) (int, error) {
	if err := checkRel(rel); err != nil {
		return -1, err
	}
	dir, owned := r.fd, -1
	defer func() {
		if owned >= 0 {
			unix.Close(owned)
		}
	}()
	for len(rel) >= pathMax {
		cut := strings.LastIndexByte(rel[:pathMax-1], '/')
		if cut <= 0 {
			return -1, unix.ENAMETOOLONG // a name is at most 255 bytes, cannot happen
		}
		fd, err := openat2(dir, rel[:cut], unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW)
		if err != nil {
			return -1, err
		}
		if owned >= 0 {
			unix.Close(owned)
		}
		dir, owned = fd, fd
		rel = rel[cut+1:]
	}
	return openat2(dir, rel, unix.O_PATH|unix.O_NOFOLLOW)
}

// Opened is a file opened for the rewrite.
type Opened struct {
	Fd int
	St unix.Stat_t
}

// ErrMismatch: the path holds another inode than planned, or no regular
// file (a FIFO, device, directory, or symlink swapped in): skipped as
// changed.
var ErrMismatch = errors.New("not the planned file")

// Open opens rel beneath r for the rewrite: O_PATH first, fstat (a
// regular file on the member's device with inode ino, else ErrMismatch),
// then reopened for reading and writing through /proc/self/fd (the
// inode the O_PATH fd pins, no second path lookup; openRW) with
// O_NONBLOCK and O_NOATIME. A FIFO or device is never opened for
// writing. The after-check of a rewrite with FlagPhysical reads the
// file (physical.go).
func (r *Root) Open(rel string, ino uint64) (*Opened, error) {
	pfd, err := r.openPath(rel)
	if err != nil {
		return nil, err
	}
	defer unix.Close(pfd)
	var st unix.Stat_t
	if err := unix.Fstat(pfd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Ino != ino || st.Dev != r.Dev {
		return nil, ErrMismatch
	}
	fd, err := openRW(pfd)
	if err != nil {
		return nil, err
	}
	var st2 unix.Stat_t
	if err := unix.Fstat(fd, &st2); err != nil || st2.Ino != st.Ino || st2.Dev != st.Dev {
		unix.Close(fd)
		if err == nil {
			err = fmt.Errorf("reopen: %w", ErrMismatch)
		}
		return nil, err
	}
	return &Opened{Fd: fd, St: st2}, nil
}

// Stat resolves rel beneath r with the rules of Open (no symlink on the
// path, no mount crossing, no "..": ELOOP, EXDEV, EXDEV) and returns its
// statx (inode, type, creation time) without opening the file itself
// (O_PATH). zfs-tierd move resolves its targets with it.
func (r *Root) Stat(rel string) (unix.Statx_t, error) {
	var st unix.Statx_t
	fd, err := r.openPath(rel)
	if err != nil {
		return st, err
	}
	defer unix.Close(fd)
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &st); err != nil {
		return st, err
	}
	if unix.Mkdev(st.Dev_major, st.Dev_minor) != r.Dev {
		return st, unix.EXDEV
	}
	return st, nil
}
