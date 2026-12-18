//go:build integration

package test

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// scrape GETs url and returns the status code and body.
func scrape(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

// sampleValue returns the value of the sample line that starts with
// series ("" if none).
func sampleValue(body, series string) string {
	for _, l := range strings.Split(body, "\n") {
		if v, ok := strings.CutPrefix(l, series+" "); ok {
			return v
		}
	}
	return ""
}

// The daemon serves /metrics on a localhost port: after its nightly run
// the scrape shows the fill, the dataset's data, the run and the moved
// file; the counter survives a restart; the port closes with the daemon.
func TestDaemonMetrics(t *testing.T) {
	ds, mp := dataset(t, "metrics")
	writeRandom(t, mp+"/a.bin", 3*MiB)
	poolSync(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	url := "http://" + addr + "/metrics"
	cfg := daemonConfig(t, ds, schedule(true))
	withMetrics := func(sched string) {
		c := fmt.Sprintf("schedule: %q\nbatch:\n  max_bytes: 32M\n  max_seconds: 5\nmetrics:\n  listen: %q\n"+
			"datasets:\n  - name: %s\n    rules:\n      min_age: 0\n", sched, addr, ds)
		if err := os.WriteFile(cfg, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	withMetrics(schedule(true))
	pool := itPool(t)

	d := startDaemon(t, nil, "--config", cfg)
	d.waitFor(t, "metrics served", "", 30*time.Second)
	d.waitFor(t, "run finished", "", 2*time.Minute)
	d.waitFor(t, "waiting for the schedule", "", 30*time.Second)
	code, body := scrape(t, url)
	if code != 200 {
		t.Fatalf("GET %s: %d\n%s", url, code, body)
	}
	t.Logf("scrape:\n%s", body)
	p := `{pool="` + pool + `"`
	for series, want := range map[string]string{
		`zfs_tierd_moved_files_total` + p + `,direction="to_hdd"}`:          "1",
		`zfs_tierd_moved_bytes_total` + p + `,direction="to_hdd"}`:          fmt.Sprint(3 * MiB),
		`zfs_tierd_moved_files_total` + p + `,direction="to_ssd"}`:          "0",
		`zfs_tierd_last_run_success{kind="night"}`:                          "1",
		`zfs_tierd_open_windows` + p + `}`:                                  "0",
		`zfs_tierd_emergency_runs_total` + p + `}`:                          "0",
		`zfs_tierd_problems{level="error"}`:                                 "0",
		`zfs_tierd_pinned_entries`:                                          "0",
		`zfs_tierd_dataset_bytes` + p + `,dataset="` + ds + `",tier="ssd"}`: "0",
		`zfs_tierd_dataset_bytes` + p + `,dataset="` + ds + `",tier="hdd"}`: fmt.Sprint(3 * MiB),
	} {
		if got := sampleValue(body, series); got != want {
			t.Errorf("%s = %q, want %q", series, got, want)
		}
	}
	for _, series := range []string{`zfs_tierd_ssd_used_bytes` + p + `}`, `zfs_tierd_ssd_limit_bytes` + p + `}`,
		`zfs_tierd_hdd_used_bytes` + p + `}`, `zfs_tierd_hdd_size_bytes` + p + `}`,
		`zfs_tierd_last_run_timestamp_seconds{kind="night"}`, `zfs_tierd_last_run_duration_seconds{kind="night"}`} {
		if !regexp.MustCompile(`^[0-9.]+$`).MatchString(sampleValue(body, series)) {
			t.Errorf("%s: no number in the scrape", series)
		}
	}
	if !strings.Contains(body, "# TYPE zfs_tierd_moved_files_total counter\n") ||
		!regexp.MustCompile(`(?m)^zfs_tierd_build_info\{version="[^"]+"\} 1$`).MatchString(body) {
		t.Errorf("scrape:\n%s", body)
	}
	if code, _ := scrape(t, "http://"+addr+"/"); code != 404 {
		t.Errorf("GET /: %d, want 404", code)
	}
	r := tierd(t, "--config", cfg, "--lock", testLock(t), "status")
	out, err := r.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "metrics:") || !strings.Contains(string(out), url) {
		t.Errorf("status (%v):\n%s", err, out)
	}

	// After a restart outside the schedule the counter goes on.
	d.signal(t, syscall.SIGTERM)
	if code := d.wait(t, time.Minute); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if _, err := http.Get(url); err == nil {
		t.Error("port still open after the stop")
	}
	withMetrics(schedule(false))
	d = startDaemon(t, nil, "--config", cfg)
	d.waitFor(t, "metrics served", "", 30*time.Second)
	_, body = scrape(t, url)
	if got := sampleValue(body, `zfs_tierd_moved_files_total`+p+`,direction="to_hdd"}`); got != "1" {
		t.Errorf("moved files after the restart: %q\n%s", got, body)
	}
	d.signal(t, syscall.SIGTERM)
	if code := d.wait(t, time.Minute); code != 0 {
		t.Fatalf("exit %d", code)
	}
}
