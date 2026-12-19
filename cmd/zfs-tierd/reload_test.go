package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/sdnotify"
)

const reloadedMsg = `msg="config reloaded"`
const reloadFailedMsg = `msg="config reload failed: keeping the previous config"`

func (h *harness) count(msg string) int { return strings.Count(h.logs.String(), msg) }

func (h *harness) setSum(s string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sum = s
}

// reloadNow sends SIGHUP and waits for the loop.
func (h *harness) reloadNow() {
	h.signal(syscall.SIGHUP)
	h.idle()
}

// A reload names every change in a record of its own, and changes=0
// for the same config.
func TestDaemonReloadChanges(t *testing.T) {
	h := newHarness(t, at(0, 7, 0), "02:00-06:00")
	h.start(nil)
	h.reloadNow()
	if !strings.Contains(h.logs.String(), `msg="config reloaded" changes=0 schedule=02:00-06:00`) ||
		h.count(`msg="config changed"`) != 0 {
		t.Fatalf("same config:\n%s", h.logs)
	}
	h.mu.Lock()
	h.cfg = &config.Config{Schedule: sched(t, "03:00-05:00"), Metrics: config.Metrics{Listen: "0.0.0.0:9567"},
		Datasets: []config.Dataset{{Name: "tank/b"}}}
	h.mu.Unlock()
	h.reloadNow()
	for _, w := range []string{
		`msg="config reloaded" changes=4 schedule=03:00-05:00`,
		`msg="config changed" option=schedule old=02:00-06:00 new=03:00-05:00`,
		`msg="config changed" option=metrics.listen old="" new=0.0.0.0:9567`,
		`msg="config changed" dataset=tank/b change=added`,
		`msg="config changed" dataset=tank/a change=removed`,
	} {
		if !strings.Contains(h.logs.String(), w) {
			t.Errorf("want %s in:\n%s", w, h.logs)
		}
	}
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// A broken file keeps the previous config: the error, the marker for
// status and the STATUS line say so; the marker names the version
// read; the fixed file is loaded and clears both.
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
	h.markPath = filepath.Join(t.TempDir(), configMarkName)
	h.setSum("s1")
	h.start(n)
	if m, ok := readConfigMark(h.markPath); !ok || m.Path != "/c.yaml" || m.Sum != "s1" || m.invalid() {
		t.Fatalf("marker at the start %+v %v", m, ok)
	}

	h.setSum("s2")
	h.setConfig("", &config.InvalidError{Path: "/c.yaml", Err: errors.New("line 1: bad yaml")})
	h.clock.set(at(0, 7, 1))
	h.reloadNow()
	if c := h.count(reloadFailedMsg); c != 1 || !strings.Contains(h.logs.String(), `fix="zfs-tierd config edit"`) {
		t.Fatalf("broken file logged %d times, want once with its fix:\n%s", c, h.logs)
	}
	m, ok := readConfigMark(h.markPath)
	if !ok || !m.Since.Equal(at(0, 7, 1)) || m.Fix != InvalidConfigFix || m.RecoverOnly || m.Sum != "s2" {
		t.Fatalf("marker %+v %v", m, ok)
	}
	// Deleted: one more error, the marker keeps its time.
	h.setSum("")
	h.setConfig("", &config.NotFoundError{Path: "/c.yaml"})
	h.clock.set(at(0, 7, 5))
	h.reloadNow()
	if c := h.count(reloadFailedMsg); c != 2 {
		t.Fatalf("missing file: %d errors, want 2:\n%s", c, h.logs)
	}
	if m, _ := readConfigMark(h.markPath); !m.Since.Equal(at(0, 7, 1)) || m.Fix != NoConfigFix || m.Sum != "" {
		t.Fatalf("marker after delete %+v", m)
	}
	// Fixed.
	h.setSum("s3")
	h.setConfig("02:00-06:00", nil)
	h.reloadNow()
	if c := h.count(reloadedMsg); c != 1 {
		t.Fatalf("fixed file loaded %d times:\n%s", c, h.logs)
	}
	if m, ok := readConfigMark(h.markPath); !ok || m.invalid() || m.Fix != "" || m.Sum != "s3" {
		t.Fatalf("marker after the fix %+v %v", m, ok)
	}
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
	if _, err := os.Stat(h.markPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("marker left after the stop: %v", err)
	}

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
// marker left by a killed daemon is replaced at the start.
func TestDaemonConfigMarkStart(t *testing.T) {
	h := newHarness(t, at(0, 7, 0), "")
	h.markPath = filepath.Join(t.TempDir(), configMarkName)
	h.start(nil)
	m, ok := readConfigMark(h.markPath)
	if !ok || !m.RecoverOnly || m.Fix != NoConfigFix || !m.Since.Equal(at(0, 7, 0)) {
		t.Fatalf("marker %+v %v", m, ok)
	}
	// Root only: it holds the sha256 of a config only root may read.
	if st, err := os.Stat(h.markPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("marker mode: %v %v, want 0600", st.Mode(), err)
	}
	h.signal(syscall.SIGTERM)
	h.expectExit(0)

	h = newHarness(t, at(0, 7, 0), "02:00-06:00")
	h.markPath = staleMark(t, m)
	h.start(nil)
	if m, ok := readConfigMark(h.markPath); !ok || m.invalid() {
		t.Fatalf("stale marker kept: %+v %v", m, ok)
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

// daemonSetup is a config file, a daemon lock held by this process and
// the daemon's marker naming the file as read now. It returns the
// config path and the mover lock path.
func daemonSetup(t *testing.T) (cfgPath, lockPath string) {
	dir := t.TempDir()
	cfgPath, lockPath = filepath.Join(dir, "config.yaml"), filepath.Join(dir, "zfs-tierd.lock")
	if err := os.WriteFile(cfgPath, []byte("schedule: \"02:00-06:00\"\ndatasets: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := lock.TryLock(filepath.Join(dir, daemonLockName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Unlock() })
	b, _ := json.Marshal(configMark{Path: cfgPath, Sum: fileSum(cfgPath)})
	if err := os.WriteFile(configMarkPath(lockPath), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return cfgPath, lockPath
}

// check, the runs and status warn when the file changed since the
// running daemon read it; not for another file or without a daemon.
func TestDaemonConfigChanged(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	cfgPath, lockPath := daemonSetup(t)
	if daemonConfigChanged(log, lockPath, cfgPath) {
		t.Fatal("unchanged file reported")
	}
	if err := os.WriteFile(cfgPath, []byte("schedule: \"03:00-06:00\"\ndatasets: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !daemonConfigChanged(log, lockPath, cfgPath) {
		t.Fatal("changed file not reported")
	}
	other := filepath.Join(t.TempDir(), "config.yaml")
	os.WriteFile(other, []byte("x"), 0o644)
	if daemonConfigChanged(log, lockPath, other) {
		t.Error("another file reported")
	}
	// The same file by another name: a symlink to it or to its directory.
	link := filepath.Join(t.TempDir(), "link.yaml")
	dirLink := filepath.Join(t.TempDir(), "etc")
	if err := os.Symlink(cfgPath, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(cfgPath), dirLink); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, filepath.Join(dirLink, filepath.Base(cfgPath))} {
		if !daemonConfigChanged(log, lockPath, p) {
			t.Errorf("changed file via %s not reported", p)
		}
	}
	if daemonConfigChanged(log, filepath.Join(t.TempDir(), "zfs-tierd.lock"), cfgPath) {
		t.Error("reported without a daemon")
	}

	var buf bytes.Buffer
	logConfigFindings(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), &config.Config{Path: cfgPath}, lockPath)
	if w := `level=WARN msg="config changed since the daemon read it" fix="systemctl reload zfs-tierd"`; !strings.Contains(buf.String(), w) {
		t.Errorf("want %s in %s", w, &buf)
	}

	cfg := statusCfg(t)
	cfg.Path = cfgPath
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	src := fakeSources()
	src.lockPath = lockPath
	src.holder = func(p string) (int, bool) { return 7, p != lockPath }
	src.mark, src.sum = readConfigMark, fileSum
	got, _ := runStatus(t, cfg, src, 0, now)
	if w := "\ndaemon:    running, config changed since read\n  systemctl reload zfs-tierd\n"; !strings.Contains(got, w) {
		t.Errorf("want %q in:\n%s", w, got)
	}
	buf.Reset()
	statusShortWith(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), &buf, cfg, src, now)
	if !strings.Contains(buf.String(), ", config changed\n") {
		t.Errorf("short: %q", buf.String())
	}
}

// Commands that write the config make the daemon that reads it load
// it at once (SIGHUP); one that reads another file is left alone.
func TestTellDaemon(t *testing.T) {
	cfgPath, lockPath := daemonSetup(t)
	hup := make(chan os.Signal, 4)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	defer func(l string) { writerLock = l }(writerLock)
	writerLock = lockPath
	got := func() bool {
		select {
		case <-hup:
			return true
		case <-time.After(300 * time.Millisecond):
			return false
		}
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	if code := writeConfig(log, &configFile{path: cfgPath}, []byte("datasets: []\n")); code != 0 || !got() {
		t.Fatalf("config set: exit %d, no SIGHUP\n%s", code, &buf)
	}
	tmp := filepath.Join(filepath.Dir(cfgPath), "edit.yaml")
	os.WriteFile(tmp, []byte("datasets: []\n# edited\n"), 0o644)
	old, _ := os.ReadFile(cfgPath)
	var keep bool
	if code := saveEdit(log, nil, cfgPath, tmp, old, &keep); code != 0 || !got() {
		t.Fatalf("config edit: exit %d, no SIGHUP\n%s", code, &buf)
	}
	other := filepath.Join(t.TempDir(), "config.yaml")
	if code := writeConfig(log, &configFile{path: other}, []byte("datasets: []\n")); code != 0 || got() {
		t.Fatalf("another file: exit %d, SIGHUP sent\n%s", code, &buf)
	}
	if strings.Contains(buf.String(), "level=WARN") {
		t.Errorf("warnings:\n%s", &buf)
	}
}

// The SIGHUP of a config writer reaches only a process that has the
// daemon lock open: /proc/locks may name a pid that exited and is in
// use again.
func TestSignalHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), daemonLockName)
	l, err := lock.TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Unlock()
	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer other.Process.Kill()
	exited := make(chan error, 1)
	go func() { exited <- other.Wait() }()
	if err := signalHolder(other.Process.Pid, path, unix.SIGHUP); !errors.Is(err, errNotHolder) {
		t.Errorf("process without the lock: %v, want errNotHolder", err)
	}
	select {
	case err := <-exited:
		t.Errorf("process without the lock got the signal: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	if err := signalHolder(os.Getpid(), path, unix.SIGHUP); err != nil {
		t.Fatalf("holder: %v", err)
	}
	select {
	case <-hup:
	case <-time.After(2 * time.Second):
		t.Error("holder got no SIGHUP")
	}
}
