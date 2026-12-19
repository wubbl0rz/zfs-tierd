package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/metrics"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// windowsCmd is the zfs get of the open windows, as status runs it.
const windowsCmd = "zfs get -H -s local -t filesystem -o name zfs-tierd:window"

// scrapeAllowed are the only commands a scrape may run: they read the
// pool's in-memory state and wake no disk (status runs the same).
var scrapeAllowed = []string{"zpool list ", "zpool status -j ", "zfs get "}

// allowRunner fails every command a scrape must not run, and every
// Stream (zdb), before the fake answers it.
type allowRunner struct {
	*zfstest.Fake
	t *testing.T
}

func (r allowRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := name + " " + strings.Join(args, " ")
	ok := false
	for _, p := range scrapeAllowed {
		ok = ok || strings.HasPrefix(cmd, p)
	}
	if !ok {
		r.t.Errorf("scrape ran %q: only %q may run", cmd, scrapeAllowed)
	}
	return r.Fake.Run(ctx, name, args...)
}

func (r allowRunner) Stream(_ context.Context, _ func(io.Reader) error, name string, args ...string) error {
	r.t.Errorf("scrape streamed %s %s", name, strings.Join(args, " "))
	return syscall.EPERM
}

// metricsCfg is a config with tiertest/data (enabled) and tiertest/old
// (disabled), listening on listen, with a state directory.
func metricsCfg(t *testing.T, listen string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\nmetrics:\n  listen: \"" + listen +
		"\"\ndatasets:\n  - name: tiertest/data\n  - name: tiertest/old\n    enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir()
	return cfg
}

// A scrape runs only zpool status -j per pool and the zfs get of the
// windows, and reads the state files: run history, totals, problems,
// keep list, emergency state.
func TestMetricsScrapeCommands(t *testing.T) {
	cfg := metricsCfg(t, "127.0.0.1:9567")
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	night := runlog.Run{Kind: runlog.KindNight, Started: now.Add(-10 * time.Hour), Ended: now.Add(-9 * time.Hour),
		Result: runlog.ResultOK, Placed: []runlog.Placed{{Dataset: "tiertest/data", SSD: 100, HDD: 900}}}
	if err := runlog.Append(cfg.StateDir, night, now); err != nil {
		t.Fatal(err)
	}
	if err := runlog.SaveProblems(cfg.StateDir, runlog.Problems{Kind: runlog.KindNight, Started: night.Started, Warnings: 2, Errors: 1}); err != nil {
		t.Fatal(err)
	}
	err := metrics.UpdateTotals(cfg.StateDir, func(tt *metrics.Totals) {
		tt.Add("tiertest", metrics.ToHDD, 3, 3000)
		tt.Last = map[string]metrics.Last{runlog.KindMove: {Started: now.Add(-time.Hour), Ended: now.Add(-59 * time.Minute),
			Result: runlog.ResultFailed}}
	})
	if err != nil {
		t.Fatal(err)
	}
	keep := `{"entries":[{"dataset":"tiertest/data","member":"tiertest/data","path":"/a","until":"2027-01-01T00:00:00Z"},` +
		`{"dataset":"tiertest/data","member":"tiertest/data","path":"/b","until":"2026-12-01T00:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(cfg.StateDir, "keep.json"), []byte(keep), 0o600); err != nil {
		t.Fatal(err)
	}

	f := zfstest.New(t)
	f.On("zpool status -j --json-int tiertest", testdata(t, "zpool-status-j.json"))
	f.On(windowsCmd, "tiertest/data\nother/x\n")
	f.On("zfs get -H -p -o value,source zfs-tierd:window tiertest/data", "{}\tlocal\n")
	f.On("zfs get -H -p -o value,source zfs-tierd:window other/x", "{}\tlocal\n")
	c := &zfs.Client{R: allowRunner{f, t}}
	got := string(metrics.Format(gatherMetrics(context.Background(), slog.New(slog.DiscardHandler), c, cfg, now)))
	for _, want := range []string{
		`zfs_tierd_ssd_used_bytes{pool="tiertest"} 23544320`,
		`zfs_tierd_hdd_size_bytes{pool="tiertest"} 2013265920`,
		`zfs_tierd_open_windows{pool="tiertest"} 1`,
		`zfs_tierd_open_windows{pool="other"} 1`,
		`zfs_tierd_dataset_bytes{pool="tiertest",dataset="tiertest/data",tier="hdd"} 900`,
		`zfs_tierd_last_run_success{kind="night"} 1`,
		`zfs_tierd_last_run_success{kind="move"} 0`,
		`zfs_tierd_last_run_duration_seconds{kind="night"} 3600`,
		`zfs_tierd_moved_bytes_total{pool="tiertest",direction="to_hdd"} 3000`,
		`zfs_tierd_problems{level="error"} 1`,
		`zfs_tierd_pinned_entries 1`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("no %s in\n%s", want, got)
		}
	}
	if strings.Contains(got, "tiertest/old") {
		t.Errorf("disabled dataset shown:\n%s", got)
	}
	// A pool with only an open window gets no counters: they would
	// vanish again once the window is closed.
	if strings.Contains(got, `_total{pool="other"`) {
		t.Errorf("counters for a pool with only a window:\n%s", got)
	}
	if len(f.Calls) != 4 {
		t.Errorf("calls %q, want one zpool status and a zfs get of the windows", f.Calls)
	}
}

// freeAddr returns a 127.0.0.1 address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := ln.Addr().String()
	ln.Close()
	return a
}

// get fetches url with method; code 0 if nothing answered.
func get(t *testing.T, method, url string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	cl := &http.Client{Timeout: 5 * time.Second}
	resp, err := cl.Do(req)
	if err != nil {
		return 0, err.Error(), nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

// testServer is a metricsServer whose scrapes count their gathers.
func testServer(t *testing.T, logs io.Writer) (*metricsServer, *atomic.Int32, string) {
	t.Helper()
	var n atomic.Int32
	mark := filepath.Join(t.TempDir(), metricsMarkName)
	m := newMetricsServer(slog.New(slog.NewTextHandler(logs, nil)), mark, func(_ context.Context, cfg *config.Config) []byte {
		n.Add(1)
		return []byte("zfs_tierd_pinned_entries 1\n")
	})
	t.Cleanup(m.close)
	return m, &n, mark
}

// GET /metrics answers in the text format, from the cache within its
// time to live; other paths are 404, other methods 405.
func TestMetricsServe(t *testing.T) {
	var logs bytes.Buffer
	m, n, mark := testServer(t, &logs)
	addr := freeAddr(t)
	m.apply(metricsCfg(t, addr))
	url := "http://" + addr + "/metrics"
	for range 3 {
		code, body, h := get(t, http.MethodGet, url)
		if code != 200 || body != "zfs_tierd_pinned_entries 1\n" || h.Get("Content-Type") != metrics.ContentType {
			t.Fatalf("GET: %d %q %v", code, body, h)
		}
	}
	if n.Load() != 1 {
		t.Errorf("%d gathers for 3 scrapes within the cache time, want 1", n.Load())
	}
	m.scrapeMu.Lock()
	m.cachedAt = time.Now().Add(-m.ttl)
	m.scrapeMu.Unlock()
	get(t, http.MethodGet, url)
	if n.Load() != 2 {
		t.Errorf("%d gathers after the cache expired, want 2", n.Load())
	}
	if code, _, _ := get(t, http.MethodGet, "http://"+addr+"/"); code != 404 {
		t.Errorf("GET /: %d, want 404", code)
	}
	if code, _, _ := get(t, http.MethodGet, "http://"+addr+"/metrics/x"); code != 404 {
		t.Errorf("GET /metrics/x: %d, want 404", code)
	}
	if code, _, h := get(t, http.MethodPost, url); code != 405 || h.Get("Allow") != "GET, HEAD" {
		t.Errorf("POST: %d %v, want 405", code, h)
	}
	if mk, ok := readMetricsMark(mark); !ok || mk.Addr != addr || mk.Err != "" {
		t.Errorf("marker %+v %v", mk, ok)
	}
	if st, err := os.Stat(mark); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("marker mode: %v %v, want 0600", st.Mode(), err)
	}
	if !strings.Contains(logs.String(), `msg="metrics served" url=`+url) {
		t.Errorf("log:\n%s", logs.String())
	}
}

// A new metrics.listen moves the endpoint (the old port is free at
// once); the same one keeps it but drops the cache of the old config;
// "" or no config turns it off and removes the marker.
func TestMetricsRebind(t *testing.T) {
	var logs bytes.Buffer
	m, n, mark := testServer(t, &logs)
	a, b := freeAddr(t), freeAddr(t)
	m.apply(metricsCfg(t, a))
	if code, _, _ := get(t, http.MethodGet, "http://"+a+"/metrics"); code != 200 {
		t.Fatalf("a: %d", code)
	}
	m.apply(metricsCfg(t, b))
	if code, _, _ := get(t, http.MethodGet, "http://"+a+"/metrics"); code != 0 {
		t.Errorf("a still served after the rebind: %d", code)
	}
	if code, _, _ := get(t, http.MethodGet, "http://"+b+"/metrics"); code != 200 {
		t.Errorf("b: %d", code)
	}
	// The old address can be taken again right away.
	if ln, err := net.Listen("tcp", a); err != nil {
		t.Errorf("a not free: %v", err)
	} else {
		ln.Close()
	}
	m.apply(metricsCfg(t, b))
	get(t, http.MethodGet, "http://"+b+"/metrics")
	if n.Load() != 3 {
		t.Errorf("%d gathers, want 3: a new config is gathered anew", n.Load())
	}
	m.apply(metricsCfg(t, ""))
	if code, _, _ := get(t, http.MethodGet, "http://"+b+"/metrics"); code != 0 {
		t.Errorf("b served with metrics off: %d", code)
	}
	if _, err := os.Stat(mark); !os.IsNotExist(err) {
		t.Errorf("marker left with metrics off: %v", err)
	}
	m.apply(metricsCfg(t, a))
	m.apply(nil)
	if code, _, _ := get(t, http.MethodGet, "http://"+a+"/metrics"); code != 0 {
		t.Errorf("served without a config: %d", code)
	}
	if !strings.Contains(logs.String(), `msg="metrics off"`) {
		t.Errorf("log:\n%s", logs.String())
	}
}

// A flood of connections cannot take the daemon's file descriptors:
// it serves metricsMaxConns at once, one request each, the rest wait.
func TestMetricsConnLimit(t *testing.T) {
	m, _, _ := testServer(t, io.Discard)
	m.maxConns = 2
	addr := freeAddr(t)
	m.apply(metricsCfg(t, addr))
	var idle []net.Conn
	for range m.maxConns {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		idle = append(idle, c)
	}
	scrape := func(timeout time.Duration) (*http.Response, error) {
		cl := &http.Client{Timeout: timeout}
		resp, err := cl.Get("http://" + addr + "/metrics")
		if err == nil {
			io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		return resp, err
	}
	if resp, err := scrape(500 * time.Millisecond); err == nil {
		t.Fatalf("served with %d connections held: %s", m.maxConns, resp.Status)
	}
	idle[0].Close()
	resp, err := scrape(5 * time.Second)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("not served after a connection closed: %v", err)
	}
	if !resp.Close {
		t.Error("connection kept alive: an idle one would hold a slot")
	}
}

// Clients that send no request lose their slot quickly: twice as many
// of them as slots delay a scrape by about metricsHeaderTimeout, far
// below Prometheus' 10 s scrape timeout.
func TestMetricsSlowClients(t *testing.T) {
	m, _, _ := testServer(t, io.Discard)
	m.maxConns = 2
	addr := freeAddr(t)
	m.apply(metricsCfg(t, addr))
	for range 2*m.maxConns - 1 {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	start := time.Now()
	cl := &http.Client{Timeout: 4 * time.Second}
	resp, err := cl.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatalf("scrape behind %d silent clients: %v", 2*m.maxConns-1, err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("scrape: %s", resp.Status)
	}
	t.Logf("served after %s", time.Since(start).Round(time.Millisecond))
}

// An IPv4 address is served on IPv4 only: Go's "tcp" would serve
// 0.0.0.0 on IPv6 as well.
func TestMetricsListenIPv4Only(t *testing.T) {
	for listen, want := range map[string]string{"0.0.0.0:9567": "tcp4", "127.0.0.1:9567": "tcp4",
		"[::]:9567": "tcp", "[::1]:9567": "tcp", "localhost:9567": "tcp"} {
		if got := listenNetwork(listen); got != want {
			t.Errorf("%s: %s, want %s", listen, got, want)
		}
	}
	if ln, err := net.Listen("tcp6", "[::1]:0"); err != nil {
		t.Skip("no IPv6 loopback:", err)
	} else {
		ln.Close()
	}
	m, _, _ := testServer(t, io.Discard)
	_, port, _ := net.SplitHostPort(freeAddr(t))
	m.apply(metricsCfg(t, "0.0.0.0:"+port))
	if m.addrNow() == "" {
		t.Fatal("not served")
	}
	if c, err := net.DialTimeout("tcp6", "[::1]:"+port, time.Second); err == nil {
		c.Close()
		t.Error("0.0.0.0 served on IPv6")
	}
	if code, _, _ := get(t, http.MethodGet, "http://127.0.0.1:"+port+"/metrics"); code != 200 {
		t.Errorf("IPv4: %d", code)
	}
}

// An address in use: one ERROR with the fix, the marker tells status and
// check, the daemon tries again and serves once the address is free.
func TestMetricsBindRetry(t *testing.T) {
	var logs bytes.Buffer
	m, _, mark := testServer(t, &logs)
	m.retry = 20 * time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	cfg := metricsCfg(t, addr)
	m.apply(cfg)
	time.Sleep(100 * time.Millisecond) // a few retries
	mk, ok := readMetricsMark(mark)
	if !ok || mk.Err == "" || mk.Addr != "" {
		t.Fatalf("marker %+v %v", mk, ok)
	}
	if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
		t.Errorf("%d errors, want 1:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), `level=ERROR msg="metrics not served: retrying every `+ui.Duration(m.retry)+`" listen=`+addr) ||
		!strings.Contains(logs.String(), `fix="`+metricsListenFix+`"`) {
		t.Errorf("log:\n%s", logs.String())
	}
	now := time.Now()
	if got := metricsText(addr, mk, true, now); !strings.HasPrefix(got, addr+", not served since ") {
		t.Errorf("status: %q", got)
	}
	fs := metricsFindings(cfg, mk, true, slog.LevelWarn)
	if len(fs) != 1 || fs[0].Level != slog.LevelWarn || fs[0].Msg != metricsNotServedMsg {
		t.Errorf("findings %+v", fs)
	}
	ln.Close()
	end := time.Now().Add(5 * time.Second)
	for m.addrNow() == "" && time.Now().Before(end) {
		time.Sleep(10 * time.Millisecond)
	}
	if code, _, _ := get(t, http.MethodGet, "http://"+addr+"/metrics"); code != 200 {
		t.Fatalf("not served after the address got free: %d\n%s", code, logs.String())
	}
	if mk, ok = readMetricsMark(mark); !ok || mk.Err != "" || mk.Addr != addr {
		t.Errorf("marker after the retry %+v", mk)
	}
	if got := metricsText(addr, mk, true, now); got != "http://"+addr+"/metrics" {
		t.Errorf("status: %q", got)
	}
}

// Any address is fine for check and the runs: remote scrapers are the
// usual case.
func TestMetricsFindings(t *testing.T) {
	for _, listen := range []string{"127.0.0.1:9567", "[::1]:9567", "localhost:9567", "0.0.0.0:9567", "[::]:9567",
		"192.0.2.1:9567", "host.example:9567", ""} {
		if fs := metricsFindings(metricsCfg(t, listen), metricsMark{Listen: listen}, true, slog.LevelWarn); len(fs) != 0 {
			t.Errorf("%q: findings %+v", listen, fs)
		}
	}
	if got := metricsText("", metricsMark{}, false, time.Now()); got != "" {
		t.Errorf("off: %q", got)
	}
}

// The running daemon cannot listen: an error in its own nightly run and
// in check (exit 1), a warning in run-once and the dry run, which report
// it for the daemon.
func TestMetricsNotServedLevels(t *testing.T) {
	passSelfTest(t)
	oldEnv := checkEnv
	t.Cleanup(func() { checkEnv = oldEnv })
	checkEnv = func() check.Env { return testEnv }
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "zfs-tierd.lock")
	dl, err := lock.TryLock(filepath.Join(dir, daemonLockName))
	if err != nil {
		t.Fatal(err)
	}
	defer dl.Unlock()
	const listen = "192.0.2.1:9567"
	b, _ := json.Marshal(metricsMark{Listen: listen, Err: "bind: cannot assign requested address", Since: time.Now()})
	if err := os.WriteFile(metricsMarkPath(lockPath), b, 0o644); err != nil {
		t.Fatal(err)
	}
	data := "schedule: \"02:00-06:00\"\nmetrics:\n  listen: \"" + listen + "\"\ndatasets:\n  - name: tiertest-scrub/data\n"
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir()
	for _, tc := range []struct {
		name, level string
		fn          func(c *zfs.Client, log *slog.Logger)
	}{
		{"daemon", "ERROR", func(c *zfs.Client, log *slog.Logger) {
			daemonRun(context.Background(), log, c, cfg, lockPath, time.Now().Add(time.Hour), func(string) {})
		}},
		{"run-once", "WARN", func(c *zfs.Client, log *slog.Logger) {
			cmdRunOnce(context.Background(), log, nil, c, cfgPath, cfg.StateDir, lockPath, true, nil)
		}},
		{"run-once --dry-run", "WARN", func(c *zfs.Client, log *slog.Logger) {
			dryRun(context.Background(), log, nil, c, cfg, opts{lock: lockPath})
		}},
		{"check", "ERROR", func(c *zfs.Client, log *slog.Logger) {
			cmdCheck(context.Background(), log, nil, c, cfg, false, lockPath, nil)
		}},
	} {
		var logs bytes.Buffer
		tc.fn(&zfs.Client{R: runKindFake(t)}, slog.New(slog.NewTextHandler(&logs, nil)))
		want := "level=" + tc.level + ` msg="metrics not served"`
		if n := strings.Count(logs.String(), `msg="metrics not served"`); n != 1 || !strings.Contains(logs.String(), want) {
			t.Errorf("%s: want one %s:\n%s", tc.name, want, &logs)
		}
	}
}

// The daemon serves the metrics of the config it loaded: a reload with
// another metrics.listen moves the endpoint, a failed reload keeps it,
// the stop closes it and removes the marker.
func TestDaemonMetricsReload(t *testing.T) {
	a, b := freeAddr(t), freeAddr(t)
	h := newHarness(t, at(0, 7, 0), "02:00-06:00")
	h.cfg.Metrics.Listen = a
	m, _, mark := testServer(t, io.Discard)
	h.metrics = m
	h.start(nil)
	if code, _, _ := get(t, http.MethodGet, "http://"+a+"/metrics"); code != 200 {
		t.Fatalf("a at the start: %d\n%s", code, h.logs)
	}
	h.mu.Lock()
	h.cfg = &config.Config{Schedule: sched(t, "02:00-06:00"), Datasets: []config.Dataset{{Name: "tank/a"}},
		Metrics: config.Metrics{Listen: b}}
	h.mu.Unlock()
	h.signal(syscall.SIGHUP)
	h.idle()
	if code, _, _ := get(t, http.MethodGet, "http://"+a+"/metrics"); code != 0 {
		t.Errorf("a after the reload: %d", code)
	}
	if code, _, _ := get(t, http.MethodGet, "http://"+b+"/metrics"); code != 200 {
		t.Errorf("b after the reload: %d\n%s", code, h.logs)
	}
	h.setConfig("", errors.New("bad yaml"))
	h.signal(syscall.SIGHUP)
	h.idle()
	if code, _, _ := get(t, http.MethodGet, "http://"+b+"/metrics"); code != 200 {
		t.Errorf("b after a failed reload: %d", code)
	}
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
	if code, _, _ := get(t, http.MethodGet, "http://"+b+"/metrics"); code != 0 {
		t.Errorf("b after the stop: %d", code)
	}
	if _, err := os.Stat(mark); !os.IsNotExist(err) {
		t.Errorf("marker left after the stop: %v", err)
	}
}

// Every run adds its numbers to the totals when it ends: moved by pool
// and direction, emergency runs; the skipped files are the last run's.
// A move (no history, no hooks) counts too.
func TestRunTotals(t *testing.T) {
	cfg := metricsCfg(t, "")
	log := slog.New(slog.DiscardHandler)
	ctx := context.Background()

	s, sctx, _ := newRunSum(ctx, log, runlog.KindNight, "daemon")
	s.begin(sctx, cfg, nil)
	summaryOf(sctx).tally("tiertest", mover.Tally{Files: 2, Bytes: 200}, mover.Tally{Files: 1, Bytes: 10},
		map[string]int{"young": 3, "kept on SSD": 1})
	s.end(sctx, 0)

	s, sctx, _ = newRunSum(ctx, log, runlog.KindEmergency, "daemon")
	s.begin(sctx, cfg, []string{"tiertest"})
	summaryOf(sctx).emergencyOn("tiertest")
	summaryOf(sctx).tally("tiertest", mover.Tally{Files: 5, Bytes: 500}, mover.Tally{}, nil)
	s.end(sctx, 1)

	s, sctx, _ = newRunSum(ctx, log, runlog.KindMove, "move")
	summaryOf(sctx).tally("tiertest", mover.Tally{}, mover.Tally{Files: 4, Bytes: 40}, map[string]int{"open": 2})
	s.endMove(sctx, cfg.StateDir, time.Now().Add(-time.Minute), 0)

	got, err := metrics.LoadTotals(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	want := []metrics.Moved{{Pool: "tiertest", Direction: metrics.ToHDD, Files: 7, Bytes: 700},
		{Pool: "tiertest", Direction: metrics.ToSSD, Files: 5, Bytes: 50}}
	if !slices.Equal(got.Moved, want) {
		t.Errorf("moved %+v, want %+v", got.Moved, want)
	}
	if got.EmergencyRuns["tiertest"] != 1 {
		t.Errorf("emergency runs %v", got.EmergencyRuns)
	}
	if got.Skipped == nil || got.Skipped.Kind != runlog.KindMove || !maps.Equal(got.Skipped.Pools["tiertest"], map[string]int{"open": 2}) {
		t.Errorf("skipped %+v", got.Skipped)
	}
	runs := lastRuns(nil, got)
	if len(runs) != 3 || runs[0].Kind != runlog.KindNight || !runs[0].OK || runs[1].Kind != runlog.KindEmergency || runs[1].OK ||
		runs[2].Kind != runlog.KindMove || !runs[2].OK || runs[2].Duration < 60 {
		t.Errorf("last runs %+v", runs)
	}
	// The night's skips by reason, in label form, until the next run.
	s, sctx, _ = newRunSum(ctx, log, runlog.KindNight, "daemon")
	s.begin(sctx, cfg, nil)
	summaryOf(sctx).tally("tiertest", mover.Tally{}, mover.Tally{}, map[string]int{"young": 3, "kept on SSD": 1})
	s.end(sctx, 0)
	got, _ = metrics.LoadTotals(cfg.StateDir)
	if !maps.Equal(got.Skipped.Pools["tiertest"], map[string]int{"young": 3, "kept_on_ssd": 1}) {
		t.Errorf("skipped %+v", got.Skipped)
	}
	// A move that never started records nothing.
	s, sctx, _ = newRunSum(ctx, log, runlog.KindMove, "move")
	s.endMove(sctx, cfg.StateDir, time.Time{}, 1)
	if again, _ := metrics.LoadTotals(cfg.StateDir); !again.Last[runlog.KindMove].Ended.Equal(got.Last[runlog.KindMove].Ended) {
		t.Error("a move that did not start was recorded")
	}
}

// status shows the metrics address below the schedule; while the
// running daemon cannot listen there, since when.
func TestStatusMetrics(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	cfg := metricsCfg(t, "127.0.0.1:9567")
	got, _ := runStatus(t, cfg, fakeSources(), 0, now)
	if !strings.Contains(got, "\nschedule:  02:00-06:00, next Sat 19 Dec 02:00\nmetrics:   http://127.0.0.1:9567/metrics\n") {
		t.Errorf("got:\n%s", got)
	}
	src := fakeSources()
	src.holder = func(p string) (int, bool) { return 42, strings.HasSuffix(p, daemonLockName) }
	src.metricsMark = func(p string) (metricsMark, bool) {
		if p != "/run/"+metricsMarkName {
			t.Errorf("marker path %s", p)
		}
		return metricsMark{Listen: "127.0.0.1:9567", Err: "bind: address already in use", Since: now.Add(-time.Hour)}, true
	}
	got, _ = runStatus(t, cfg, src, 0, now)
	if !strings.Contains(got, "\nmetrics:   127.0.0.1:9567, not served since Fri 18 Dec 11:00\n") {
		t.Errorf("got:\n%s", got)
	}
	got, _ = runStatus(t, metricsCfg(t, ""), src, 0, now)
	if strings.Contains(got, "metrics") {
		t.Errorf("metrics off, got:\n%s", got)
	}
}

// status --json has the metrics endpoint (null when off) and --short
// names it only while the running daemon cannot listen there.
func TestStatusMetricsJSONShort(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	ctx, log := context.Background(), slog.New(slog.DiscardHandler)
	running := fakeSources()
	running.holder = func(p string) (int, bool) { return 42, strings.HasSuffix(p, daemonLockName) }
	running.metricsMark = func(string) (metricsMark, bool) {
		return metricsMark{Listen: "127.0.0.1:9567", Addr: "127.0.0.1:9567", Since: now.Add(-time.Hour)}, true
	}
	// The daemon still serves the address of the config it read before.
	elsewhere := running
	elsewhere.metricsMark = func(string) (metricsMark, bool) {
		return metricsMark{Listen: "127.0.0.1:9999", Addr: "127.0.0.1:9999", Since: now.Add(-time.Hour)}, true
	}
	down := running
	down.metricsMark = func(string) (metricsMark, bool) {
		return metricsMark{Listen: "127.0.0.1:9567", Err: "bind: address already in use", Since: now.Add(-time.Hour)}, true
	}
	metricsOf := func(cfg *config.Config, src statusSources) string {
		var out bytes.Buffer
		statusJSONWith(ctx, log, &out, cfg, src, 0, now)
		var d struct {
			Metrics json.RawMessage `json:"metrics"`
		}
		if err := json.Unmarshal(out.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
		return string(d.Metrics)
	}
	short := func(cfg *config.Config, src statusSources) string {
		var out bytes.Buffer
		statusShortWith(ctx, log, &out, cfg, src, now)
		return out.String()
	}
	on := metricsCfg(t, "127.0.0.1:9567")
	for _, c := range []struct {
		name string
		cfg  *config.Config
		src  statusSources
		want string
	}{
		{"off", metricsCfg(t, ""), running, `null`},
		{"served", on, running, `{"listen":"127.0.0.1:9567","url":"http://127.0.0.1:9567/metrics","served":true,"error":null,"not_served_since":null}`},
		{"elsewhere", on, elsewhere, `{"listen":"127.0.0.1:9567","url":"http://127.0.0.1:9567/metrics","served":false,"error":null,"not_served_since":null}`},
		{"no daemon", on, fakeSources(), `{"listen":"127.0.0.1:9567","url":"http://127.0.0.1:9567/metrics","served":false,"error":null,"not_served_since":null}`},
		{"down", on, down, `{"listen":"127.0.0.1:9567","url":"http://127.0.0.1:9567/metrics","served":false,"error":"bind: address already in use","not_served_since":"2026-12-18T11:00:00Z"}`},
	} {
		if got := metricsOf(c.cfg, c.src); got != c.want {
			t.Errorf("%s: metrics %s, want %s", c.name, got, c.want)
		}
		if got, want := strings.Contains(short(c.cfg, c.src), "metrics not served"), c.name == "down"; got != want {
			t.Errorf("%s: --short has \"metrics not served\" %v, want %v", c.name, got, want)
		}
	}
}

// Pins have no expiry: they count, as do unexpired timed keeps.
func TestPinnedEntriesCountsPins(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	add := []mover.KeepEntry{
		{Dataset: "tank/data", Member: "tank/data", Path: "/tank/data/pin", Inode: 11, Pinned: true},
		{Dataset: "tank/data", Member: "tank/data", Path: "/tank/data/kept", Inode: 12, Until: now.Add(time.Hour)},
	}
	if _, err := mover.UpdateKeep(dir, add, nil, now); err != nil {
		t.Fatal(err)
	}
	if n := pinnedEntries(slog.New(slog.DiscardHandler), dir, now.Add(time.Minute)); n != 2 {
		t.Errorf("pinned entries: %d, want 2", n)
	}
	if n := pinnedEntries(slog.New(slog.DiscardHandler), dir, now.Add(2*time.Hour)); n != 1 {
		t.Errorf("after the timed keep expired: %d, want 1", n)
	}
}
