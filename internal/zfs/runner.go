// Package zfs wraps the zfs, zpool and zdb command-line tools.
//
// All commands run through a Runner without a shell, so tests can replace
// the real tools with recorded output.
package zfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Runner executes external commands.
type Runner interface {
	// Run runs the command and returns its stdout. On a non-zero exit the
	// error is a *CmdError that carries stderr.
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	// Stream runs the command and hands its stdout to fn while it runs,
	// for outputs too large to buffer (zdb). If fn returns an error the
	// command is stopped.
	Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error
}

// CmdError is returned when a command fails.
type CmdError struct {
	Cmd    string
	Err    error
	Stderr string
}

// Error is "TOOL: STDERR" for a tool that exited with a message
// (command and exit status: LogDetails). A tool that was killed, timed
// out or did not start keeps the command and the cause in the text.
func (e *CmdError) Error() string {
	if e.Stderr != "" && !e.abnormal() {
		tool, _, _ := strings.Cut(e.Cmd, " ")
		tool = filepath.Base(tool)
		msg := oneLine(e.Stderr)
		if strings.HasPrefix(msg, tool+": ") { // zdb names itself
			return msg
		}
		return tool + ": " + msg
	}
	if e.Stderr != "" {
		return fmt.Sprintf("%s: %v: %s", e.Cmd, e.Err, e.Stderr)
	}
	return fmt.Sprintf("%s: %v", e.Cmd, e.Err)
}

// abnormal reports whether the tool did not end with an exit status of
// its own: killed by a signal, stopped by the context, or not started.
func (e *CmdError) abnormal() bool {
	var ee *exec.ExitError
	if errors.As(e.Err, &ee) {
		return ee.ExitCode() < 0 // signalled
	}
	// A context error or a start failure; test fakes say "exit status N".
	return !strings.HasPrefix(e.Err.Error(), "exit status ")
}

// LogDetails are the command and its exit status, logged next to the
// error at debug level (logx).
func (e *CmdError) LogDetails() []slog.Attr {
	return []slog.Attr{
		slog.String("command", e.Cmd),
		slog.String("exit", strings.TrimPrefix(e.Err.Error(), "exit status ")),
	}
}

func (e *CmdError) Unwrap() error { return e.Err }

// KillDelay is how long a cancelled command gets between SIGTERM and
// SIGKILL. A variable for the unit tests only.
var KillDelay = 3 * time.Second

// ExecRunner runs real commands. A cancelled context sends SIGTERM and,
// after KillDelay, SIGKILL (watchdog).
type ExecRunner struct{}

// sbinDirs are searched when a tool is not in PATH: on Debian and
// Proxmox zdb, zfs and zpool live in /usr/sbin or /sbin, which a normal
// user's PATH lacks.
var sbinDirs = []string{"/usr/sbin", "/sbin"}

// Resolve returns the path of a tool: from PATH, else from sbinDirs.
// Every zfs, zpool and zdb zfs-tierd runs is found this way, the rewrite
// child's zpool sync included.
func Resolve(name string) string {
	if strings.ContainsRune(name, '/') {
		return name
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, d := range sbinDirs {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return name // exec reports "not found"
}

func command(ctx context.Context, name string, args []string) (*exec.Cmd, *killClock) {
	cmd := exec.CommandContext(ctx, Resolve(name), args...)
	// English messages (parsed in places) and UTF-8: under C, zfs get -j
	// and zpool status -j end their output early at any non-ASCII byte
	// (measured 2026-12-09, ZFS 2.4.4; getjson.go).
	cmd.Env = append(os.Environ(), "LC_ALL=C.UTF-8")
	clock := &killClock{oom: WatchOOM()}
	cmd.Cancel = func() error {
		clock.at.Store(time.Now().UnixNano())
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = KillDelay
	return cmd, clock
}

// killClock records when a command was cancelled (SIGTERM): zfs-tierd's
// own SIGKILL follows only KillDelay later.
type killClock struct {
	at  atomic.Int64
	oom OOMWatch // the cgroup's oom_kill count when the command was set up
}

// wrap turns the wait error of a command ended by a SIGKILL that
// zfs-tierd did not send into a *KilledError (OOM killer, MemoryMax, or
// killed from outside). The context may be cancelled by then: systemd
// stops a unit whose process the OOM killer hit (OOMPolicy=stop).
func (k *killClock) wrap(tool string, waitErr error) error {
	if !SIGKILLed(waitErr) {
		return waitErr
	}
	if at := k.at.Load(); at != 0 && time.Since(time.Unix(0, at)) >= KillDelay {
		return waitErr // ours, after the cancellation
	}
	return k.oom.Killed(tool, waitErr)
}

func cmdString(name string, args []string) string {
	return strings.Join(append([]string{name}, args...), " ")
}

func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd, clock := command(ctx, name, args)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), &CmdError{Cmd: cmdString(name, args), Err: clock.wrap(filepath.Base(name), err), Stderr: strings.TrimSpace(stderr.String())}
	}
	return stdout.Bytes(), nil
}

// streamBuffer is the stdout buffer of a streamed command run under
// stdbuf (coreutils): glibc buffers stdout to a pipe in 4 KiB, one write
// and one wake-up of the reader each; with 64 KiB (a pipe's size) `zdb
// -bbbbb -L` with 9.5 GB of output took 31 s instead of 35 s, as fast as
// to /dev/null (measured 2026-12-05).
const streamBuffer = "64K"

// stdbuf is the path of coreutils' stdbuf, "" if there is none (the
// command then runs with the default buffer).
var stdbuf = sync.OnceValue(func() string {
	p, err := exec.LookPath("stdbuf")
	if err != nil {
		return ""
	}
	return p
})

func (ExecRunner) Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, clock := command(ctx, name, args)
	if sb := stdbuf(); sb != "" {
		// stdbuf execs the tool: same process, signals and exit status.
		cmd.Path = sb
		cmd.Args = append([]string{sb, "-o", streamBuffer, Resolve(name)}, args...)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return &CmdError{Cmd: cmdString(name, args), Err: err}
	}
	fnErr := fn(out)
	var ended *FormatError
	switch {
	case errors.As(fnErr, &ended) && ended.Ended:
		// The output ended early: the tool is exiting by itself; its
		// exit status and stderr say why (stopped only if it hangs).
		t := time.AfterFunc(endedGrace, cancel)
		defer t.Stop()
	case fnErr != nil:
		ended = nil
		cancel() // SIGTERM, SIGKILL only after KillDelay
	}
	// Drain so the command is not blocked on a full pipe before Wait.
	_, _ = io.Copy(io.Discard, out)
	waitErr := clock.wrap(filepath.Base(name), cmd.Wait())
	if ended != nil {
		if waitErr != nil {
			// The cause, not its symptom.
			return &CmdError{Cmd: cmdString(name, args), Err: fmt.Errorf("%w (output ended after %s)", waitErr, ended.Text),
				Stderr: stderrTail(stderr.String())}
		}
		ended.Exited, ended.Stderr = true, stderrTail(stderr.String())
		return fnErr
	}
	var ke *KilledError
	if errors.As(waitErr, &ke) {
		// Killed from outside (OOM): fn's error, if any, only says that
		// the output ended early; the kill is the cause.
		return &CmdError{Cmd: cmdString(name, args), Err: waitErr, Stderr: strings.TrimSpace(stderr.String())}
	}
	if fnErr != nil {
		return fnErr
	}
	if waitErr != nil {
		return &CmdError{Cmd: cmdString(name, args), Err: waitErr, Stderr: strings.TrimSpace(stderr.String())}
	}
	return nil
}

// endedGrace is how long a streamed command whose output ended early
// gets to exit by itself before it is stopped.
const endedGrace = 10 * time.Second

// maxStderr bounds the stderr an error of a streamed command carries.
const maxStderr = 1024

// stderrTail returns stderr trimmed, at most its last maxStderr bytes
// (an assertion or the final error comes last).
func stderrTail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxStderr {
		s = "..." + s[len(s)-maxStderr:]
	}
	return s
}

// Client offers typed ZFS operations on top of a Runner.
type Client struct {
	R Runner
	// Log gets the client's DEBUG lines (a fallback taken); nil: none.
	Log *slog.Logger
	// Known is what the precheck (Check) found; Versions and Usable
	// return it instead of running `zfs version` again. nil: not known.
	Known *Versions
}

// New returns a Client that runs the real tools.
func New() *Client { return &Client{R: ExecRunner{}} }

// logger returns c.Log or a logger that drops everything.
func (c *Client) logger() *slog.Logger {
	if c.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return c.Log
}

// SlowCommand is how long a zfs, zpool or zdb command may take before the
// mover takes it as a sign of a dying disk and stops working on the pool
// for the night. The rewrite ioctls have their own watchdog (they run in
// a child process, not through a Runner) and the zdb inventory (Stream)
// legitimately takes minutes; neither is timed.
const SlowCommand = 30 * time.Second

// TimedRunner reports commands run through Run that take longer than
// Limit. It never kills them: a command blocked in the kernel cannot be
// killed anyway; the caller stops issuing further work.
type TimedRunner struct {
	R     Runner
	Limit time.Duration
	// Now is the clock (time.Now if nil).
	Now func() time.Time
	// OnSlow is called after a slow command returned.
	OnSlow func(cmd string, took time.Duration)
}

func (t *TimedRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	now := t.Now
	if now == nil {
		now = time.Now
	}
	start := now()
	out, err := t.R.Run(ctx, name, args...)
	if took := now().Sub(start); took > t.Limit && t.OnSlow != nil {
		t.OnSlow(cmdString(name, args), took)
	}
	return out, err
}

func (t *TimedRunner) Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error {
	return t.R.Stream(ctx, fn, name, args...)
}
