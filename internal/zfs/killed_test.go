package zfs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeOOM points oomKills at a counter file the test commands can bump
// (echo 1 > file) and returns its path.
func fakeOOM(t *testing.T) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "oom_kill")
	if err := os.WriteFile(f, []byte("0"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := oomKills
	oomKills = func() (uint64, bool) {
		b, err := os.ReadFile(f)
		if err != nil {
			return 0, false
		}
		n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		return n, err == nil
	}
	t.Cleanup(func() { oomKills = old })
	return f
}

// A tool killed by SIGKILL that zfs-tierd did not send while the
// cgroup's oom_kill count went up (OOM killer, MemoryMax) gets the
// out-of-memory error with hint and fix.
func TestKilledByOOM(t *testing.T) {
	ctx := context.Background()
	f := fakeOOM(t)
	_, err := ExecRunner{}.Run(ctx, "sh", "-c", "echo 1 > "+f+"; kill -9 $$")
	checkKilled(t, err, "sh was killed by the OOM killer (signal 9): out of memory (OOM killer or MemoryMax)", true)

	err = ExecRunner{}.Stream(ctx, func(r io.Reader) error {
		_, err := io.Copy(io.Discard, r)
		return err
	}, "sh", "-c", "echo x; echo 2 > "+f+"; kill -9 $$")
	checkKilled(t, err, "sh was killed by the OOM killer", true)

	// fn fails on the cut output: the kill is still the reported cause.
	err = ExecRunner{}.Stream(ctx, func(r io.Reader) error {
		_, _ = io.Copy(io.Discard, r)
		return errors.New("unexpected end of output")
	}, "sh", "-c", "echo 3 > "+f+"; kill -9 $$")
	checkKilled(t, err, "sh was killed by the OOM killer", true)

	// Other failures stay as they are.
	_, err = ExecRunner{}.Run(ctx, "sh", "-c", "exit 3")
	if _, _, ok := Killed(err); ok || err == nil {
		t.Errorf("exit 3: %v", err)
	}
	fnErr := errors.New("parse error")
	err = ExecRunner{}.Stream(ctx, func(io.Reader) error { return fnErr }, "sh", "-c", "sleep 0.2")
	if !errors.Is(err, fnErr) {
		t.Errorf("fn error: %v", err)
	}
}

// A SIGKILL without an OOM kill in the cgroup is a kill from outside: no
// out-of-memory claim, no sizing hint; without a readable counter both
// causes are named.
func TestKilledExternally(t *testing.T) {
	fakeOOM(t)
	_, err := ExecRunner{}.Run(context.Background(), "sh", "-c", "kill -9 $$")
	checkKilled(t, err, "sh was killed by SIGKILL from outside (not the OOM killer", false)

	oomKills = func() (uint64, bool) { return 0, false }
	_, err = ExecRunner{}.Run(context.Background(), "sh", "-c", "kill -9 $$")
	checkKilled(t, err, "sh was killed by SIGKILL (out of memory or killed externally)", true)
}

// The counter is read from memory.events of the cgroup v2 in
// /proc/self/cgroup.
func TestOOMKillsCgroup(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "system.slice", "zfs-tierd.service")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	events := "low 0\nhigh 0\nmax 3\noom 2\noom_kill 7\noom_group_kill 0\n"
	if err := os.WriteFile(filepath.Join(dir, "memory.events"), []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}
	self := filepath.Join(root, "cgroup")
	oldRoot, oldSelf := cgroupRoot, procSelfCgroup
	t.Cleanup(func() { cgroupRoot, procSelfCgroup = oldRoot, oldSelf })
	cgroupRoot, procSelfCgroup = root, self
	for _, tc := range []struct {
		cgroup string
		n      uint64
		ok     bool
	}{
		{"0::/system.slice/zfs-tierd.service\n", 7, true},
		{"12:memory:/x\n0::/system.slice/zfs-tierd.service\n", 7, true},
		{"0::/\n", 0, false},                   // the root cgroup has no memory.events
		{"4:memory:/system.slice\n", 0, false}, // cgroup v1
	} {
		if err := os.WriteFile(self, []byte(tc.cgroup), 0o644); err != nil {
			t.Fatal(err)
		}
		if n, ok := oomKills(); n != tc.n || ok != tc.ok {
			t.Errorf("%q: %d %v", tc.cgroup, n, ok)
		}
	}
}

// zfs-tierd's own SIGKILL (KillDelay after the cancellation) is not an
// out-of-memory kill; a SIGKILL right after a cancellation is (systemd
// stops the unit on an OOM kill, OOMPolicy=stop).
func TestKilledAfterCancel(t *testing.T) {
	KillDelay = 300 * time.Millisecond // the shell ignores SIGTERM: Run waits KillDelay
	defer func() { KillDelay = 3 * time.Second }()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := ExecRunner{}.Run(ctx, "sh", "-c", "trap '' TERM; sleep 10")
	if _, _, ok := Killed(err); ok || !SIGKILLed(err) {
		t.Errorf("our SIGKILL: %v", err)
	}

	_, err = ExecRunner{}.Run(context.Background(), "sh", "-c", "kill -9 $$")
	var ke *KilledError
	if !errors.As(err, &ke) {
		t.Fatalf("got %v", err)
	}
	k := &killClock{}
	k.at.Store(time.Now().UnixNano())
	checkKilled(t, k.wrap("zdb", ke.Err), "zdb was killed by SIGKILL (out of memory or killed externally)", true)
	k.at.Store(time.Now().Add(-KillDelay - time.Second).UnixNano())
	if _, _, ok := Killed(k.wrap("zdb", ke.Err)); ok {
		t.Error("SIGKILL KillDelay after the cancellation taken as OOM")
	}
}

// checkKilled checks the message and, with oom, the sizing hint and the
// MemoryMax fix (without: neither).
func checkKilled(t *testing.T, err error, want string, oom bool) {
	t.Helper()
	msg, attrs, ok := Killed(err)
	if !ok {
		t.Fatalf("not reported as killed: %v", err)
	}
	if !strings.HasPrefix(msg, want) {
		t.Errorf("msg %q, want prefix %q", msg, want)
	}
	var fix, hint bool
	for i := 0; i+1 < len(attrs); i += 2 {
		v, _ := attrs[i+1].(string)
		switch attrs[i] {
		case "fix":
			fix = fix || strings.Contains(v, "MemoryMax")
		case "hint":
			hint = strings.Contains(v, "per million files")
		}
	}
	if fix != oom || hint != oom {
		t.Errorf("attrs: MemoryMax fix %v, sizing hint %v, want %v: %v", fix, hint, oom, attrs)
	}
	if !SIGKILLed(err) {
		t.Errorf("SIGKILLed false for %v", err)
	}
}

// Streamed commands run under stdbuf with a 64 KiB stdout buffer (fewer
// writes and wake-ups for zdb's output); output and exit status are the
// command's.
func TestStreamBuffer(t *testing.T) {
	if stdbuf() == "" {
		t.Skip("no stdbuf")
	}
	var got []byte
	err := ExecRunner{}.Stream(context.Background(), func(r io.Reader) error {
		var err error
		got, err = io.ReadAll(r)
		return err
	}, "sh", "-c", `echo "$_STDBUF_O"; exit 3`)
	var ce *CmdError
	if string(got) != "65536\n" || !errors.As(err, &ce) || ce.Cmd != `sh -c echo "$_STDBUF_O"; exit 3` {
		t.Errorf("got %q, err %v", got, err)
	}
}

// zdb output that ends before the block statistics carries why: a zdb
// that failed is a *CmdError with its exit status and stderr, one that
// exited 0 a *FormatError with its stderr (the flaky "0 lines" of 2026-12-09).
func TestStreamEndedEarly(t *testing.T) {
	read := func(r io.Reader) error {
		_, err := readBlocks(r, Placement{}, func(uint64, uint64) bool { return true }, nil, 0)
		return err
	}
	err := ExecRunner{}.Stream(context.Background(), read, "sh", "-c", "echo 'zdb: cannot open pool' >&2; exit 3")
	var ce *CmdError
	if !errors.As(err, &ce) || !strings.Contains(err.Error(), `exit status 3 (output ended after 0 lines): zdb: cannot open pool`) {
		t.Errorf("failed zdb: %T %v", err, err)
	}
	err = ExecRunner{}.Stream(context.Background(), read, "sh", "-c", "echo warning >&2")
	var fe *FormatError
	if !errors.As(err, &fe) || !strings.HasSuffix(err.Error(), `"0 lines" (zdb exited 0, stderr: "warning")`) {
		t.Errorf("zdb exit 0: %T %v", err, err)
	}
	// A long stderr is cut to its end.
	err = ExecRunner{}.Stream(context.Background(), read, "sh", "-c", "yes x | head -c 5000 >&2; echo END >&2; exit 1")
	if ce = nil; !errors.As(err, &ce) {
		t.Fatalf("long stderr: %T %v", err, err)
	}
	if len(ce.Stderr) != maxStderr+3 || !strings.HasPrefix(ce.Stderr, "...") || !strings.HasSuffix(ce.Stderr, "END") {
		t.Errorf("long stderr: %d bytes: %.40q", len(ce.Stderr), ce.Stderr)
	}
}
