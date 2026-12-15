package rewrite

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/zfs"
)

// ChildCommand is the hidden subcommand that runs the ioctls (Child).
const ChildCommand = "rewrite-child"

// Member is the root of one tree member in a Request.
type Member struct {
	Path string `json:"path"` // mountpoint
	Dev  uint64 `json:"dev"`  // st_dev as planned, 0: any
}

// File is one rewrite of a Request: a whole file (Len 0) or a range.
type File struct {
	Member int    `json:"m"` // index into Request.Members
	Rel    string `json:"p"` // path relative to the member's mountpoint
	Ino    uint64 `json:"i"` // inode as planned
	Off    uint64 `json:"o,omitempty"`
	Len    uint64 `json:"l,omitempty"` // 0: to the end of the file
	Flags  uint64 `json:"f,omitempty"` // Flag*
}

// Request is the input of the child: the files in order.
type Request struct {
	// Pool of the members: a file found changed after a rewrite with
	// FlagPhysical is rewritten again only after a txg sync of it
	// (syncPool; "": no sync, unit tests).
	Pool    string   `json:"pool,omitempty"`
	Members []Member `json:"members"`
	Files   []File   `json:"files"`
}

// Op says which step of a rewrite failed.
const (
	OpRoot    = "root"    // opening or checking the member root
	OpOpen    = "open"    // resolving or opening the file
	OpRewrite = "rewrite" // the ioctl
)

// Outcome is the result of one File, one JSON line on the child's stdout.
type Outcome struct {
	I int `json:"i"` // index into Request.Files
	// Op and Errno describe a failure ("" and 0: rewritten).
	Op    string        `json:"op,omitempty"`
	Errno syscall.Errno `json:"e,omitempty"`
	// Mismatch: the path holds no regular file with the planned inode
	// (anymore): skipped as changed, nothing was opened for writing.
	Mismatch bool `json:"x,omitempty"`
	// Raced: the file changed (ctime, mtime or size by fstat on the same
	// fd) during a rewrite with FlagPhysical; it was rewritten again
	// without FlagPhysical (the after-check, OpenZFS #19368), with result
	// AgainErrno (0: done).
	Raced      bool          `json:"r,omitempty"`
	AgainErrno syscall.Errno `json:"a,omitempty"`

	// Done is set by the parent for every outcome the child reported;
	// files without one were not reached (the child was killed or
	// stopped after an I/O error).
	Done bool `json:"-"`
	// Lost is set by the parent for the file the child was working on
	// when it died on its own (killed from outside, crashed): the rewrite
	// may be cut short. Errno is 0; the file failed with Lost.
	Lost error `json:"-"`
}

// Failed reports whether the rewrite failed (not skipped as mismatch),
// the rewrite without FlagPhysical after a race included.
func (o Outcome) Failed() bool {
	return o.Lost != nil || (o.Errno != 0 && !o.Mismatch) || (o.Errno == 0 && o.Raced && o.AgainErrno != 0)
}

// Err is the failure as an error, nil if none.
func (o Outcome) Err() error {
	if o.Lost != nil {
		return o.Lost
	}
	if o.Errno == 0 {
		if o.Raced && o.AgainErrno != 0 {
			return fmt.Errorf("%s without -P after a change during -P: %w", OpRewrite, o.AgainErrno)
		}
		return nil
	}
	return fmt.Errorf("%s: %w", o.Op, o.Errno)
}

// HookEnv names a program the child runs before every ioctl, for the
// integration tests only (a slow or hanging rewrite, a write racing it;
// read only by binaries built with the testhook tag):
// argv is the absolute path, the flags in hex, the offset and the length.
const HookEnv = "ZFS_TIERD_TEST_REWRITE_HOOK"

// Child is the hidden subcommand: it reads a Request from in, rewrites
// file by file and writes one Outcome per file to out as soon as it is
// done. It stops after an I/O error (EIO) or ENOSPC: the pool gets no
// more work. It returns a non-nil error only if the request cannot be
// read or the results cannot be written.
func Child(in io.Reader, out io.Writer) error {
	var req Request
	if err := json.NewDecoder(in).Decode(&req); err != nil {
		return fmt.Errorf("read request: %w", err)
	}
	w := bufio.NewWriter(out)
	enc := json.NewEncoder(w)
	roots := make([]*Root, len(req.Members))
	rootErr := make([]error, len(req.Members))
	defer func() {
		for _, r := range roots {
			if r != nil {
				r.Close()
			}
		}
	}()
	c := &child{hook: hookProgram(), pool: req.Pool}
	for i, f := range req.Files {
		o := Outcome{I: i}
		if f.Member < 0 || f.Member >= len(roots) {
			o.Op, o.Errno = OpRoot, unix.EINVAL
		} else {
			if roots[f.Member] == nil && rootErr[f.Member] == nil {
				m := req.Members[f.Member]
				roots[f.Member], rootErr[f.Member] = OpenRoot(m.Path, m.Dev)
			}
			if err := rootErr[f.Member]; err != nil {
				o.Op, o.Errno = OpRoot, errnoOf(err)
				if errors.Is(err, ErrNotZFS) || errors.Is(err, ErrOtherDevice) {
					o.Mismatch = true
				}
			} else {
				c.rewriteOne(roots[f.Member], f, &o)
			}
		}
		if err := enc.Encode(o); err != nil {
			return err
		}
		if err := w.Flush(); err != nil {
			return err
		}
		if stops(o.Errno) || stops(o.AgainErrno) {
			break
		}
	}
	return nil
}

// stops reports whether errno ends the request: an I/O error, or no space
// left on the pool (the parent stops the pool for the night).
func stops(errno syscall.Errno) bool { return errno == unix.EIO || errno == unix.ENOSPC }

// errnoOf maps err to an errno (EINVAL if it carries none).
func errnoOf(err error) syscall.Errno {
	var e syscall.Errno
	if errors.As(err, &e) {
		return e
	}
	return unix.EINVAL
}

// child is the state of Child across files.
type child struct {
	hook string // test hook (HookEnv), "" in release builds
	pool string // Request.Pool
	buf  []byte // the after-check's read buffer
}

// state is what changes when a file is written.
type state struct {
	ctime, mtime unix.Timespec
	size         int64
}

func stateOf(st *unix.Stat_t) state { return state{st.Ctim, st.Mtim, st.Size} }

// rewriteOne opens and rewrites one file.
func (c *child) rewriteOne(r *Root, f File, o *Outcome) {
	of, err := r.Open(f.Rel, f.Ino)
	if err != nil {
		o.Op, o.Errno = OpOpen, errnoOf(err)
		o.Mismatch = errors.Is(err, ErrMismatch)
		if o.Mismatch {
			o.Errno = unix.ESTALE
		}
		return
	}
	fd := of.Fd
	defer unix.Close(fd)
	if c.hook != "" {
		runHook(c.hook, r.Path+"/"+f.Rel, f)
	}
	a := Args{Off: f.Off, Len: f.Len, Flags: f.Flags}
	if f.Flags&FlagPhysical == 0 {
		if err := rewriteRetry(fd, &a); err != nil {
			o.Op, o.Errno = OpRewrite, errnoOf(err)
		}
		return
	}
	c.physical(fd, &of.St, a, o)
}

// physical rewrites the range a of the file of fd with FlagPhysical and
// the after-check (physical.go; OpenZFS #19368). st is the state at
// open: the hook's writes count as racing the rewrite.
func (c *child) physical(fd int, st *unix.Stat_t, a Args, o *Outcome) {
	before := stateOf(st)
	blk := uint64(max(st.Blksize, 0))
	a.Off, a.Len = alignRange(a.Off, a.Len, blk)
	if err := rewriteRetry(fd, &a); err != nil {
		o.Op, o.Errno = OpRewrite, errnoOf(err)
		return
	}
	// The after-check: a write racing the call can keep an old logical
	// birth time; one that changed the file is found here and the range
	// is rewritten again without FlagPhysical.
	if !c.changed(fd, before, a, blk) {
		return
	}
	c.redo(fd, &Args{Off: a.Off, Len: a.Len, Flags: a.Flags &^ FlagPhysical}, o)
}

// redo rewrites the range a without FlagPhysical after a race (Raced).
// The txg of the race is synced first: the racing write
// left its block dirty with the rewrite mark of the first call, and
// zfs_rewrite skips blocks already dirty in the open txg, so a redo in
// the same txg would change nothing and the block would still keep its
// old birth time (measured 2026-12-05: 25 of 4000 races lost that way).
func (c *child) redo(fd int, a *Args, o *Outcome) {
	o.Raced = true
	if c.pool != "" {
		if err := syncPool(c.pool); err != nil {
			o.AgainErrno = errnoOf(err)
			return
		}
	}
	if err := rewriteRetry(fd, a); err != nil {
		o.AgainErrno = errnoOf(err)
	}
}

// syncPool waits until everything dirty in pool is on disk (zpool sync:
// a txg sync, unlike syncfs/fsync, which only commit the ZIL); a
// variable for tests. zpool is found like the parent finds it (PATH,
// then /usr/sbin, /sbin): cron's PATH often lacks it.
var syncPool = func(pool string) error {
	cmd := exec.Command(zfs.Resolve("zpool"), "sync", pool)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		// Not EIO: that would stop the pool for the night.
		return unix.EAGAIN
	}
	return nil
}

// changed reports whether the file of fd changed (ctime, mtime, size)
// since before. It first reads the block that held the EOF at open, if
// the range reaches it: zfs_write publishes size and times only at its
// very end, after it dirtied the block, and the read's range lock waits
// for every writer inside that block (an fstat right after the call
// missed 18–43 % of the real races, measured on ZFS 2.4.4). A failing
// read counts as changed.
func (c *child) changed(fd int, before state, a Args, blk uint64) bool {
	if before.size > 0 {
		b := max(blk, 4096)
		eofBlk := (uint64(before.size) - 1) / b * b
		if a.Len == 0 || a.Off+a.Len > eofBlk {
			if uint64(len(c.buf)) < b {
				c.buf = make([]byte, b)
			}
			if _, err := unix.Pread(fd, c.buf[:b], int64(eofBlk)); err != nil {
				return true
			}
		}
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return true
	}
	return stateOf(&st) != before
}

// runHook runs the test hook (HookEnv) and waits for it.
func runHook(hook, abs string, f File) {
	cmd := exec.Command(hook, abs, strconv.FormatUint(f.Flags, 16), strconv.FormatUint(f.Off, 10), strconv.FormatUint(f.Len, 10))
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	_ = cmd.Run()
}
