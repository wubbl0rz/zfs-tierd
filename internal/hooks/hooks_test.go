package hooks

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/runlog"
)

// script writes an executable shell script into a new temp dir.
func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hook.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func newRunner(env ...string) (Runner, *bytes.Buffer) {
	var logs bytes.Buffer
	return Runner{Log: slog.New(slog.NewTextHandler(&logs, nil)), Environ: func() []string { return env }}, &logs
}

// The script gets the run's variables with the prefix, the environment
// without systemd's sockets and secrets, "/" as its directory and
// /dev/null as stdin.
func TestRunEnv(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	p := script(t, `{ env; echo "cwd=$(pwd)"; echo "stdin=$(cat)"; } > `+out+"\n")
	r, logs := newRunner("PATH=/usr/bin:/bin", "HOME=/root", "NOTIFY_SOCKET=/run/systemd/notify",
		"CREDENTIALS_DIRECTORY=/run/credentials/x", "API_TOKEN=s3cret", "ZFS_TIERD_STATUS=forged")
	r.Run(context.Background(), After, p, 5*time.Second, map[string]string{"STATUS": "ok", "MOVED_FILES": "3"})
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("hook did not run: %v\n%s", err, logs)
	}
	got := string(b)
	for _, want := range []string{"ZFS_TIERD_STATUS=ok\n", "ZFS_TIERD_MOVED_FILES=3\n", "HOME=/root\n", "cwd=/\n", "stdin=\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	for _, bad := range []string{"NOTIFY_SOCKET", "CREDENTIALS_DIRECTORY", "s3cret", "forged"} {
		if strings.Contains(got, bad) {
			t.Errorf("%s passed to the hook:\n%s", bad, got)
		}
	}
	if !strings.Contains(logs.String(), `level=INFO msg="after hook done"`) {
		t.Errorf("log:\n%s", logs)
	}
}

func TestEnvAddsPath(t *testing.T) {
	env := Env([]string{"HOME=/root"}, nil)
	if !strings.HasPrefix(env[len(env)-1], "PATH=/usr/local/sbin:") {
		t.Errorf("env %q", env)
	}
	for _, n := range []string{"GPG_KEY", "my_password", "KEY", "SECRET_X", "LISTEN_FDS"} {
		if !secret(n) {
			t.Errorf("%s not dropped", n)
		}
	}
	for _, n := range []string{"PATH", "HOME", "LANG", "KEYBOARD", "TZ"} {
		if secret(n) {
			t.Errorf("%s dropped", n)
		}
	}
}

// A hook still running at its timeout is killed with everything it
// started (its process group), and the run gets a warning, not a delay.
func TestRunTimeoutKillsGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child")
	p := script(t, "sleep 30 &\necho $! > "+pidFile+"\nwait\n")
	r, logs := newRunner("PATH=/usr/bin:/bin")
	start := time.Now()
	r.Run(context.Background(), Before, p, 300*time.Millisecond, nil)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("run took %v", d)
	}
	if !strings.Contains(logs.String(), `level=WARN msg="before hook killed: timeout"`) {
		t.Errorf("log:\n%s", logs)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	// The killed child is a zombie of the killed shell until init reaps it.
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) == nil && !zombie(pid) {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child %d of the hook still runs", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func zombie(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
	return len(f) > 0 && f[0] == "Z"
}

// A stop of the run (ctx) kills a running hook; that is no warning.
func TestRunStopKills(t *testing.T) {
	p := script(t, "exec sleep 30\n")
	r, logs := newRunner("PATH=/usr/bin:/bin")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	r.Run(ctx, Before, p, time.Minute, nil)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("run took %v", d)
	}
	if !strings.Contains(logs.String(), `level=INFO msg="before hook killed: run stopped"`) {
		t.Errorf("log:\n%s", logs)
	}
}

// A non-zero exit is a warning with the exit status.
func TestRunFails(t *testing.T) {
	p := script(t, "echo sending failed >&2\nexit 3\n")
	r, logs := newRunner("PATH=/usr/bin:/bin")
	r.Run(context.Background(), After, p, 5*time.Second, nil)
	s := logs.String()
	if !strings.Contains(s, `level=WARN msg="after hook failed"`) || !strings.Contains(s, `err="exit status 3"`) {
		t.Errorf("log:\n%s", s)
	}
	if !strings.Contains(s, `level=WARN msg="after hook: sending failed"`) {
		t.Errorf("stderr not logged:\n%s", s)
	}
}

// Output is logged line by line, stdout as INFO, at most MaxOutputLines
// lines and MaxOutputBytes bytes per stream.
func TestRunOutputLimited(t *testing.T) {
	p := script(t, "i=0\nwhile [ $i -lt 100 ]; do echo line $i; i=$((i+1)); done\nhead -c 10000 /dev/zero | tr '\\0' x >&2\n")
	r, logs := newRunner("PATH=/usr/bin:/bin")
	r.Run(context.Background(), Before, p, 5*time.Second, nil)
	s := logs.String()
	if n := strings.Count(s, `level=INFO msg="before hook: line `); n != MaxOutputLines {
		t.Errorf("%d stdout lines logged:\n%s", n, s)
	}
	if !strings.Contains(s, `msg="before hook: line 19"`) || strings.Contains(s, `line 20"`) {
		t.Errorf("wrong lines:\n%s", s)
	}
	if !strings.Contains(s, `level=INFO msg="before hook: output cut" dropped_bytes=`) {
		t.Errorf("no cut note for stdout:\n%s", s)
	}
	if !strings.Contains(s, `level=WARN msg="before hook: output cut" dropped_bytes=5904`) {
		t.Errorf("stderr not cut at %d bytes:\n%s", MaxOutputBytes, s)
	}
	if len(s) > 3*MaxOutputBytes+4000 {
		t.Errorf("log too long: %d bytes", len(s))
	}
}

// A hook's output lines reach the terminal without their control
// characters: no escape sequence, no carriage return over the line.
func TestRunOutputEscaped(t *testing.T) {
	p := script(t, `printf 'a\033[2J\033]0;owned\007b\rerror: fake\r\n' >&2`+"\n")
	var buf bytes.Buffer
	r := Runner{Log: slog.New(logx.NewPretty(&buf, slog.LevelInfo, false)), Environ: func() []string { return []string{"PATH=/usr/bin:/bin"} }}
	r.Run(context.Background(), Before, p, 5*time.Second, nil)
	if s := buf.String(); strings.ContainsAny(s, "\x1b\a\r") || !strings.Contains(s, `warning: before hook: a\x1b[2J\x1b]0;owned\ab\rerror: fake`+"\n") {
		t.Errorf("got %q", s)
	}
}

// A script that cannot run is skipped with a warning naming why.
func TestRunSkipped(t *testing.T) {
	dir := t.TempDir()
	noexec := filepath.Join(dir, "noexec")
	marker := filepath.Join(dir, "ran")
	if err := os.WriteFile(noexec, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	unsafe := script(t, "touch "+marker+"\n")
	for _, c := range []struct{ path, want string }{
		{filepath.Join(dir, "missing"), "not found"},
		{dir, "not a regular file"},
		{noexec, "is not executable"},
		{unsafe, "unsafe!"},
	} {
		r, logs := newRunner("PATH=/usr/bin:/bin")
		r.Safe = func(p string) error {
			if p == unsafe {
				return errors.New("unsafe!")
			}
			return nil
		}
		r.Run(context.Background(), After, c.path, 5*time.Second, nil)
		s := logs.String()
		if !strings.Contains(s, `level=WARN msg="after hook skipped"`) || !strings.Contains(s, c.want) {
			t.Errorf("%s: log:\n%s", c.path, s)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("%s: script ran", c.path)
		}
	}
	if err := (Runner{}).Validate(noexec); Fix(err) != "chmod 755 "+noexec {
		t.Errorf("fix %q", Fix(err))
	}
}

// A script without "#!" cannot be started: a warning.
func TestRunNotStarted(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad")
	if err := os.WriteFile(p, []byte("echo no shebang\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, logs := newRunner("PATH=/usr/bin:/bin")
	r.Run(context.Background(), Before, p, 5*time.Second, nil)
	if s := logs.String(); !strings.Contains(s, `level=WARN msg="before hook not started"`) {
		t.Errorf("log:\n%s", s)
	}
}

func TestCounter(t *testing.T) {
	c := NewCounter(slog.NewTextHandler(&bytes.Buffer{}, nil))
	log := slog.New(c).With("a", 1)
	log.Info("i")
	log.Warn("w")
	log.Warn("w")
	log.Error("e")
	if w, e := c.Counts(); w != 2 || e != 1 {
		t.Errorf("counts %d %d", w, e)
	}
}

// The messages of warnings and errors, each once: scoped by the
// dataset or pool (also from With), the error and the fix apart.
func TestCounterProblems(t *testing.T) {
	c := NewCounter(slog.NewTextHandler(&bytes.Buffer{}, nil))
	log := slog.New(c)
	log.Info("info")
	log.Warn("open window", "dataset", "tank/data", "fix", "zfs-tierd recover")
	log.Warn("open window", "dataset", "tank/data", "fix", "zfs-tierd recover")
	log.With("pool", "tank").Error("cannot read", "err", errors.New("boom"))
	log.Warn("plain")
	// Every fix line, in order: a window journal needs all three.
	log.Error("window journal unreadable: dataset skipped", "dataset", "tank/x",
		"fix", "zfs get special_small_blocks tank/x   # value before the window",
		"fix", "zfs set special_small_blocks=VALUE tank/x", "fix", "zfs inherit zfs-tierd:window tank/x")
	for range runlog.MaxProblems {
		log.Warn("more")
		log.Warn("other")
	}
	want := []runlog.Problem{
		{Level: "warn", Message: "tank/data: open window", Fixes: []string{"zfs-tierd recover"}},
		{Level: "error", Message: "tank: cannot read", Err: "boom"},
		{Level: "warn", Message: "plain"},
		{Level: "error", Message: "tank/x: window journal unreadable: dataset skipped", Fixes: []string{
			"zfs get special_small_blocks tank/x   # value before the window",
			"zfs set special_small_blocks=VALUE tank/x", "zfs inherit zfs-tierd:window tank/x"}},
		{Level: "warn", Message: "more"},
		{Level: "warn", Message: "other"},
	}
	if got := c.Problems(); !slices.EqualFunc(got, want, runlog.Problem.Equal) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	for i := range runlog.MaxProblems {
		log.Warn("w" + strconv.Itoa(i))
	}
	if n := len(c.Problems()); n != runlog.MaxProblems {
		t.Errorf("%d problems kept, want %d", n, runlog.MaxProblems)
	}
}
