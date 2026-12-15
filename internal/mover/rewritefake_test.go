package mover

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

// The unit tests have no ZFS: every rewrite goes through the test's
// zfs.Runner as the command "zfs rewrite [-C] [-P] [-o <off> -l <len>]
// <path>", one per file, so the runners can count, fail and delay them.
func init() {
	defaultRewriter = func(e *Env) Rewriter { return runnerRewriter{e} }
}

// runnerRewriter does what the child does (rewrite.Child), with the
// runner's command instead of the ioctl: the file must still be the
// planned inode (else Mismatch), a file changed during a rewrite with -P
// is rewritten again without -P, an I/O error stops the
// request, and ctx ends it like the watchdog's SIGKILL.
type runnerRewriter struct{ e *Env }

// fakeKillWait is how long a killed rewrite may take to return before
// the fake gives up on it (rewrite.ErrHung), like Runner.KillWait. A
// variable: TestWatchdogUnkillableRewrite shortens it.
var fakeKillWait = 8 * time.Second

func (f runnerRewriter) Run(ctx context.Context, req rewrite.Request) ([]rewrite.Outcome, error) {
	out := make([]rewrite.Outcome, len(req.Files))
	for i, file := range req.Files {
		if ctx.Err() != nil {
			return out, rewrite.ErrKilled
		}
		abs := filepath.Join(req.Members[file.Member].Path, file.Rel)
		o := rewrite.Outcome{I: i, Done: true}
		before, ok := scan.StatState(req.Members[file.Member].Path, req.Members[file.Member].Dev, file.Rel, file.Ino)
		if !ok {
			o.Op, o.Errno, o.Mismatch = rewrite.OpOpen, syscall.ESTALE, true
			out[i] = o
			continue
		}
		errno, err := f.call(ctx, file.Flags, file, abs)
		if err != nil {
			return out, err
		}
		if errno != 0 {
			o.Op, o.Errno = rewrite.OpRewrite, errno
		} else if file.Flags&rewrite.FlagPhysical != 0 {
			if now, ok := scan.StatState(req.Members[file.Member].Path, req.Members[file.Member].Dev, file.Rel, file.Ino); ok && now != before {
				o.Raced = true
				o.AgainErrno, err = f.call(ctx, file.Flags&^rewrite.FlagPhysical, file, abs)
				if err != nil {
					return out, err
				}
			}
		}
		out[i] = o
		if stopsRequest(o.Errno) || stopsRequest(o.AgainErrno) {
			break
		}
	}
	return out, nil
}

// stopsRequest: like the child, an I/O error and ENOSPC end the request.
func stopsRequest(e syscall.Errno) bool { return e == syscall.EIO || e == syscall.ENOSPC }

// call runs one fake rewrite; err ends the request (killed, hung).
func (f runnerRewriter) call(ctx context.Context, flags uint64, file rewrite.File, abs string) (syscall.Errno, error) {
	args := []string{"rewrite"}
	if flags&rewrite.FlagSkipBRT != 0 {
		args = append(args, "-C")
	}
	if flags&rewrite.FlagPhysical != 0 {
		args = append(args, "-P")
	}
	if file.Len > 0 {
		args = append(args, "-o", strconv.FormatUint(file.Off, 10), "-l", strconv.FormatUint(file.Len, 10))
	}
	args = append(args, abs)
	done := make(chan error, 1)
	go func() {
		_, err := f.e.ZFS.R.Run(ctx, "zfs", args...)
		done <- err
	}()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		select {
		case err = <-done:
		case <-time.After(fakeKillWait):
			return 0, rewrite.ErrHung
		}
	}
	if ctx.Err() != nil {
		return 0, rewrite.ErrKilled
	}
	if err == nil {
		return 0, nil
	}
	return errnoFromCmd(err), nil
}

// errnoFromCmd reads the errno from the runner's error: the message
// after the last ": " of its stderr ("failed to rewrite <f>: Disk quota
// exceeded", the format of the zfs command), EINVAL if none matches.
func errnoFromCmd(err error) syscall.Errno {
	var ce *zfs.CmdError
	if !errors.As(err, &ce) || ce.Stderr == "" {
		return syscall.EINVAL
	}
	msg := ce.Stderr
	if i := strings.LastIndex(msg, ": "); i >= 0 {
		msg = msg[i+2:]
	}
	for e := syscall.Errno(1); e < 134; e++ {
		if strings.EqualFold(e.Error(), msg) {
			return e
		}
	}
	return syscall.EINVAL
}
