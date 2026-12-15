package rewrite

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"zfs-tierd/internal/zfs"
)

// Runner runs a Request in a child process (ChildCommand of our own
// binary). Cancelling ctx kills the child with SIGKILL: zfs_rewrite
// checks for signals after every chunk, so a rewrite ends within one
// chunk (the watchdog).
type Runner struct {
	// Exe is the binary to run, default /proc/self/exe (works even when
	// the binary was replaced on disk by a package upgrade).
	Exe string
	// Args are the arguments, default [ChildCommand].
	Args []string
	// KillWait is how long to wait for a killed child to exit before
	// giving up on it (hung in the kernel); default 8 s.
	KillWait time.Duration
}

// ErrKilled: the child was killed because ctx ended; the files without
// an outcome were not rewritten (or only partly).
var ErrKilled = errors.New("rewrite stopped")

// ErrHung: the child did not exit even after SIGKILL (hung in the
// kernel); it is left behind.
var ErrHung = errors.New("rewrite does not exit even after SIGKILL (hung in the kernel?)")

// stderrMax bounds the child's stderr kept for an error.
const stderrMax = 4096

// Run rewrites the files of req and returns one Outcome per file (Done
// false for the files the child did not reach). The error is ErrKilled
// (ctx ended), ErrHung, or a failure of the child itself (the outcomes
// it reported before are still valid).
func (r Runner) Run(ctx context.Context, req Request) ([]Outcome, error) {
	out := make([]Outcome, len(req.Files))
	if len(req.Files) == 0 {
		return out, nil
	}
	in, err := json.Marshal(req)
	if err != nil {
		return out, err
	}
	exe, args := r.Exe, r.Args
	if exe == "" {
		exe = "/proc/self/exe"
	}
	if args == nil {
		args = []string{ChildCommand}
	}
	cmd := exec.Command(exe, args...)
	cmd.Args[0] = "zfs-tierd"
	cmd.Stdin = bytes.NewReader(in)
	var stderr limitedBuffer
	cmd.Stderr = &stderr
	// Own process group: SIGKILL reaches the child and anything it runs
	// (the test hook), a Ctrl-C on the terminal goes to the parent only.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return out, err
	}
	oom := zfs.WatchOOM()
	if err := cmd.Start(); err != nil {
		return out, fmt.Errorf("start rewrite child: %w", err)
	}
	pid := cmd.Process.Pid

	var readErr error
	// mu guards out against a reader still running after ErrHung (the
	// stdout of a hung child stays open): Run then returns a copy and
	// the reader drops whatever comes later.
	var mu sync.Mutex
	abandoned := false
	read := make(chan struct{})
	go func() {
		defer close(read)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			var o Outcome
			if err := json.Unmarshal(sc.Bytes(), &o); err != nil || o.I < 0 || o.I >= len(out) {
				mu.Lock()
				if !abandoned {
					readErr = fmt.Errorf("bad result line %q", sc.Text())
				}
				mu.Unlock()
				continue
			}
			o.Done = true
			mu.Lock()
			if !abandoned {
				out[o.I] = o
			}
			mu.Unlock()
		}
		if err := sc.Err(); err != nil && readErr == nil {
			readErr = err
		}
	}()
	waited := make(chan error, 1)
	go func() {
		<-read // stdout must be read to the end before Wait closes it
		waited <- cmd.Wait()
	}()

	killed := false
	select {
	case err = <-waited:
	case <-ctx.Done():
		killed = true
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		wait := r.KillWait
		if wait == 0 {
			wait = 8 * time.Second
		}
		select {
		case err = <-waited:
		case <-time.After(wait):
			mu.Lock()
			abandoned = true
			cp := slices.Clone(out)
			mu.Unlock()
			return cp, ErrHung
		}
	}
	// The hook (tests) may have left processes in the group.
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	if killed {
		return out, fmt.Errorf("%w: %w", ErrKilled, context.Cause(ctx))
	}
	if err != nil {
		if zfs.SIGKILLed(err) {
			// Not sent by us (ctx is live): OOM killer, MemoryMax, or
			// a kill from outside (the cgroup's oom_kill count tells).
			err = oom.Killed("the rewrite child", err)
		}
		return out, fmt.Errorf("rewrite child: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, readErr
}

// limitedBuffer keeps the first stderrMax bytes written to it.
type limitedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rest := stderrMax - l.b.Len(); rest > 0 {
		l.b.Write(p[:min(len(p), rest)])
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Main runs the child: call it from main when os.Args[1] is ChildCommand.
// It returns the exit code.
func Main() int {
	if err := Child(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "zfs-tierd "+ChildCommand+":", err)
		return 1
	}
	return 0
}
