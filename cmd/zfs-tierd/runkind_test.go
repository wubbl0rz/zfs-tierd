package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// runKindFake answers what every run does before it plans: recover,
// corrections, the hooks. `zfs version` fails, so each run stops in
// newRunner with an error line.
func runKindFake(t *testing.T) *zfstest.Fake {
	t.Helper()
	f := markerFake(t, "", "zpool-status-scrub-paused.json")
	f.On(zfstest.WindowsCmd, "")
	f.On("zpool status -j --json-int", testdata(t, "zpool-status-scrub-paused.json"))
	f.On(zfstest.ReceivedCmd, "")
	f.Fail("zfs version", "zfs: broken")
	return f
}

// runKindConfig writes the config of hookCfg to a file for the commands
// that read it.
func runKindConfig(t *testing.T, cfg *config.Config) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	data := "schedule: \"02:00-06:00\"\nhooks:\n  before: " + cfg.Hooks.Before + "\n  after: " + cfg.Hooks.After +
		"\ndatasets:\n  - name: tiertest-scrub/data\n"
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Every line of a run carries run=KIND, the hooks' lines and errors too,
// with the kinds of runs.jsonl; an emergency run has one start line.
func TestRunKindLines(t *testing.T) {
	passSelfTest(t)
	oldMount := moveMountInfo
	t.Cleanup(func() { moveMountInfo = oldMount })
	moveMountInfo = ""
	for _, tc := range []struct {
		name, kind string
		fn         func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int
		starts     int // "run started" lines
	}{
		{"daemon", runlog.KindNight, func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int {
			return daemonRun(context.Background(), log, &zfs.Client{R: f}, cfg, "", time.Now().Add(time.Hour), func(string) {})
		}, 1},
		{"daemon correction", runlog.KindNight, func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int {
			if _, err := (night.Store{Dir: cfg.StateDir}).Begin("elsewhere", 1, 10, time.Unix(1765000000, 0), "elsewhere/x", 6); err != nil {
				t.Fatal(err)
			}
			return daemonCorrect(context.Background(), log, &zfs.Client{R: f}, cfg)
		}, 0},
		{"daemon emergency", runlog.KindEmergency, func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int {
			return emergencyRuns(context.Background(), log, nil, &zfs.Client{R: f}, cfg, []string{"tiertest-scrub"},
				map[string]mover.Special{"tiertest-scrub": {Size: 100 << 30, Alloc: 90 << 30}}, nil,
				time.Now().Add(time.Hour), func(string) {}, "daemon")
		}, 0},
		{"run-once", runlog.KindManual, func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int {
			return cmdRunOnce(context.Background(), log, nil, &zfs.Client{R: f}, runKindConfig(t, cfg), cfg.StateDir,
				filepath.Join(t.TempDir(), "lock"), true, nil)
		}, 1},
		{"run-once --dry-run", runlog.KindDryRun, func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int {
			return dryRun(context.Background(), log, nil, &zfs.Client{R: f}, cfg, opts{lock: filepath.Join(t.TempDir(), "lock")})
		}, 0},
		{"move", runlog.KindMove, func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int {
			return cmdMove(context.Background(), log, nil, &zfs.Client{R: f}, runKindConfig(t, cfg), cfg.StateDir,
				filepath.Join(t.TempDir(), "lock"), moveArgs{to: mover.ToHDD, dataset: "tiertest-scrub/data", yes: true})
		}, 1},
		{"move --dry-run", runlog.KindDryRun, func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int {
			return cmdMove(context.Background(), log, nil, &zfs.Client{R: f}, runKindConfig(t, cfg), cfg.StateDir,
				filepath.Join(t.TempDir(), "lock"), moveArgs{to: mover.ToHDD, dataset: "tiertest-scrub/data", dryRun: true})
		}, 0},
	} {
		script, _ := hookScript(t)
		cfg := hookCfg(t, script)
		var logs bytes.Buffer
		tc.fn(runKindFake(t), cfg, slog.New(slog.NewTextHandler(&logs, nil)))
		lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
		if len(lines) == 0 || lines[0] == "" {
			t.Errorf("%s: too few lines:\n%s", tc.name, &logs)
		}
		for _, l := range lines {
			if strings.Count(l, " run=") != 1 || !strings.Contains(l, " run="+tc.kind+" ") && !strings.HasSuffix(l, " run="+tc.kind) {
				t.Errorf("%s: line without run=%s: %s", tc.name, tc.kind, l)
			}
		}
		if n := strings.Count(logs.String(), `msg="run started"`); n != tc.starts {
			t.Errorf("%s: %d \"run started\" lines, want %d:\n%s", tc.name, n, tc.starts, &logs)
		}
		if tc.kind == runlog.KindEmergency {
			if n := strings.Count(logs.String(), `msg="emergency run started: `); n != 1 {
				t.Errorf("%s: %d \"emergency run started\" lines, want 1:\n%s", tc.name, n, &logs)
			}
		}
	}
}

// Lines outside a run carry no run=: a run refused for the lock, recover.
func TestRunKindNotOutside(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "lock")
	l, err := lock.TryLock(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Unlock()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("datasets:\n  - name: tank/vm\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := zfstest.New(t)
	f.On(allStatusCmd, statusJSON(map[string]string{"tank": "ONLINE"}))
	f.OnWindows("")
	f.OnReceived("")
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	cmdRunOnce(context.Background(), log, nil, &zfs.Client{R: f}, cfgPath, dir, lockPath, true, nil)
	cmdRunOnceEmergency(context.Background(), log, nil, &zfs.Client{R: f}, cfgPath, dir, lockPath, nil)
	l.Unlock()
	log.Warn("between runs")
	cmdRecover(context.Background(), log, nil, &zfs.Client{R: f}, cfgPath, "", lockPath, false)
	if n := strings.Count(logs.String(), "another zfs-tierd run is in progress"); n != 2 || strings.Contains(logs.String(), "run=") {
		t.Errorf("lines outside a run:\n%s", &logs)
	}
}
