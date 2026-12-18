// Package fsx writes the config and the state files safely and checks who
// can change them.
package fsx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// fsync is (*os.File).Sync; tests count the calls.
var fsync = (*os.File).Sync

// WriteAtomic writes data to path with mode perm: a new temporary file
// in the same directory (O_EXCL, never through a planted symlink), its
// fsync, a rename over path, then an fsync of the directory. A crash
// leaves the old or the new content, never an empty or partial file.
func WriteAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Chmod(perm)
	}
	if werr == nil {
		werr = fsync(f)
	}
	if err := errors.Join(werr, f.Close()); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return SyncDir(dir)
}

// WriteTemp writes data to a new file in dir, named after pattern as
// os.CreateTemp does, with mode 0600 (O_EXCL). It returns its path.
func WriteTemp(dir, pattern string, data []byte) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	_, werr := f.Write(data)
	if err := errors.Join(werr, f.Close()); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// ReplaceWith renames the file tmp over path, the last step of
// WriteAtomic for a temporary file written by someone else (an editor):
// tmp gets owner uid:gid (-1: unchanged) and mode perm, its fsync, the
// rename, then an fsync of the directory.
func ReplaceWith(path, tmp string, perm os.FileMode, uid, gid int) error {
	f, err := os.OpenFile(tmp, os.O_RDWR|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	err = f.Chown(uid, gid)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil {
		err = fsync(f)
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return SyncDir(filepath.Dir(path))
}

// SyncDir fsyncs the directory dir (a rename or create in it is durable
// afterwards).
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(fsync(d), d.Close())
}

// MkdirState creates the state directory dir (and missing parents) with
// mode 0700.
func MkdirState(dir string) error { return os.MkdirAll(dir, 0o700) }

// OpenAppend opens the state file path for reading and appending,
// creating it with mode 0600. It never follows a symlink (O_NOFOLLOW)
// and refuses anything but a regular file with one link: a FIFO, a
// device or a hard link to another file planted there.
func OpenAppend(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		f.Close()
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		f.Close()
		return nil, fmt.Errorf("%s: not a regular file with a single link", path)
	}
	return f, nil
}

// UnsafeError says that a file or directory zfs-tierd trusts, or one
// above it, can be changed by somebody other than root.
type UnsafeError struct {
	What    string // "config file", "state directory", "binary"
	Target  string // the path checked
	Path    string // the offending path: Target or a directory above it
	Problem string // "owned by uid 1000", "writable by others" …
}

func (e *UnsafeError) Error() string {
	if e.Path != e.Target {
		return fmt.Sprintf("directory %s of the %s is %s", e.Path, e.What, e.Problem)
	}
	return fmt.Sprintf("%s %s is %s", e.What, e.Path, e.Problem)
}

// CheckOwner checks that target and every directory above it, up to
// "/", is owned by root (or uid, for tests: 0 is always fine) and not
// writable by group or others. Allowed: a group with gid 0, and the
// sticky bit on a world-writable directory above target owned by root
// (/tmp: others cannot replace what root owns there). Both the path as
// given and the path with symlinks resolved are checked. A target that
// does not exist yet is checked from the directory it would be created
// in. Other errors (EACCES) are returned as they are.
func CheckOwner(what, target string, uid uint32) error {
	abs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	if err := checkChain(what, abs, abs, uid); err != nil {
		return err
	}
	real, err := resolve(abs)
	if err != nil {
		return err
	}
	if real != abs {
		return checkChain(what, abs, real, uid)
	}
	return nil
}

// resolve resolves the symlinks of abs, of its existing part if the end
// does not exist.
func resolve(abs string) (string, error) {
	rest := ""
	p := abs
	for {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			return filepath.Join(real, rest), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || p == "/" {
			return "", err
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = filepath.Dir(p)
	}
}

// checkChain checks p and every directory above it (target is what the
// error names).
func checkChain(what, target, p string, uid uint32) error {
	first := true
	for {
		var st syscall.Stat_t
		err := syscall.Lstat(p, &st)
		switch {
		case errors.Is(err, fs.ErrNotExist) && first:
			// Not there yet: created later in its directory.
		case err != nil:
			return &os.PathError{Op: "lstat", Path: p, Err: err}
		default:
			first = false
			if problem := unsafe(&st, p == target, uid); problem != "" {
				return &UnsafeError{What: what, Target: target, Path: p, Problem: problem}
			}
		}
		if p == "/" {
			return nil
		}
		p = filepath.Dir(p)
	}
}

// unsafe says why st lets another user than root change it ("" if
// nothing). leaf: st is the target itself (no sticky-bit exception).
func unsafe(st *syscall.Stat_t, leaf bool, uid uint32) string {
	if st.Uid != 0 && st.Uid != uid {
		return fmt.Sprintf("owned by uid %d", st.Uid)
	}
	if st.Mode&syscall.S_IFMT == syscall.S_IFLNK {
		return "" // a symlink's mode means nothing
	}
	if !leaf && st.Mode&syscall.S_IFMT == syscall.S_IFDIR && st.Mode&syscall.S_ISVTX != 0 {
		return "" // sticky: others cannot replace what root owns in it
	}
	if st.Mode&0o002 != 0 {
		return "writable by others"
	}
	if st.Mode&0o020 != 0 && st.Gid != 0 {
		return fmt.Sprintf("writable by group %d", st.Gid)
	}
	return ""
}

// WriteTest tries to write a block into the state directory dir, or into
// its nearest existing parent while dir does not exist yet (the runs
// create it). It returns the directory it tried. The file has no name
// (O_TMPFILE) and goes with its close; a filesystem without O_TMPFILE
// gets a named one, removed at once. Full, read-only or immutable: an
// error.
func WriteTest(dir string) (string, error) {
	for {
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		up := filepath.Dir(dir)
		if up == dir {
			break
		}
		dir = up
	}
	block := make([]byte, 4096)
	fd, err := unix.Open(dir, unix.O_TMPFILE|unix.O_WRONLY|unix.O_CLOEXEC, 0o600)
	if err == nil {
		f := os.NewFile(uintptr(fd), dir)
		_, werr := f.Write(block)
		return dir, errors.Join(werr, f.Close())
	}
	if !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EISDIR) {
		return dir, &os.PathError{Op: "write test", Path: dir, Err: err}
	}
	f, err := os.CreateTemp(dir, ".zfs-tierd-write-test.*")
	if err != nil {
		return dir, err
	}
	_, werr := f.Write(block)
	return dir, errors.Join(werr, f.Close(), os.Remove(f.Name()))
}
