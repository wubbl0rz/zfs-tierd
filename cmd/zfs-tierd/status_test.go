package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

const gib = 1 << 30

// statusCfg is a config with two datasets on tank (one disabled) and a
// state directory.
func statusCfg(t *testing.T) *config.Config {
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/data\n  - name: tank/old\n    enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir()
	return cfg
}

// fakeSources: tank's SSD 100 GiB with 30 GiB used (no reserve), no
// systemd, no locks held, no windows or markers.
func fakeSources() statusSources {
	return statusSources{
		special: func(context.Context, string) (mover.Special, error) {
			return mover.Special{Size: 100 * gib, Alloc: 30 * gib}, nil
		},
		windows:  func(context.Context) ([]zfs.OpenWindow, error) { return nil, nil },
		markers:  func(context.Context, string) ([]zfs.Marked, error) { return nil, nil },
		systemd:  func(context.Context) (map[string]string, error) { return nil, errors.New("no systemd") },
		holder:   func(string) (int, bool) { return 0, false },
		lockPath: "/run/zfs-tierd.lock",
	}
}

func runStatus(t *testing.T, cfg *config.Config, src statusSources, days int, now time.Time) (string, int) {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	code := statusWith(context.Background(), log, ui.New(&buf, &buf, false, false, false), cfg, src, days, now)
	return buf.String(), code
}

// A fresh installation: the fill, no forecast yet, and one line that no
// run is recorded.
func TestStatusFresh(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	got, code := runStatus(t, statusCfg(t), fakeSources(), 0, now)
	want := `POOL  SSD FILL          WRITES/DAY  ROOM  FULL IN  EMERGENCY RUNS (7D)
tank  30% of 100.0 GiB           -     -        -  none

last run:  no run recorded yet
daemon:    not running
schedule:  02:00-06:00, next window 2026-12-16 02:00
datasets:  2 (1 disabled)
`
	if code != 0 || got != want {
		t.Errorf("code %d, got:\n%s\nwant:\n%s", code, got, want)
	}
}

// After a few nights: the forecast from the fill samples, the emergency
// runs, the last run and with --days one row per run.
func TestStatusRuns(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	day := 24 * time.Hour
	err := emergency.Update(emergency.Path(cfg.StateDir), now, func(s *emergency.State) {
		// After the nights 40, 45, 50 GiB of 100; 10 GiB written by day.
		for i, a := range []uint64{40, 45, 50} {
			night := now.Add(time.Duration(i-3) * day)
			s.AddSample("tank", emergency.Sample{Time: night.Add(-time.Minute), When: emergency.SampleBefore, Alloc: (a + 10) * gib, Limit: 100 * gib})
			s.AddSample("tank", emergency.Sample{Time: night, When: emergency.SampleAfter, Alloc: a * gib, Limit: 100 * gib})
		}
		s.Runs = append(s.Runs, emergency.Run{Pool: "tank", Started: now.Add(-2 * time.Hour), Outcome: emergency.OutcomeDone})
		s.Runs = append(s.Runs, emergency.Run{Pool: "tank", Started: now.Add(-10 * day), Outcome: emergency.OutcomeDone})
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []runlog.Run{
		{Kind: runlog.KindNight, Started: now.Add(-9 * day), Ended: now.Add(-9 * day).Add(time.Hour), Result: runlog.ResultOK, Files: 1},
		{Kind: runlog.KindNight, Started: now.Add(-34 * time.Hour), Ended: now.Add(-33 * time.Hour), Result: runlog.ResultStopped, Files: 12, Bytes: 3 * gib, Skipped: 2},
		{Kind: runlog.KindEmergency, Pool: "tank", Started: now.Add(-2 * time.Hour), Ended: now.Add(-2*time.Hour + 90*time.Second),
			Result: runlog.ResultPartial, Files: 1234, Bytes: 40 * gib, Skipped: 12, Errors: 1},
	} {
		if err := runlog.Append(cfg.StateDir, r, now); err != nil {
			t.Fatal(err)
		}
	}
	src := fakeSources()
	src.systemd = func(context.Context) (map[string]string, error) {
		return parseShow([]byte("LoadState=loaded\nActiveState=active\nStatusText=idle, next run 02:00\n")), nil
	}
	src.windows = func(context.Context) ([]zfs.OpenWindow, error) { return []zfs.OpenWindow{{Dataset: "tank/data"}}, nil }
	src.markers = func(context.Context, string) ([]zfs.Marked, error) {
		return []zfs.Marked{{Dataset: "tank/data/child"}}, nil
	}
	got, code := runStatus(t, cfg, src, 7, now)
	want := `POOL  SSD FILL          WRITES/DAY      ROOM   FULL IN  EMERGENCY RUNS (7D)
tank  30% of 100.0 GiB    15.0 GiB  3.3 days  ~10 days  1, last 2026-12-15 10:00 done

last run:           emergency tank, 2026-12-15 10:00, 1m30s: partial, moved 1234 files (40.0 GiB), 12 skipped, 1 error
daemon:             active: idle, next run 02:00
schedule:           02:00-06:00, next window 2026-12-16 02:00
datasets:           2 (1 disabled)
open window:        tank/data: zfs-tierd recover
correction marker:  tank/data/child

STARTED           KIND            FILES     MOVED  SKIPPED  ERRORS  RESULT
2026-12-14 02:00  night              12   3.0 GiB        2       -  stopped
2026-12-15 10:00  emergency tank   1234  40.0 GiB       12       1  partial
`
	if code != 0 || got != want {
		t.Errorf("code %d, got:\n%s\nwant:\n%s", code, got, want)
	}
}

// Log mode: records instead of the screen.
func TestStatusLog(t *testing.T) {
	now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	r := runlog.Run{Kind: runlog.KindNight, Started: now.Add(-time.Hour), Ended: now.Add(-time.Minute), Result: runlog.ResultOK, Files: 2, Bytes: 2048}
	if err := runlog.Append(cfg.StateDir, r, now); err != nil {
		t.Fatal(err)
	}
	src := fakeSources()
	src.holder = func(p string) (int, bool) { return 42, p == src.lockPath }
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if code := statusWith(context.Background(), log, nil, cfg, src, 1, now); code != 0 {
		t.Errorf("code %d", code)
	}
	for _, want := range []string{
		`level=INFO msg="SSD fill" pool=tank fill="30% of 100.0 GiB" emergency_runs=0 emergency_days=1`,
		`level=INFO msg="last run" kind=night started="2026-12-15 02:00:00+00:00" duration=59m0s result=ok moved_files=2 moved="2.0 KiB" skipped=0 errors=0`,
		`level=INFO msg=daemon daemon="not running" schedule=02:00-06:00 datasets=2 disabled=1 window_end="2026-12-15 06:00+00:00" run_pid=42`,
		`level=INFO msg=run kind=night`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, &buf)
		}
	}
}

// A state file that cannot be read: what can be read is shown, exit 1.
func TestStatusUnreadableState(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	if err := os.Mkdir(runlog.Path(cfg.StateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	got, code := runStatus(t, cfg, fakeSources(), 0, now)
	if code != 1 || !strings.Contains(got, "level=ERROR msg=\"cannot read the state\"") || !strings.Contains(got, "30% of 100.0 GiB") {
		t.Errorf("code %d:\n%s", code, got)
	}
}

// An unsafe state directory is refused before anything is read.
func TestStatusUnsafeStateDir(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0o755); err != nil {
		t.Fatal(err)
	}
	os.Chmod(state, 0o777)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	code := runCommand(context.Background(), log, nil, opts{cmd: findCommand("status"), config: p, stateDir: state})
	if code != 1 || !strings.Contains(logs.String(), "state directory "+state+" is writable by others") {
		t.Errorf("code %d:\n%s", code, &logs)
	}
}

// --days needs a positive number.
func TestStatusDaysFlag(t *testing.T) {
	o, code, done, _, _ := parse("status", "--days", "7")
	if done || code != 0 || o.days != 7 {
		t.Errorf("--days 7: done %v code %d days %d", done, code, o.days)
	}
	for _, bad := range []string{"0", "-1", "x"} {
		if _, code, done, _, _ := parse("status", "--days", bad); !done || code != 2 {
			t.Errorf("--days %s: done %v code %d", bad, done, code)
		}
	}
}

// Every run of the daemon goes into the history, also one that fails
// before it moves anything.
func TestRunHistoryRecorded(t *testing.T) {
	passSelfTest(t)
	capsAccess = func() error { return &scan.CapsError{Cause: "CAP_DAC_OVERRIDE is missing"} }
	f := markerFake(t, "", "zpool-status-scrub-paused.json")
	f.On(zfstest.WindowsCmd, "")
	cfg := markerCfg(t)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if daemonRun(context.Background(), log, &zfs.Client{R: f}, cfg, time.Now(), func(string) {}) == 0 {
		t.Fatal("daemonRun without caps succeeded")
	}
	emergencyRuns(context.Background(), log, nil, &zfs.Client{R: f}, cfg, []string{"tiertest-scrub"}, nil, nil, time.Now().Add(time.Hour), func(string) {}, "daemon")
	runs, err := runlog.Load(cfg.StateDir)
	kinds := []string{}
	for _, r := range runs {
		kinds = append(kinds, r.Kind+" "+r.Pool+" "+r.Result)
		if r.Errors != 1 || r.Ended.Before(r.Started) {
			t.Errorf("run %+v", r)
		}
	}
	if err != nil || !slices.Equal(kinds, []string{"night  failed", "emergency tiertest-scrub failed"}) {
		t.Errorf("runs %q, err %v\n%s", kinds, err, &logs)
	}
}

// The summary of a run: stopped by the window or a signal, errors from
// the exit code.
func TestRunRecFinish(t *testing.T) {
	start := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)
	rr := newRunRec(runlog.KindManual, "", "", start)
	rr.add(dsRow{Files: 3, Bytes: 10, Skipped: 1, Status: "done"})
	if r := rr.finish(context.Background(), 0, start.Add(time.Minute)); r.Result != runlog.ResultOK || r.Files != 3 || r.Skipped != 1 {
		t.Errorf("ok run: %+v", r)
	}
	rr.add(dsRow{Status: "stopped"})
	if r := rr.finish(context.Background(), 0, start); r.Result != runlog.ResultStopped {
		t.Errorf("stopped row: %+v", r)
	}
	rr = newRunRec(runlog.KindManual, "", "", start)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r := rr.finish(ctx, 0, start); r.Result != runlog.ResultStopped {
		t.Errorf("signal: %+v", r)
	}
	if r := rr.finish(context.Background(), 1, start); r.Result != runlog.ResultFailed || r.Errors != 1 {
		t.Errorf("exit 1: %+v", r)
	}
	var nilRec *runRec
	nilRec.add(dsRow{Files: 1})
	nilRec.markStopped()
}
