package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/metrics"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// metricsCfg is a config with the metrics in a new directory (returned).
func metricsCfg(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "textfile")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\nmetrics:\n  textfile_dir: " + dir +
		"\ndatasets:\n  - name: tiertest-scrub/data\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir()
	return cfg, dir
}

// readMetrics returns the lines of the metrics file in dir ("" if none).
func readMetrics(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, metrics.FileName))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func fakeSpecial(t *testing.T, sp mover.Special, err error) {
	t.Helper()
	old := metricsSpecial
	metricsSpecial = func(context.Context, string) (mover.Special, error) { return sp, err }
	t.Cleanup(func() { metricsSpecial = old })
}

// The end of a run writes the metrics from its summary, the history of
// the other kinds, the fill read then and the emergency state.
func TestRunSumMetrics(t *testing.T) {
	cfg, dir := metricsCfg(t)
	fakeSpecial(t, mover.Special{Size: 1000, Alloc: 300, ReservePct: 25}, nil)
	now := time.Now()
	old := runlog.Run{Kind: runlog.KindManual, Started: now.Add(-2 * time.Hour), Ended: now.Add(-time.Hour),
		Result: runlog.ResultFailed, ExitCode: 1, Errors: 4}
	if err := runlog.Append(cfg.StateDir, old, now); err != nil {
		t.Fatal(err)
	}
	if err := emergency.Update(emergency.Path(cfg.StateDir), now, func(s *emergency.State) {
		s.Runs = append(s.Runs, emergency.Run{Pool: "tiertest-scrub", Started: now.Add(-time.Hour)},
			emergency.Run{Pool: "tiertest-scrub", Started: now.Add(-8 * 24 * time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	s, ctx, log := newRunSum(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), runlog.KindNight, "daemon")
	s.begin(ctx, cfg, nil)
	summaryOf(ctx).add(dsRow{Status: "done", Files: 7, Bytes: 7000, Correct: 1, Skipped: 2})
	log.Warn("careful")
	s.end(ctx, 0)
	got := readMetrics(t, dir)
	for _, want := range []string{
		`zfs_tierd_last_run_moved_files{kind="night"} 7` + "\n",
		`zfs_tierd_last_run_moved_bytes{kind="night"} 7000` + "\n",
		`zfs_tierd_last_run_corrected_files{kind="night"} 1` + "\n",
		`zfs_tierd_last_run_skipped_files{kind="night"} 2` + "\n",
		`zfs_tierd_last_run_warnings{kind="night"} 1` + "\n",
		`zfs_tierd_last_run_result{kind="night",result="ok"} 1` + "\n",
		`zfs_tierd_last_run_result{kind="manual",result="failed"} 1` + "\n",
		`zfs_tierd_last_run_errors{kind="manual"} 4` + "\n",
		`zfs_tierd_ssd_used_bytes{pool="tiertest-scrub"} 300` + "\n",
		`zfs_tierd_ssd_data_limit_bytes{pool="tiertest-scrub"} 750` + "\n",
		`zfs_tierd_emergency_runs_7d{pool="tiertest-scrub"} 1` + "\n",
		`zfs_tierd_build_info{version=`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
	if strings.Contains(got, `kind="emergency"`) || strings.Contains(got, "ssd_full_days") {
		t.Errorf("metrics without data:\n%s", got)
	}
	if strings.Contains(logs.String(), MetricsSkippedMsg) {
		t.Errorf("log:\n%s", &logs)
	}
}

// A metrics directory that cannot be written is a warning: the run's
// history is saved, check reports it, and off ("") writes nothing.
func TestMetricsDir(t *testing.T) {
	fakeSpecial(t, mover.Special{}, errors.New("no pool"))
	run := func(cfg *config.Config) string {
		var logs bytes.Buffer
		s, ctx, _ := newRunSum(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), runlog.KindManual, "run-once")
		s.begin(ctx, cfg, nil)
		s.end(ctx, 0)
		if runs, err := runlog.Load(cfg.StateDir); err != nil || len(runs) == 0 {
			t.Errorf("history %v, err %v", runs, err)
		}
		return logs.String()
	}

	cfg, dir := metricsCfg(t)
	if fs := metricsFindings(cfg); len(fs) != 0 {
		t.Errorf("good dir: %+v", fs)
	}

	// Off.
	cfg.Metrics.TextfileDir = ""
	if fs := metricsFindings(cfg); len(fs) != 0 {
		t.Errorf("off: %+v", fs)
	}
	if l := run(cfg); readMetrics(t, dir) != "" || strings.Contains(l, MetricsSkippedMsg) {
		t.Errorf("off: wrote metrics or warned\n%s", l)
	}

	// Missing.
	cfg.Metrics.TextfileDir = filepath.Join(dir, "missing")
	fs := metricsFindings(cfg)
	if len(fs) != 1 || fs[0].Msg != MetricsSkippedMsg || fs[0].Level != slog.LevelWarn ||
		len(fs[0].Fix) != 1 || fs[0].Fix[0] != "mkdir -p "+cfg.Metrics.TextfileDir {
		t.Errorf("missing: %+v", fs)
	}
	if l := run(cfg); !strings.Contains(l, `level=WARN msg="metrics not written"`) || !strings.Contains(l, "fix=") {
		t.Errorf("missing: log\n%s", l)
	}

	// Writable by others: refused, also by the runs.
	cfg.Metrics.TextfileDir = dir
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	fs = metricsFindings(cfg)
	if len(fs) != 1 || !strings.Contains(fs[0].Text(), "writable by others") {
		t.Errorf("unsafe: %+v", fs)
	}
	if l := run(cfg); !strings.Contains(l, `level=WARN msg="metrics not written"`) || readMetrics(t, dir) != "" {
		t.Errorf("unsafe: wrote metrics or no warning\n%s", l)
	}
	var dry bytes.Buffer
	logMetricsDir(slog.New(slog.NewTextHandler(&dry, nil)), cfg)
	if !strings.Contains(dry.String(), `level=WARN msg="metrics not written"`) {
		t.Errorf("dry run log:\n%s", &dry)
	}

	// --allow-unsafe-paths: written, with its warning.
	var unsafe bytes.Buffer
	defer func() { allowUnsafePaths, unsafeLog = false, nil }()
	allowUnsafePaths, unsafeLog = true, slog.New(slog.NewTextHandler(&unsafe, nil))
	if fs := metricsFindings(cfg); len(fs) != 0 {
		t.Errorf("--allow-unsafe-paths: %+v", fs)
	}
	if l := run(cfg); strings.Contains(l, MetricsSkippedMsg) || readMetrics(t, dir) == "" ||
		!strings.Contains(unsafe.String(), UnsafeAllowedMsg) {
		t.Errorf("--allow-unsafe-paths: not written\n%s\n%s", l, &unsafe)
	}
}

// The daemon's fill check writes the metrics with the fill it read, and
// warns about a failure once, not every 5 minutes.
func TestEmergencyCheckMetrics(t *testing.T) {
	cfg, dir := metricsCfg(t)
	f := zfstest.New(t)
	f.On(statusCmd, testdata(t, "zpool-status-scrub-paused.json"))
	c := &zfs.Client{R: f}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if code := emergencyCheck(context.Background(), log, c, cfg, time.Now().Add(time.Hour), func(string) {}); code != 0 {
		t.Fatalf("code %d\n%s", code, &logs)
	}
	sp, err := readSpecial(context.Background(), c, "tiertest-scrub")
	if err != nil || sp.Size == 0 {
		t.Fatalf("special %+v, err %v", sp, err)
	}
	got := readMetrics(t, dir)
	for _, want := range []string{
		"zfs_tierd_ssd_used_bytes{pool=\"tiertest-scrub\"} " + strconv.FormatUint(sp.Alloc, 10) + "\n",
		"zfs_tierd_ssd_data_limit_bytes{pool=\"tiertest-scrub\"} " + strconv.FormatUint(sp.DataLimit(), 10) + "\n",
		"zfs_tierd_emergency_runs_7d{pool=\"tiertest-scrub\"} 0\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}

	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	for range 3 {
		emergencyCheck(context.Background(), log, c, cfg, time.Now().Add(time.Hour), func(string) {})
	}
	if n := strings.Count(logs.String(), `level=WARN msg="metrics not written"`); n != 1 {
		t.Errorf("%d warnings:\n%s", n, &logs)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	emergencyCheck(context.Background(), log, c, cfg, time.Now().Add(time.Hour), func(string) {})
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	emergencyCheck(context.Background(), log, c, cfg, time.Now().Add(time.Hour), func(string) {})
	if n := strings.Count(logs.String(), `level=WARN msg="metrics not written"`); n != 1 {
		t.Errorf("after a success: %d warnings:\n%s", n, &logs)
	}

	// --allow-unsafe-paths: written without its warning every 5 minutes.
	os.Remove(filepath.Join(dir, metrics.FileName))
	var unsafe bytes.Buffer
	defer func() { allowUnsafePaths, unsafeLog = false, nil }()
	allowUnsafePaths, unsafeLog = true, slog.New(slog.NewTextHandler(&unsafe, nil))
	emergencyCheck(context.Background(), log, c, cfg, time.Now().Add(time.Hour), func(string) {})
	if readMetrics(t, dir) == "" || unsafe.Len() != 0 {
		t.Errorf("--allow-unsafe-paths: not written or warned:\n%s", &unsafe)
	}
}
