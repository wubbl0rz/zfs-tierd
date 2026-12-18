// Package hooks runs the user's scripts before and after a mover run
// (config hooks.before, hooks.after). A hook never fails or stops the
// run: every problem is a warning in the log.
package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"zfs-tierd/internal/runlog"
)

// Names of the hooks (ZFS_TIERD_HOOK).
const (
	Before = "before"
	After  = "after"
)

// Prefix starts the name of every variable a hook gets from the run.
const Prefix = "ZFS_TIERD_"

// Limits of the output logged per stream (stdout, stderr).
const (
	MaxOutputBytes = 4096
	MaxOutputLines = 20
)

// waitDelay bounds the wait for the output pipes after the script ended
// or was killed: a background child may keep them open.
const waitDelay = 2 * time.Second

// Runner runs hook scripts.
type Runner struct {
	Log *slog.Logger
	// Safe refuses a script others than root can change (fsx.CheckOwner);
	// nil: not checked.
	Safe func(path string) error
	// Environ is the environment the script inherits before Env filters
	// it; nil: os.Environ.
	Environ func() []string
}

// Validate reports why the script at path cannot run: missing, not a
// regular file, not executable, or changeable by others (Safe).
func (r Runner) Validate(path string) error {
	st, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("script %s not found", path)
	case err != nil:
		return err
	case !st.Mode().IsRegular():
		return fmt.Errorf("script %s is not a regular file", path)
	case st.Mode()&0o111 == 0:
		return &NotExecutableError{Path: path}
	}
	if r.Safe != nil {
		return r.Safe(path)
	}
	return nil
}

// NotExecutableError is a script without an execute bit.
type NotExecutableError struct{ Path string }

func (e *NotExecutableError) Error() string {
	return fmt.Sprintf("script %s is not executable", e.Path)
}

// SkippedMsg is the warning of a hook that cannot run (Validate), in
// check and in the runs, after the hook's name: "after hook skipped".
const SkippedMsg = "hook skipped"

// Fix returns the fix of a Validate error ("" if none).
func Fix(err error) string {
	if e, ok := errors.AsType[*NotExecutableError](err); ok {
		return "chmod 755 " + e.Path
	}
	return ""
}

// Run runs the script at path ("" : nothing) as hook with vars (names
// without Prefix) and logs how it went: its output, and a warning if it
// cannot run, fails, or is still running after timeout (its process group
// is killed then). Cancelling ctx kills it as well.
func (r Runner) Run(ctx context.Context, hook, path string, timeout time.Duration, vars map[string]string) {
	if path == "" {
		return
	}
	log := r.Log
	if err := r.Validate(path); err != nil {
		attrs := []any{"path", path, "err", err}
		if fix := Fix(err); fix != "" {
			attrs = append(attrs, "fix", fix)
		}
		log.Warn(hook+" "+SkippedMsg, attrs...)
		return
	}
	if ctx.Err() != nil {
		log.Info(hook+" hook skipped: run stopped", "path", path)
		return
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, path)
	cmd.Dir = "/"
	environ := os.Environ
	if r.Environ != nil {
		environ = r.Environ
	}
	cmd.Env = Env(environ(), vars)
	// Its own process group: a timeout kills what it started too, and a
	// Ctrl-C on the terminal reaches it only through the run's stop.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay
	var stdout, stderr limitBuf
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	err := cmd.Run()
	took := time.Since(start).Round(time.Millisecond)
	logOutput(log, hook, slog.LevelInfo, &stdout)
	logOutput(log, hook, slog.LevelWarn, &stderr)
	var ee *exec.ExitError
	switch {
	case cmd.Process == nil:
		log.Warn(hook+" hook not started", "path", path, "err", err)
	case ctx.Err() != nil:
		// The stop is no failure of the hook.
		log.Info(hook+" hook killed: run stopped", "path", path, "duration", took)
	case errors.Is(tctx.Err(), context.DeadlineExceeded):
		log.Warn(hook+" hook killed: timeout", "path", path, "timeout", timeout)
	case errors.As(err, &ee):
		log.Warn(hook+" hook failed", "path", path, "err", ee.ProcessState.String(), "duration", took)
	case err != nil && !errors.Is(err, exec.ErrWaitDelay):
		log.Warn(hook+" hook failed", "path", path, "err", err, "duration", took)
	default:
		log.Info(hook+" hook done", "path", path, "duration", took)
	}
}

// Env is base without what a hook must not get (the systemd sockets
// and credentials, names that look secret, our own variables), plus
// vars with Prefix, and PATH if base has none.
func Env(base []string, vars map[string]string) []string {
	var env []string
	hasPath := false
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if secret(name) {
			continue
		}
		hasPath = hasPath || name == "PATH"
		env = append(env, kv)
	}
	if !hasPath {
		env = append(env, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	names := make([]string, 0, len(vars))
	for n := range vars {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		env = append(env, Prefix+n+"="+vars[n])
	}
	return env
}

// dropped are variables of systemd a hook must not use: sd_notify as the
// daemon, its sockets and watchdog, its credentials.
var dropped = map[string]bool{
	"NOTIFY_SOCKET": true, "LISTEN_FDS": true, "LISTEN_PID": true, "LISTEN_FDNAMES": true,
	"WATCHDOG_USEC": true, "WATCHDOG_PID": true, "CREDENTIALS_DIRECTORY": true,
}

// secret reports whether a hook must not inherit the variable name.
func secret(name string) bool {
	if dropped[name] || strings.HasPrefix(name, Prefix) {
		return true
	}
	u := strings.ToUpper(name)
	for _, s := range []string{"SECRET", "TOKEN", "PASSWORD", "PASSWD", "CREDENTIAL"} {
		if strings.Contains(u, s) {
			return true
		}
	}
	return u == "KEY" || strings.HasSuffix(u, "_KEY")
}

// limitBuf keeps the first MaxOutputBytes written to it and counts the
// rest.
type limitBuf struct {
	buf     bytes.Buffer
	dropped int
}

func (b *limitBuf) Write(p []byte) (int, error) {
	keep := min(len(p), MaxOutputBytes-b.buf.Len())
	b.buf.Write(p[:keep])
	b.dropped += len(p) - keep
	return len(p), nil
}

// logOutput logs the lines of b at level, at most MaxOutputLines, and
// how much was left out.
func logOutput(log *slog.Logger, hook string, level slog.Level, b *limitBuf) {
	text := strings.TrimRight(b.buf.String(), "\n")
	if text == "" && b.dropped == 0 {
		return
	}
	lines := strings.Split(text, "\n")
	dropped := b.dropped
	if len(lines) > MaxOutputLines {
		for _, l := range lines[MaxOutputLines:] {
			dropped += len(l) + 1
		}
		lines = lines[:MaxOutputLines]
	}
	for _, l := range lines {
		log.Log(context.Background(), level, hook+" hook: "+strings.TrimRight(l, "\r"))
	}
	if dropped > 0 {
		log.Log(context.Background(), level, hook+" hook: output cut", "dropped_bytes", dropped)
	}
}

// Counter is a slog handler that counts the warnings and errors that
// pass through it (ZFS_TIERD_WARNINGS and ZFS_TIERD_ERRORS of the after
// hook) and keeps the first runlog.MaxProblems of them for status.
type Counter struct {
	slog.Handler
	n *counts
	// attrs are those of WithAttrs, for the scope of a message.
	attrs []slog.Attr
}

type counts struct {
	warnings, errors atomic.Int64
	mu               sync.Mutex
	list             []runlog.Problem
}

// NewCounter wraps h.
func NewCounter(h slog.Handler) Counter { return Counter{Handler: h, n: &counts{}} }

// Counts returns the warnings and errors seen so far.
func (c Counter) Counts() (warnings, errors int64) {
	return c.n.warnings.Load(), c.n.errors.Load()
}

// Problems returns the messages of the warnings and errors seen so far,
// each once, at most runlog.MaxProblems.
func (c Counter) Problems() []runlog.Problem {
	c.n.mu.Lock()
	defer c.n.mu.Unlock()
	return slices.Clone(c.n.list)
}

func (c Counter) Handle(ctx context.Context, r slog.Record) error {
	switch {
	case r.Level >= slog.LevelError:
		c.n.errors.Add(1)
	case r.Level >= slog.LevelWarn:
		c.n.warnings.Add(1)
	}
	if r.Level >= slog.LevelWarn {
		c.keep(r)
	}
	return c.Handler.Handle(ctx, r)
}

// keep adds the message of r, "DATASET: MSG", its error and every fix.
func (c Counter) keep(r slog.Record) {
	attrs := map[string]string{}
	var fixes []string
	add := func(a slog.Attr) bool {
		if a.Key == "fix" {
			fixes = append(fixes, a.Value.String())
		} else if _, ok := attrs[a.Key]; !ok {
			attrs[a.Key] = a.Value.String()
		}
		return true
	}
	r.Attrs(add)
	for _, a := range c.attrs {
		add(a)
	}
	p := runlog.Problem{Level: "warn", Message: r.Message, Err: attrs["err"], Fixes: fixes}
	if r.Level >= slog.LevelError {
		p.Level = "error"
	}
	switch {
	case attrs["dataset"] != "":
		p.Message = attrs["dataset"] + ": " + p.Message
	case attrs["pool"] != "":
		p.Message = attrs["pool"] + ": " + p.Message
	}
	c.n.mu.Lock()
	defer c.n.mu.Unlock()
	if len(c.n.list) < runlog.MaxProblems && !slices.ContainsFunc(c.n.list, p.Equal) {
		c.n.list = append(c.n.list, p)
	}
}

func (c Counter) WithAttrs(as []slog.Attr) slog.Handler {
	return Counter{c.Handler.WithAttrs(as), c.n, append(slices.Clip(c.attrs), as...)}
}

func (c Counter) WithGroup(name string) slog.Handler {
	return Counter{c.Handler.WithGroup(name), c.n, c.attrs}
}
