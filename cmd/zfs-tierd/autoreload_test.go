package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/sdnotify"
)

const reloadedMsg = `msg="config reloaded"`
const reloadFailedMsg = `msg="config reload failed: keeping the previous config"`

func (h *harness) setStamp(mtime int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stamp = fileStamp{mtime: mtime, size: 100, ino: 7}
}

func (h *harness) count(msg string) int { return strings.Count(h.logs.String(), msg) }

// A changed config file is loaded once its stamp stayed the same for the
// settle time; an unchanged one is never loaded again, and a SIGHUP
// that loaded the change leaves nothing for the poll.
func TestDaemonConfigPoll(t *testing.T) {
	h := newHarness(t, at(0, 7, 0), "02:00-06:00")
	h.watch = true
	h.setStamp(1)
	h.start(nil)
	h.advance(at(0, 7, 1))
	if n := h.count(reloadedMsg); n != 0 {
		t.Fatalf("unchanged file loaded %d times:\n%s", n, h.logs)
	}
	// Changed: seen at 07:02, still being written at 07:02:05.
	h.setStamp(2)
	h.advance(at(0, 7, 2))
	if n := h.count(reloadedMsg); n != 0 {
		t.Fatalf("file loaded when the change was first seen:\n%s", h.logs)
	}
	h.setStamp(3)
	h.advance(at(0, 7, 2).Add(5 * time.Second))
	if n := h.count(reloadedMsg); n != 0 {
		t.Fatalf("file loaded before it settled:\n%s", h.logs)
	}
	h.setConfig("03:00-05:00", nil)
	h.advance(at(0, 7, 2).Add(10 * time.Second))
	if n := h.count(reloadedMsg); n != 1 || !strings.Contains(h.logs.String(), `schedule=03:00-05:00`) {
		t.Fatalf("settled file loaded %d times:\n%s", n, h.logs)
	}
	h.advance(at(0, 7, 3).Add(10 * time.Second))
	h.advance(at(0, 7, 4).Add(10 * time.Second))
	if n := h.count(reloadedMsg); n != 1 {
		t.Fatalf("unchanged file loaded again (%d):\n%s", n, h.logs)
	}
	// SIGHUP takes a change before the poll sees it.
	h.setStamp(4)
	h.signal(syscall.SIGHUP)
	h.idle()
	h.advance(at(0, 7, 5).Add(10 * time.Second))
	h.advance(at(0, 7, 6).Add(10 * time.Second))
	if n := h.count(reloadedMsg); n != 2 {
		t.Fatalf("reloads after SIGHUP: %d, want 2:\n%s", n, h.logs)
	}
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// A broken file keeps the previous config: one error per change of the
// file (also a missing one), the marker for status and the STATUS line
// say so; the fixed file is loaded and clears both.
func TestDaemonConfigBroken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	n, err := sdnotify.Dial(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

	h := newHarness(t, at(0, 7, 0), "02:00-06:00")
	h.watch = true
	h.markPath = filepath.Join(t.TempDir(), configMarkName)
	h.setStamp(1)
	h.start(n)

	h.setStamp(2)
	h.setConfig("", &config.InvalidError{Path: "/c.yaml", Err: errors.New("line 1: bad yaml")})
	h.advance(at(0, 7, 1))
	h.advance(at(0, 7, 1).Add(5 * time.Second))
	for m := 2; m < 5; m++ {
		h.advance(at(0, 7, m).Add(5 * time.Second))
	}
	if c := h.count(reloadFailedMsg); c != 1 || !strings.Contains(h.logs.String(), `fix="zfs-tierd config edit"`) {
		t.Fatalf("broken file logged %d times, want once with its fix:\n%s", c, h.logs)
	}
	m, ok := readConfigMark(h.markPath)
	if !ok || !m.Since.Equal(at(0, 7, 1).Add(5*time.Second)) || m.Fix != InvalidConfigFix || m.RecoverOnly {
		t.Fatalf("marker %+v %v", m, ok)
	}
	// Deleted: one more error, the marker keeps its time.
	h.mu.Lock()
	h.stamp = fileStamp{err: "stat /c.yaml: no such file or directory"}
	h.mu.Unlock()
	h.setConfig("", &config.NotFoundError{Path: "/c.yaml"})
	h.advance(at(0, 7, 5).Add(5 * time.Second))
	h.advance(at(0, 7, 5).Add(10 * time.Second))
	h.advance(at(0, 7, 6).Add(10 * time.Second))
	if c := h.count(reloadFailedMsg); c != 2 {
		t.Fatalf("missing file: %d errors, want 2:\n%s", c, h.logs)
	}
	if m, _ := readConfigMark(h.markPath); !m.Since.Equal(at(0, 7, 1).Add(5*time.Second)) || m.Fix != NoConfigFix {
		t.Fatalf("marker after delete %+v", m)
	}
	// Fixed.
	h.setStamp(3)
	h.setConfig("02:00-06:00", nil)
	h.advance(at(0, 7, 7).Add(10 * time.Second))
	h.advance(at(0, 7, 7).Add(15 * time.Second))
	if c := h.count(reloadedMsg); c != 1 {
		t.Fatalf("fixed file loaded %d times:\n%s", c, h.logs)
	}
	if _, err := os.Stat(h.markPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("marker left after the fix: %v", err)
	}
	h.signal(syscall.SIGTERM)
	h.expectExit(0)

	var got []string
	buf := make([]byte, 4096)
	for {
		conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		k, err := conn.Read(buf)
		if err != nil {
			break
		}
		got = append(got, string(buf[:k]))
	}
	want := []string{"STATUS=recovering open windows", "READY=1", "STATUS=idle, next run 02:00",
		"STATUS=idle, next run 02:00; config invalid: previous config in use", "STATUS=idle, next run 02:00",
		"STOPPING=1", "STATUS=stopping"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("notifications:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A daemon started with a broken config marks itself recover-only; a
// marker left by a killed daemon is removed at the start.
func TestDaemonConfigMarkStart(t *testing.T) {
	h := newHarness(t, at(0, 7, 0), "")
	h.markPath = filepath.Join(t.TempDir(), configMarkName)
	h.start(nil)
	m, ok := readConfigMark(h.markPath)
	if !ok || !m.RecoverOnly || m.Fix != NoConfigFix || !m.Since.Equal(at(0, 7, 0)) {
		t.Fatalf("marker %+v %v", m, ok)
	}
	h.signal(syscall.SIGTERM)
	h.expectExit(0)

	h = newHarness(t, at(0, 7, 0), "02:00-06:00")
	h.markPath = staleMark(t, m)
	h.start(nil)
	if _, err := os.Stat(h.markPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale marker kept: %v", err)
	}
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// staleMark writes m as a stale marker and returns its path.
func staleMark(t *testing.T, m configMark) string {
	p := filepath.Join(t.TempDir(), configMarkName)
	b, _ := json.Marshal(m)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// statFile tells a rewritten file and a missing one from the old one.
func TestStatFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := statFile(p)
	if a.err != "" || a.ino == 0 || a != statFile(p) {
		t.Fatalf("stamp %+v", a)
	}
	// Replaced the way editors do: new inode, same size and time.
	tmp := p + ".new"
	if err := os.WriteFile(tmp, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(p)
	os.Chtimes(tmp, fi.ModTime(), fi.ModTime())
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
	if b := statFile(p); b == a {
		t.Fatalf("replaced file has the old stamp %+v", b)
	}
	os.Remove(p)
	if c := statFile(p); c.err == "" {
		t.Fatalf("missing file: %+v", c)
	}
}

// status with the daemon's marker: the daemon line and its fix, the
// trouble word of --short, the JSON field; nothing without a running
// daemon (a marker left by a killed one).
func TestStatusConfigInvalid(t *testing.T) {
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	since := time.Date(2026, 12, 16, 14, 2, 0, 0, time.UTC)
	src := fakeSources()
	src.holder = func(p string) (int, bool) { return 7, p != src.lockPath }
	src.mark = func(p string) (configMark, bool) {
		if p != configMarkPath(src.lockPath) {
			t.Errorf("marker path %s", p)
		}
		return configMark{Since: since, Fix: InvalidConfigFix}, true
	}
	got, _ := runStatus(t, statusCfg(t), src, 0, now)
	if w := "\ndaemon:    running, config invalid since Wed 16 Dec 14:02\n  zfs-tierd config edit\n"; !strings.Contains(got, w) {
		t.Errorf("want %q in:\n%s", w, got)
	}
	var buf bytes.Buffer
	statusShortWith(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), &buf, statusCfg(t), src, now)
	if w := "tank: SSD 30%, HDDs 20%, no run yet, next Thu 17 Dec 02:00, config invalid\n"; buf.String() != w {
		t.Errorf("short: %q, want %q", buf.String(), w)
	}
	buf.Reset()
	statusJSONWith(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), &buf, statusCfg(t), src, 0, now)
	var doc struct {
		Daemon map[string]any `json:"daemon"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err, buf.String())
	}
	if doc.Daemon["config_invalid_since"] != "2026-12-16T14:02:00Z" || doc.Daemon["fix"] != InvalidConfigFix {
		t.Errorf("json daemon %v", doc.Daemon)
	}

	src.holder = func(string) (int, bool) { return 0, false }
	got, _ = runStatus(t, statusCfg(t), src, 0, now)
	if strings.Contains(got, "config invalid") {
		t.Errorf("marker shown without a daemon:\n%s", got)
	}
}

// status that cannot read the config itself says whether the daemon
// keeps the previous one.
func TestLogDaemonMark(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "zfs-tierd.lock")
	since := time.Date(2026, 12, 16, 14, 2, 0, 0, time.UTC)
	b, _ := json.Marshal(configMark{Since: since, Fix: InvalidConfigFix})
	if err := os.WriteFile(configMarkPath(lockPath), b, 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	// Commands log from WARN up by default: the line must get through.
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	logDaemonMark(log, func(string) (int, bool) { return 0, false }, lockPath)
	if buf.Len() != 0 {
		t.Errorf("logged without a daemon: %s", &buf)
	}
	logDaemonMark(log, func(p string) (int, bool) { return 7, p == filepath.Join(dir, daemonLockName) }, lockPath)
	if w := `msg="daemon keeps the previous config" config_invalid_since="2026-12-16 14:02+00:00"`; !strings.Contains(buf.String(), w) {
		t.Errorf("want %s in %s", w, &buf)
	}
}
