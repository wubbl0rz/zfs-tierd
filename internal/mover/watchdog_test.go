package mover

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// hangRunner answers the window commands and lets `zfs rewrite` hang
// until its context ends.
type hangRunner struct {
	mu    sync.Mutex
	calls []string
}

func (h *hangRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	h.mu.Lock()
	h.calls = append(h.calls, cmd)
	h.mu.Unlock()
	switch {
	case strings.HasPrefix(cmd, "zfs rewrite"):
		<-ctx.Done()
		return nil, &zfs.CmdError{Cmd: cmd, Err: ctx.Err()}
	}
	if out, ok := windowAnswer(cmd); ok {
		return out, nil
	}
	return nil, nil // sync, set, inherit
}

func (h *hangRunner) Stream(context.Context, func(io.Reader) error, string, ...string) error {
	return errors.New("not used")
}

func TestWatchdogClosesWindow(t *testing.T) {
	watchdogGrace = 0
	defer func() { watchdogGrace = 10 * time.Second }()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	tree, err := scan.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	var f *scan.File
	for _, x := range tree.Files() {
		f = x
	}
	c := candidate(f, nil)
	c.Bytes = uint64(f.Size)

	h := &hangRunner{}
	env := NewEnv(&zfs.Client{R: zfstest.Plain(h)}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank", Mountpoint: dir, Members: oneMember(dir, tree),
		Selection: Selection{Move: []Candidate{c}}}
	ratio := 0.5
	opt := Options{Batch: config.Batch{MaxBytes: 64 << 20, MaxSeconds: 1, MaxOpenRatio: &ratio},
		Deadline: time.Now().Add(time.Hour)}

	start := time.Now()
	res, err := env.Move(context.Background(), p, opt)
	if !errors.Is(err, ErrWatchdog) {
		t.Fatalf("err %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
	if len(res.Windows) != 1 {
		t.Fatalf("windows %d", len(res.Windows))
	}
	last := h.calls[len(h.calls)-2:]
	want := []string{"zfs set special_small_blocks=1048576 tank/d", "zfs inherit zfs-tierd:window tank/d"}
	if last[0] != want[0] || last[1] != want[1] {
		t.Fatalf("window not closed, calls:\n%s", strings.Join(h.calls, "\n"))
	}
}

func TestCancelClosesWindow(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("data"), 0o644)
	tree, _ := scan.Walk(dir)
	var f *scan.File
	for _, x := range tree.Files() {
		f = x
	}
	c := candidate(f, nil)
	c.Bytes = 4
	h := &hangRunner{}
	env := NewEnv(&zfs.Client{R: zfstest.Plain(h)}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank", Mountpoint: dir, Members: oneMember(dir, tree),
		Selection: Selection{Move: []Candidate{c}}}
	ratio := 0.5
	opt := Options{Batch: config.Batch{MaxBytes: 64 << 20, MaxSeconds: 60, MaxOpenRatio: &ratio},
		Deadline: time.Now().Add(time.Hour)}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel) // SIGTERM
	env.Move(ctx, p, opt)
	if last := h.calls[len(h.calls)-1]; last != "zfs inherit zfs-tierd:window tank/d" {
		t.Fatalf("window not closed after cancel:\n%s", strings.Join(h.calls, "\n"))
	}
}

// stuckRunner is hangRunner whose `zfs rewrite` ignores cancellation,
// like a rewrite stuck in the kernel that SIGKILL cannot end.
type stuckRunner struct {
	hangRunner
	release chan struct{}
}

func (s *stuckRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "zfs" && len(args) > 0 && args[0] == "rewrite" {
		s.hangRunner.mu.Lock()
		s.calls = append(s.calls, "zfs rewrite (stuck)")
		s.hangRunner.mu.Unlock()
		<-s.release
		return nil, errors.New("released")
	}
	return s.hangRunner.Run(ctx, name, args...)
}

// An unkillable rewrite: the watchdog still gets control back (goroutine
// fallback) and closes the window, so the daemon is not blocked.
func TestWatchdogUnkillableRewrite(t *testing.T) {
	watchdogGrace = 0
	defer func() { watchdogGrace = 10 * time.Second }()
	fakeKillWait = 500 * time.Millisecond
	defer func() { fakeKillWait = 8 * time.Second }()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("data"), 0o644)
	tree, _ := scan.Walk(dir)
	var f *scan.File
	for _, x := range tree.Files() {
		f = x
	}
	c := candidate(f, nil)
	c.Bytes = 4
	s := &stuckRunner{release: make(chan struct{})}
	defer close(s.release)
	env := NewEnv(&zfs.Client{R: zfstest.Plain(s)}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank", Mountpoint: dir, Members: oneMember(dir, tree),
		Selection: Selection{Move: []Candidate{c}}}
	ratio := 0.5
	opt := Options{Batch: config.Batch{MaxBytes: 64 << 20, MaxSeconds: 1, MaxOpenRatio: &ratio},
		Deadline: time.Now().Add(time.Hour)}
	start := time.Now()
	_, err := env.Move(context.Background(), p, opt)
	if !errors.Is(err, ErrWatchdog) {
		t.Fatalf("err %v", err)
	}
	if d := time.Since(start); d > 1*time.Second+fakeKillWait+2*time.Second {
		t.Fatalf("took %v", d)
	}
	s.hangRunner.mu.Lock()
	defer s.hangRunner.mu.Unlock()
	if last := s.calls[len(s.calls)-1]; last != "zfs inherit zfs-tierd:window tank/d" {
		t.Fatalf("window not closed:\n%s", strings.Join(s.calls, "\n"))
	}
}

// cancelOnOpen is hangRunner that delivers "SIGTERM" (cancel) while the
// zfs set opening the window runs; a cancelled set fails like a killed
// process would, although ZFS may already have applied it.
type cancelOnOpen struct {
	hangRunner
	cancel context.CancelFunc
}

func (c *cancelOnOpen) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "zfs" && len(args) > 1 && args[0] == "set" && strings.HasPrefix(args[1], "zfs-tierd:window=") {
		c.cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return c.hangRunner.Run(ctx, name, args...)
}

// SIGTERM while the window is being opened: the open completes and the
// window is closed again (measured 2026-12-04: a killed `zfs set` had
// already set the journal).
func TestCancelWhileOpening(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("data"), 0o644)
	tree, _ := scan.Walk(dir)
	var f *scan.File
	for _, x := range tree.Files() {
		f = x
	}
	c := candidate(f, nil)
	c.Bytes = 4
	ctx, cancel := context.WithCancel(context.Background())
	r := &cancelOnOpen{cancel: cancel}
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank", Mountpoint: dir, Members: oneMember(dir, tree),
		Selection: Selection{Move: []Candidate{c}}}
	ratio := 0.5
	opt := Options{Batch: config.Batch{MaxBytes: 64 << 20, MaxSeconds: 60, MaxOpenRatio: &ratio},
		Deadline: time.Now().Add(time.Hour)}
	env.Move(ctx, p, opt)
	if last := r.calls[len(r.calls)-1]; last != "zfs inherit zfs-tierd:window tank/d" {
		t.Fatalf("window not closed after cancel during open:\n%s", strings.Join(r.calls, "\n"))
	}
}
