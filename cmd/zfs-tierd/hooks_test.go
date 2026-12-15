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
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// hookScript writes a hook that appends its variables to the file it
// returns, one line per call.
func hookScript(t *testing.T) (script, out string) {
	t.Helper()
	dir := t.TempDir()
	script, out = filepath.Join(dir, "hook.sh"), filepath.Join(dir, "out")
	body := `#!/bin/sh
echo "hook=$ZFS_TIERD_HOOK kind=$ZFS_TIERD_KIND command=$ZFS_TIERD_COMMAND status=$ZFS_TIERD_STATUS` +
		` exit=$ZFS_TIERD_EXIT_CODE moved=$ZFS_TIERD_MOVED_FILES bytes=$ZFS_TIERD_MOVED_BYTES` +
		` skipped=$ZFS_TIERD_SKIPPED_FILES errors=$ZFS_TIERD_ERRORS pools=$(echo $ZFS_TIERD_POOLS)` +
		` datasets=$(echo $ZFS_TIERD_DATASETS | tr ' ' ,)" >> ` + out + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, out
}

func hookLines(t *testing.T, out string) []string {
	t.Helper()
	b, err := os.ReadFile(out)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func hookCfg(t *testing.T, script string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\nhooks:\n  before: " + script + "\n  after: " + script +
		"\n  timeout: 10s\ndatasets:\n  - name: tiertest-scrub/data\n  - name: tiertest-scrub/off\n    enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir()
	return cfg
}

// The after hook reports the run's result: ok, partial (a failure after
// something moved), failed, stopped (also runs when the run was stopped).
func TestRunHooksStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		moved  int
		stop   bool
		errors int
		want   string
	}{
		{"ok", 0, 2, false, 0, "status=ok exit=0 moved=2 bytes=2048 skipped=1 errors=0"},
		{"partial", 1, 2, false, 1, "status=partial exit=1 moved=2"},
		{"failed", 1, 0, false, 2, "status=failed exit=1 moved=0 bytes=0 skipped=0 errors=2"},
		{"stopped", 0, 0, true, 0, "status=stopped exit=0"},
	} {
		script, out := hookScript(t)
		cfg := hookCfg(t, script)
		var logs bytes.Buffer
		h, log := newRunHooks(slog.New(slog.NewTextHandler(&logs, nil)), kindNight, "daemon")
		ctx, cancel := context.WithCancel(context.Background())
		ctx = h.with(ctx)
		h.before(ctx, cfg, nil)
		if tc.moved > 0 {
			addStats(ctx, dsRow{Files: tc.moved, Bytes: 2048, Skipped: 1})
		}
		for range tc.errors {
			log.Error("boom")
		}
		if tc.stop {
			cancel()
		}
		h.after(ctx, tc.code)
		cancel()
		lines := hookLines(t, out)
		if len(lines) != 2 {
			t.Fatalf("%s: hook calls %q\n%s", tc.name, lines, &logs)
		}
		if want := "hook=before kind=night command=daemon status= exit= moved= bytes= skipped= errors= pools=tiertest-scrub datasets=tiertest-scrub/data"; lines[0] != want {
			t.Errorf("%s: before got\n%s\nwant\n%s", tc.name, lines[0], want)
		}
		if !strings.HasPrefix(lines[1], "hook=after kind=night command=daemon "+tc.want) ||
			!strings.HasSuffix(lines[1], "pools=tiertest-scrub datasets=tiertest-scrub/data") {
			t.Errorf("%s: after got\n%s\nwant %s", tc.name, lines[1], tc.want)
		}
	}
}

// Without datasets nothing runs, no hook either; after without before
// does nothing.
func TestRunHooksOff(t *testing.T) {
	script, out := hookScript(t)
	cfg := hookCfg(t, script)
	cfg.Datasets = nil
	h, _ := newRunHooks(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), kindManual, "run-once")
	h.before(context.Background(), cfg, nil)
	h.after(context.Background(), 1)
	if _, err := os.Stat(out); err == nil {
		t.Errorf("hook ran: %q", hookLines(t, out))
	}
}

// Every mover run runs both hooks, the after hook also when the run
// fails before it moves anything (here: the self-test), with the errors
// of the run counted.
func TestRunHooksWired(t *testing.T) {
	passSelfTest(t)
	capsAccess = func() error { return &scan.CapsError{Cause: "CAP_DAC_OVERRIDE is missing"} }
	for name, tc := range map[string]struct {
		fn   func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int
		kind string
	}{
		"run-once": {func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int {
			p := filepath.Join(t.TempDir(), "config.yaml")
			data := "schedule: \"02:00-06:00\"\nhooks:\n  before: " + cfg.Hooks.Before + "\n  after: " + cfg.Hooks.After +
				"\ndatasets:\n  - name: tiertest-scrub/data\n"
			if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			lock := filepath.Join(t.TempDir(), "lock")
			return cmdRunOnce(context.Background(), log, nil, &zfs.Client{R: f}, p, cfg.StateDir, lock, true, nil)
		}, "kind=manual command=run-once"},
		"daemonRun": {func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int {
			return daemonRun(context.Background(), log, &zfs.Client{R: f}, cfg, time.Now(), func(string) {})
		}, "kind=night command=daemon"},
		"emergencyRuns": {func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int {
			return emergencyRuns(context.Background(), log, nil, &zfs.Client{R: f}, cfg, []string{"tiertest-scrub"}, nil, nil,
				time.Now().Add(time.Hour), func(string) {}, "run-once")
		}, "kind=emergency command=run-once"},
	} {
		f := markerFake(t, "", "zpool-status-scrub-paused.json")
		f.On(zfstest.WindowsCmd, "")
		f.On("zpool status -j --json-int", testdata(t, "zpool-status-scrub-paused.json"))
		script, out := hookScript(t)
		cfg := hookCfg(t, script)
		var logs bytes.Buffer
		code := tc.fn(f, cfg, slog.New(slog.NewTextHandler(&logs, nil)))
		lines := hookLines(t, out)
		if code != 1 || len(lines) != 2 || !strings.HasPrefix(lines[0], "hook=before "+tc.kind+" status=") ||
			!strings.HasPrefix(lines[1], "hook=after "+tc.kind+" status=failed exit=1 moved=0") ||
			!strings.Contains(lines[1], "errors=1 ") {
			t.Errorf("%s: code %d, hook calls:\n%s\nlog:\n%s", name, code, strings.Join(lines, "\n"), &logs)
		}
	}
}

// check warns about a hook that would be skipped: not executable, or
// changeable by others (unless --allow-unsafe-paths).
func TestHookFindings(t *testing.T) {
	script, _ := hookScript(t)
	cfg := hookCfg(t, script)
	if fs := hookFindings(cfg); len(fs) != 0 {
		t.Fatalf("findings for a good hook: %+v", fs)
	}
	if err := os.Chmod(script, 0o644); err != nil {
		t.Fatal(err)
	}
	fs := hookFindings(cfg)
	if len(fs) != 2 || fs[0].Msg != "before hook skipped" || fs[1].Msg != "after hook skipped" ||
		fs[0].Level != slog.LevelWarn || len(fs[0].Fix) != 1 || fs[0].Fix[0] != "chmod 755 "+script {
		t.Fatalf("findings %+v", fs)
	}
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(script)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	fs = hookFindings(cfg)
	if len(fs) != 2 || !strings.Contains(fs[0].Text(), "writable by others") {
		t.Fatalf("unsafe dir: findings %+v", fs)
	}
	// The runs refuse it as well.
	var logs bytes.Buffer
	h, _ := newRunHooks(slog.New(slog.NewTextHandler(&logs, nil)), kindManual, "run-once")
	h.before(context.Background(), cfg, nil)
	if !strings.Contains(logs.String(), `level=WARN msg="before hook skipped"`) {
		t.Errorf("run log:\n%s", &logs)
	}
	defer func() { allowUnsafePaths, unsafeLog = false, nil }()
	allowUnsafePaths, unsafeLog = true, slog.New(slog.NewTextHandler(&logs, nil))
	if fs := hookFindings(cfg); len(fs) != 0 {
		t.Errorf("--allow-unsafe-paths: findings %+v", fs)
	}
	if !strings.Contains(logs.String(), UnsafeAllowedMsg) {
		t.Errorf("no warning:\n%s", &logs)
	}
}
