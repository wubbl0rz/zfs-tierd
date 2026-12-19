// Package scan walks a dataset's directory tree and finds files that are
// open for writing.
package scan

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// File is one regular file (one inode; hard links share it).
type File struct {
	Ino   uint64
	Paths []string // relative to the root, slash-separated; first one is used for rewrite
	Size  int64
	Mtime time.Time
	Ctime time.Time
	// Uid and Gid own the file: zfs rewrite fails with EDQUOT while one
	// of them is at its quota.
	Uid, Gid uint32
	// Immutable and AppendOnly are the inode flags of chattr +i and +a
	// (statx attributes): zfs rewrite cannot open such a file for writing
	// (EPERM), so it is never moved.
	Immutable, AppendOnly bool
	// Btime is when the file was created (statx btime, ZFS crtime; zero
	// if unknown), Blksize its data block size (st_blksize): the
	// inventory needs both (zfs.FileInfo).
	Btime   time.Time
	Blksize uint32
}

// AgeFrom names the time a file's age counts from (File.Age).
type AgeFrom string

const (
	AgeCreated  AgeFrom = "created"
	AgeModified AgeFrom = "modified"
	// AgeChanged: the ctime, when the creation time is unknown.
	AgeChanged AgeFrom = "changed"
)

// Age is the time min_age counts from: the newer of the creation and the
// modification time, the ctime if the creation time is unknown. mv,
// chmod, chown and xattrs change only the ctime; a copy (cp -a, rsync
// -a) is a new file with a new creation time. Whole seconds decide
// between the two (the tree keeps the creation time in seconds).
func (f *File) Age() (time.Time, AgeFrom) {
	switch {
	case f.Btime.IsZero():
		return f.Ctime, AgeChanged
	case f.Mtime.Unix() > f.Btime.Unix():
		return f.Mtime, AgeModified
	}
	return f.Btime, AgeCreated
}

// Unreadable is an entry below the root the walk could not read (EIO on
// a damaged pool): a directory it could not open or list, or an entry it
// could not stat. It is skipped with everything below it. Rel is
// relative to the root.
type Unreadable struct {
	Rel string
	Err error
}

// readDirFault makes reading the directory at an absolute path fail
// with the error it returns, nil: none (set in tests; the testhook build
// sets it from UnreadableHookEnv).
var readDirFault func(string) error

// UnreadableHookEnv names directories (absolute paths, separated by
// ":") whose reading fails with EIO in binaries built with the testhook
// tag.
const UnreadableHookEnv = "ZFS_TIERD_TEST_UNREADABLE"

// Walk lists the regular files under root. It does not follow symlinks,
// does not cross into other filesystems (child datasets) and skips .zfs.
// Entries that vanish during the walk are ignored. An entry below root
// that cannot be read (stat, or open and list a directory) is skipped and
// recorded in Tree.Unreadable; only an unreadable root fails the walk.
// Paths longer than PATH_MAX are listed like any other: the walk works
// with directory file descriptors, and the rewrite resolves the relative
// path in steps (rewrite.Root.Open).
//
// Mountpoints below root are taken from the mount table and skipped by
// their path, without a stat: an NFS, SMB or sshfs mount inside the tree
// whose server is gone would block the walk.
func Walk(root string) (*Tree, error) {
	return walk(root, MountInfo, time.Time{})
}

// WalkChanged is Walk keeping only the files whose ctime is not before
// since (the correction run): the other files are not held.
func WalkChanged(root string, since time.Time) (*Tree, error) {
	return walk(root, MountInfo, since)
}

// mountsBelow returns the mountpoints strictly below root in the mount
// table mountinfo (directories and files: a bind mount may cover a file).
func mountsBelow(mountinfo, root string) (map[string]bool, error) {
	ms, err := readMounts(mountinfo)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSuffix(filepath.Clean(root), "/") + "/"
	below := map[string]bool{}
	for _, m := range ms {
		if strings.HasPrefix(m.point, prefix) {
			below[m.point] = true
		}
	}
	return below, nil
}

func walk(root, mountinfo string, since time.Time) (*Tree, error) {
	var rst syscall.Stat_t
	if err := syscall.Lstat(root, &rst); err != nil {
		return nil, fmt.Errorf("stat %s: %w", root, err)
	}
	mounts, err := mountsBelow(mountinfo, root)
	if err != nil {
		return nil, fmt.Errorf("mount table: %w", err)
	}
	root = filepath.Clean(root)
	t := NewTree(root, uint64(rst.Dev))
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", root, err)
	}
	var rx unix.Statx_t
	if unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_INO|unix.STATX_BTIME, &rx) == nil {
		t.SetDirIdent(RootDir, rx.Ino, btimeOf(&rx))
	}
	w := &walker{t: t, mounts: mounts, since: since, rootFD: fd, mountDepth: map[int]bool{}}
	for m := range mounts {
		w.mountDepth[strings.Count(m[len(strings.TrimSuffix(root, "/")):], "/")] = true
	}
	defer unix.Close(fd)
	if err := w.walk(); err != nil {
		return nil, err
	}
	t.Done()
	return t, nil
}

// maxOpenDirs is how many directory fds a walk holds besides the root's
// (a variable for tests). Deeper directories close their ancestors'
// fds; a walk back up reopens them beneath the root, so a chain
// deeper than RLIMIT_NOFILE can't exhaust the fds.
var maxOpenDirs = 64

// walker walks a tree with directory file descriptors (openat, statx
// relative to the directory): paths longer than PATH_MAX are walked like
// any other. It is iterative and holds at most maxOpenDirs+1 fds, so the
// depth of the tree does not matter. Directories and their entries are
// visited in lexical order, like filepath.WalkDir.
type walker struct {
	t      *Tree
	rootFD int
	mounts map[string]bool // absolute paths
	// mountDepth: the depths (components below the root) of mounts, so
	// most entries need no path built for the mount check.
	mountDepth map[int]bool
	since      time.Time // files with an older ctime are left out
}

// frame is a directory being listed.
type frame struct {
	fd    int // -1: closed to bound the fds in use (maxOpenDirs)
	idx   int32
	depth int // components below the root
	names []string
	next  int
}

// walk lists the whole tree. Only an unreadable root fails it.
func (w *walker) walk() error {
	names, err := w.list(w.rootFD, RootDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // removed while we were looking
	}
	if err != nil {
		return fmt.Errorf("read directory %s: %w", w.t.Root, err)
	}
	stack := []frame{{fd: w.rootFD, idx: RootDir, names: names}}
	// The open fds besides the root's are those of the top open frames
	// (closing starts at the bottom, reopening happens at the top).
	open := 0
	for len(stack) > 0 {
		f := &stack[len(stack)-1]
		if f.next == len(f.names) {
			if f.fd >= 0 && f.idx != RootDir {
				unix.Close(f.fd)
				open--
			}
			stack = stack[:len(stack)-1]
			continue
		}
		name := f.names[f.next]
		f.next++
		if f.fd < 0 {
			fd, err := w.reopen(f.idx)
			if err != nil {
				f.next = len(f.names)
				if !gone(err) {
					w.unreadable(f.idx, err)
				}
				continue
			}
			f.fd = fd
			open++
		}
		if w.mountDepth[f.depth+1] && w.mounted(w.rel(f.idx, name)) {
			// Another filesystem (a child dataset, NFS, a bind mount):
			// never looked at, not even stat()ed.
			continue
		}
		if f.idx == RootDir && name == ".zfs" {
			continue
		}
		cfd, d := w.entry(f.fd, f.idx, name)
		if cfd < 0 {
			continue
		}
		cnames, err := w.list(cfd, d)
		if err != nil {
			unix.Close(cfd)
			if !errors.Is(err, fs.ErrNotExist) { // else removed while we were looking
				// Not even the part read is kept: the directory is
				// skipped as a whole (Tree.Unreadable).
				w.unreadable(d, err)
			}
			continue
		}
		stack = append(stack, frame{fd: cfd, idx: d, depth: f.depth + 1, names: cnames})
		if open++; open > maxOpenDirs {
			low := &stack[len(stack)-open]
			unix.Close(low.fd)
			low.fd = -1
			open--
		}
	}
	return nil
}

// list reads the names of the directory fd (index idx), sorted; fd
// stays open.
func (w *walker) list(fd int, idx int32) ([]string, error) {
	if readDirFault != nil {
		if err := readDirFault(w.t.Abs(w.t.dirPath(idx, &dirCache{}))); err != nil {
			return nil, err
		}
	}
	// Readdirnames on a dup: closing the os.File closes its own fd.
	dup, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dup), "")
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

// reopen opens directory idx again beneath the root, with the resolve
// rules of the rewrite (no symlinks, no mount crossing, no ".."), and
// checks it is still the directory the walk saw.
func (w *walker) reopen(idx int32) (int, error) {
	fd, err := openBeneath(w.rootFD, w.t.dirPath(idx, &dirCache{}), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW)
	if err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Ino != w.t.dirs[idx].ino || st.Dev != w.t.Dev {
		unix.Close(fd)
		return -1, unix.ESTALE
	}
	return fd, nil
}

// gone reports whether err of a reopen means the directory was removed
// or replaced (by a symlink, a mountpoint, another directory) since the
// walk listed it: skipped like a vanished entry.
func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || err == unix.ENOTDIR || err == unix.ELOOP || err == unix.EXDEV || err == unix.ESTALE
}

// rel is the path of name in directory idx, relative to the root.
func (w *walker) rel(idx int32, name string) string {
	d := w.t.dirPath(idx, &dirCache{})
	if d == "" {
		return name
	}
	return d + "/" + name
}

// unreadable records directory idx as unreadable.
func (w *walker) unreadable(idx int32, err error) {
	w.t.Unreadable = append(w.t.Unreadable, Unreadable{Rel: w.t.dirPath(idx, &dirCache{}), Err: err})
}

// mounted reports whether the entry at r (relative to the root) is a
// mountpoint of the table. path.Join: with the root "/" a plain
// concatenation gives "//proc", which never matches.
func (w *walker) mounted(r string) bool {
	return w.mounts[path.Join(w.t.Root, r)]
}

// entry handles name in the directory dfd (index dir in the tree). For a
// directory it returns its open fd and index, else -1.
func (w *walker) entry(dfd int, dir int32, name string) (int, int32) {
	// statx instead of lstat: the same call, plus the attributes
	// immutable and append-only and the creation time.
	var st unix.Statx_t
	if err := unix.Statx(dfd, name, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &st); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			w.t.Unreadable = append(w.t.Unreadable, Unreadable{Rel: w.rel(dir, name), Err: err})
		}
		return -1, 0
	}
	if unix.Mkdev(st.Dev_major, st.Dev_minor) != w.t.Dev {
		return -1, 0 // a mountpoint the table did not list
	}
	switch uint32(st.Mode) & syscall.S_IFMT {
	case syscall.S_IFDIR:
		fd, err := unix.Openat(dfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) && err != unix.ENOTDIR && err != unix.ELOOP { // else removed or replaced meanwhile
				w.t.Unreadable = append(w.t.Unreadable, Unreadable{Rel: w.rel(dir, name), Err: err})
			}
			return -1, 0
		}
		var fst unix.Stat_t
		if unix.Fstat(fd, &fst) != nil || fst.Ino != st.Ino || fst.Dev != w.t.Dev {
			unix.Close(fd)
			return -1, 0 // replaced between statx and open
		}
		d := w.t.AddDir(dir, name)
		w.t.SetDirIdent(d, st.Ino, btimeOf(&st))
		return fd, d
	case syscall.S_IFREG:
	default:
		return -1, 0
	}
	ctime := time.Unix(st.Ctime.Sec, int64(st.Ctime.Nsec))
	if ctime.Before(w.since) {
		return -1, 0
	}
	f := fileOf(&st)
	w.t.AddFile(dir, name, &f, st.Nlink)
	return -1, 0
}

// fileOf is the File of a regular file's statx.
func fileOf(st *unix.Statx_t) File {
	return File{
		Ino:        st.Ino,
		Size:       int64(st.Size),
		Mtime:      time.Unix(st.Mtime.Sec, int64(st.Mtime.Nsec)),
		Ctime:      time.Unix(st.Ctime.Sec, int64(st.Ctime.Nsec)),
		Uid:        st.Uid,
		Gid:        st.Gid,
		Immutable:  st.Attributes&unix.STATX_ATTR_IMMUTABLE != 0,
		AppendOnly: st.Attributes&unix.STATX_ATTR_APPEND != 0,
		Blksize:    st.Blksize,
		Btime:      btimeOf(st),
	}
}

// btimeOf returns the creation time of st, zero if statx did not report
// it.
func btimeOf(st *unix.Statx_t) time.Time {
	if st.Mask&unix.STATX_BTIME == 0 {
		return time.Time{}
	}
	return time.Unix(st.Btime.Sec, int64(st.Btime.Nsec))
}

// Abs returns the absolute path of a relative path in the tree.
func (t *Tree) Abs(rel string) string { return filepath.Join(t.Root, filepath.FromSlash(rel)) }

// Stat re-reads one file at rel beneath root, the mountpoint of a
// filesystem with device dev (Tree.Root, Tree.Dev). ok is false if the
// path is gone, now holds a different inode, or leads through a symlink
// or another filesystem (statBeneath).
func Stat(root string, dev uint64, rel string, ino uint64) (ctime time.Time, size int64, ok bool) {
	var st unix.Statx_t
	if !statFile(root, dev, rel, ino, &st) {
		return time.Time{}, 0, false
	}
	return time.Unix(st.Ctime.Sec, int64(st.Ctime.Nsec)), int64(st.Size), true
}

// Info re-reads size, creation time and block size of one file (what
// the inventory needs, zfs.FileInfo), like Stat.
func Info(root string, dev uint64, rel string, ino uint64) (size int64, btime time.Time, blksize uint32, ok bool) {
	var st unix.Statx_t
	if !statFile(root, dev, rel, ino, &st) {
		return 0, time.Time{}, 0, false
	}
	if st.Mask&unix.STATX_BTIME != 0 {
		btime = time.Unix(st.Btime.Sec, int64(st.Btime.Nsec))
	}
	return int64(st.Size), btime, st.Blksize, true
}

// FileState is what changes when a file is written: ctime, mtime (ns)
// and size. Comparable with ==.
type FileState struct {
	Ctime, Mtime int64
	Size         int64
}

// StatState reads the FileState of one file, like Stat.
func StatState(root string, dev uint64, rel string, ino uint64) (FileState, bool) {
	var st unix.Statx_t
	if !statFile(root, dev, rel, ino, &st) {
		return FileState{}, false
	}
	return FileState{Ctime: st.Ctime.Sec*1e9 + int64(st.Ctime.Nsec), Mtime: st.Mtime.Sec*1e9 + int64(st.Mtime.Nsec),
		Size: int64(st.Size)}, true
}

// statFile is statBeneath requiring a regular file with inode ino.
func statFile(root string, dev uint64, rel string, ino uint64, st *unix.Statx_t) bool {
	return statBeneath(root, dev, rel, st) == nil && st.Ino == ino && uint32(st.Mode)&syscall.S_IFMT == syscall.S_IFREG
}

// statBeneath reads the statx of rel beneath root with the resolve rules
// of the rewrite (no symlink anywhere on the path, no mount crossing, no
// ".."; paths of any length): a directory swapped for a symlink into the
// host (a hung NFS mount) is never followed. root itself must be a
// directory on device dev.
func statBeneath(root string, dev uint64, rel string, st *unix.Statx_t) error {
	rfd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(rfd)
	var rst unix.Stat_t
	if err := unix.Fstat(rfd, &rst); err != nil {
		return err
	}
	if rst.Dev != dev {
		return unix.EXDEV
	}
	fd, err := openBeneath(rfd, rel, unix.O_PATH|unix.O_NOFOLLOW)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS|unix.STATX_BTIME, st); err != nil {
		return err
	}
	if unix.Mkdev(st.Dev_major, st.Dev_minor) != dev {
		return unix.EXDEV
	}
	return nil
}
