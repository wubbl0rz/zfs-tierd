package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/runlog"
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
		` to_ssd=$ZFS_TIERD_TO_SSD_FILES skipped=$ZFS_TIERD_SKIPPED_FILES warnings=$ZFS_TIERD_WARNINGS` +
		` errors=$ZFS_TIERD_ERRORS pools=$(echo $ZFS_TIERD_POOLS)` +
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

// One summary feeds the history and the after hook: the hook's STATUS
// is the result in runs.jsonl, for every result, and so are the counts.
func TestRunSumResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		moved  int
		cut    bool // a row stopped by the window's end
		signal bool
		errors int
		result string
		want   string
	}{
		{"ok", 0, 2, false, false, 0, runlog.ResultOK, "status=ok exit=0 moved=2 bytes=2048 to_ssd=3 skipped=1 warnings=1 errors=0"},
		{"partial", 1, 2, false, false, 1, runlog.ResultPartial, "status=partial exit=1 moved=2 bytes=2048 to_ssd=3 skipped=1 warnings=1 errors=1"},
		{"failed", 1, 0, false, false, 2, runlog.ResultFailed, "status=failed exit=1 moved=0 bytes=0 to_ssd=0 skipped=0 warnings=1 errors=2"},
		{"failed without an error line", 1, 0, false, false, 0, runlog.ResultFailed, "status=failed exit=1 moved=0 bytes=0 to_ssd=0 skipped=0 warnings=1 errors=1"},
		{"window end", 0, 2, true, false, 0, runlog.ResultStopped, "status=stopped exit=0 moved=2"},
		{"signal", 1, 0, false, true, 0, runlog.ResultStopped, "status=stopped exit=1 moved=0"},
	} {
		script, out := hookScript(t)
		cfg := hookCfg(t, script)
		var logs bytes.Buffer
		s, ctx, log := newRunSum(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), runlog.KindNight, "daemon")
		ctx, cancel := context.WithCancel(ctx)
		s.begin(ctx, cfg, nil)
		if tc.moved > 0 {
			summaryOf(ctx).add(dsRow{Status: "done", Files: tc.moved, Bytes: 2048, ToSSD: 3, Skipped: 1})
		}
		if tc.cut {
			summaryOf(ctx).add(dsRow{Status: "stopped"})
		}
		summaryOf(ctx).place("tiertest-scrub/data", 5, 7)
		log.Warn("careful")
		for range tc.errors {
			log.Error("boom")
		}
		if tc.signal {
			cancel()
		}
		s.end(ctx, tc.code)
		cancel()
		lines := hookLines(t, out)
		if len(lines) != 2 {
			t.Fatalf("%s: hook calls %q\n%s", tc.name, lines, &logs)
		}
		if want := "hook=before kind=night command=daemon status= exit= moved= bytes= to_ssd= skipped= warnings= errors=" +
			" pools=tiertest-scrub datasets=tiertest-scrub/data"; lines[0] != want {
			t.Errorf("%s: before got\n%s\nwant\n%s", tc.name, lines[0], want)
		}
		if !strings.HasPrefix(lines[1], "hook=after kind=night command=daemon "+tc.want) ||
			!strings.HasSuffix(lines[1], "pools=tiertest-scrub datasets=tiertest-scrub/data") {
			t.Errorf("%s: after got\n%s\nwant %s", tc.name, lines[1], tc.want)
		}
		runs, err := runlog.Load(cfg.StateDir)
		if err != nil || len(runs) != 1 {
			t.Fatalf("%s: runs %+v, err %v", tc.name, runs, err)
		}
		r := runs[0]
		got := fmt.Sprintf("status=%s exit=%d moved=%d bytes=%d to_ssd=%d skipped=%d warnings=%d errors=%d",
			r.Result, r.ExitCode, r.Files, r.Bytes, r.ToSSD, r.Skipped, r.Warnings, r.Errors)
		if r.Result != tc.result || !strings.Contains(lines[1], " "+got+" ") || r.Kind != runlog.KindNight ||
			r.Command != "daemon" || !slices.Equal(r.Pools, []string{"tiertest-scrub"}) || r.Ended.Before(r.Started) {
			t.Errorf("%s: history %+v\nhook %s", tc.name, r, lines[1])
		}
		if want := []runlog.Placed{{Dataset: "tiertest-scrub/data", SSD: 5, HDD: 7}}; !slices.Equal(r.Placed, want) {
			t.Errorf("%s: placed %+v, want %+v", tc.name, r.Placed, want)
		}
		// The same counts as the problems of the last run, with the messages.
		p, err := runlog.LoadProblems(cfg.StateDir)
		if err != nil || p == nil || p.Kind != runlog.KindNight || !p.Started.Equal(r.Started) || p.Warnings != r.Warnings ||
			p.Errors != r.Errors || len(p.List) == 0 || !p.List[0].Equal(runlog.Problem{Level: "warn", Message: "careful"}) {
			t.Errorf("%s: problems %+v, err %v", tc.name, p, err)
		}
	}
}

// Without datasets there is no run: no hook, no history; end without
// begin does nothing.
func TestRunSumOff(t *testing.T) {
	script, out := hookScript(t)
	cfg := hookCfg(t, script)
	cfg.Datasets = nil
	s, ctx, _ := newRunSum(context.Background(), slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), runlog.KindManual, "run-once")
	s.begin(ctx, cfg, nil)
	s.end(ctx, 1)
	if _, err := os.Stat(out); err == nil {
		t.Errorf("hook ran: %q", hookLines(t, out))
	}
	if runs, _ := runlog.Load(cfg.StateDir); len(runs) != 0 {
		t.Errorf("runs %+v", runs)
	}
	var none *runSum
	none.add(dsRow{Files: 1})
	none.markCut()
	none.end(ctx, 1)
	summaryOf(context.Background()).add(dsRow{Files: 1})
}

// Every mover run runs both hooks and goes into the history, also when
// it fails before it moves anything (here: the self-test), with the
// errors of the run counted.
func TestRunSumWired(t *testing.T) {
	passSelfTest(t)
	capsAccess = func() error { return &scan.CapsError{Cause: "CAP_DAC_OVERRIDE is missing"} }
	for name, tc := range map[string]struct {
		fn   func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int
		kind string
		run  string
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
		}, "kind=manual command=run-once", "manual run-once tiertest-scrub failed"},
		"daemonRun": {func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int {
			return daemonRun(context.Background(), log, &zfs.Client{R: f}, cfg, "", time.Now(), func(string) {})
		}, "kind=night command=daemon", "night daemon tiertest-scrub failed"},
		"emergencyRuns": {func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) int {
			return emergencyRuns(context.Background(), log, nil, &zfs.Client{R: f}, cfg, []string{"tiertest-scrub"}, nil, nil,
				time.Now().Add(time.Hour), func(string) {}, "run-once")
		}, "kind=emergency command=run-once", "emergency run-once tiertest-scrub failed"},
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
		runs, err := runlog.Load(cfg.StateDir)
		var got []string
		for _, r := range runs {
			got = append(got, r.Kind+" "+r.Command+" "+strings.Join(r.Pools, ",")+" "+r.Result)
			if r.Errors != 1 || r.ExitCode != 1 || r.Ended.Before(r.Started) {
				t.Errorf("%s: run %+v", name, r)
			}
		}
		if err != nil || !slices.Equal(got, []string{tc.run}) {
			t.Errorf("%s: runs %q, err %v\n%s", name, got, err, &logs)
		}
		if p, err := runlog.LoadProblems(cfg.StateDir); err != nil || p == nil || p.Errors != 1 || len(p.List) == 0 {
			t.Errorf("%s: problems %+v, err %v", name, p, err)
		}
	}
}

// run-once without --now outside the schedule, with nothing to correct,
// does nothing: it is no run. No hooks, no history entry, and the
// problems of the last real run stay for status.
func TestRunOnceIdleNoRun(t *testing.T) {
	passSelfTest(t)
	f := markerFake(t, "", "zpool-status-scrub-paused.json")
	f.On(zfstest.WindowsCmd, "")
	f.On("zpool status -j --json-int", testdata(t, "zpool-status-scrub-paused.json"))
	script, out := hookScript(t)
	cfg := hookCfg(t, script)
	night := runlog.Problems{Kind: runlog.KindNight, Started: time.Now().Add(-10 * time.Hour), Errors: 1,
		List: []runlog.Problem{{Level: "error", Message: "tiertest-scrub: cannot read"}}}
	if err := runlog.SaveProblems(cfg.StateDir, night); err != nil {
		t.Fatal(err)
	}
	// A schedule that does not hold now.
	from := time.Now().Add(2 * time.Hour)
	sched := from.Format("15:04") + "-" + from.Add(time.Hour).Format("15:04")
	p := filepath.Join(t.TempDir(), "config.yaml")
	data := "schedule: \"" + sched + "\"\nhooks:\n  before: " + script + "\n  after: " + script +
		"\ndatasets:\n  - name: tiertest-scrub/data\n"
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	code := cmdRunOnce(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), nil, &zfs.Client{R: f}, p,
		cfg.StateDir, filepath.Join(t.TempDir(), "lock"), false, nil)
	if code != 0 || !strings.Contains(logs.String(), "outside the schedule "+sched+": nothing to do") {
		t.Errorf("code %d\n%s", code, &logs)
	}
	if _, err := os.Stat(out); err == nil {
		t.Errorf("hooks ran: %q", hookLines(t, out))
	}
	if runs, err := runlog.Load(cfg.StateDir); err != nil || len(runs) != 0 {
		t.Errorf("history %+v, err %v", runs, err)
	}
	if got, err := runlog.LoadProblems(cfg.StateDir); err != nil || got == nil || got.Kind != runlog.KindNight || got.Errors != 1 {
		t.Errorf("problems %+v, err %v", got, err)
	}
}

// A run-once is idle only without --now, outside the schedule and with
// no unfinished night and no member waiting for its correction.
func TestRunSumIdle(t *testing.T) {
	cfg := hookCfg(t, "/bin/true") // 02:00-06:00
	day := time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local)
	s := &runSum{inSchedule: true}
	if !s.idle(cfg, day) {
		t.Error("outside the schedule: not idle")
	}
	if s.idle(cfg, day.Add(-9*time.Hour)) {
		t.Error("inside the schedule: idle")
	}
	if (&runSum{}).idle(cfg, day) || (*runSum)(nil).idle(cfg, day) {
		t.Error("--now: idle")
	}
	if _, err := (night.AwayStore{Dir: cfg.StateDir}).Mark([]night.Away{{Pool: "tiertest-scrub", Dataset: "tiertest-scrub/data/m", GUID: 7}}); err != nil {
		t.Fatal(err)
	}
	if s.idle(cfg, day) {
		t.Error("member waiting for its correction: idle")
	}
	cfg.StateDir = t.TempDir()
	if _, err := (night.Store{Dir: cfg.StateDir}).Begin("tiertest-scrub", 1, 2, day, "tiertest-scrub/data", 3); err != nil {
		t.Fatal(err)
	}
	if s.idle(cfg, day) {
		t.Error("unfinished night: idle")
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
	s, ctx, _ := newRunSum(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), runlog.KindManual, "run-once")
	s.begin(ctx, cfg, nil)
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

// The plan's numbers with what the run moved, never below zero.
func TestPlacedAfter(t *testing.T) {
	for _, c := range []struct{ ssd, hdd, moved, back, wantSSD, wantHDD uint64 }{
		{100, 800, 0, 0, 100, 800},
		{100, 800, 95, 0, 5, 895},
		{100, 800, 0, 20, 120, 780},
		{100, 800, 150, 2000, 900, 0},
	} {
		if s, h := placedAfter(c.ssd, c.hdd, c.moved, c.back); s != c.wantSSD || h != c.wantHDD {
			t.Errorf("%+v: got %d %d", c, s, h)
		}
	}
}

// A dry run records its problems, a failed one at least one error, apart
// from those of the real runs: status shows them only while no real run
// recorded any. A config without datasets records nothing.
func TestRecordDryRun(t *testing.T) {
	cfg := hookCfg(t, "/bin/true")
	log, done := recordDryRun(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), cfg)
	log.Warn("dataset skipped", "dataset", "tiertest-scrub/data")
	done(1)
	p, err := runlog.LoadProblems(cfg.StateDir)
	want := []runlog.Problem{{Level: "warn", Message: "tiertest-scrub/data: dataset skipped"}}
	if err != nil || p == nil || p.Kind != runlog.KindDryRun || p.Warnings != 1 || p.Errors != 1 || !slices.EqualFunc(p.List, want, runlog.Problem.Equal) {
		t.Errorf("problems %+v, err %v", p, err)
	}
	// The night's error stays when a dry run follows.
	night := runlog.Problems{Kind: runlog.KindNight, Started: time.Now().Add(-time.Hour), Errors: 1,
		List: []runlog.Problem{{Level: "error", Message: "tank: cannot read"}}}
	if err := runlog.SaveProblems(cfg.StateDir, night); err != nil {
		t.Fatal(err)
	}
	log, done = recordDryRun(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), cfg)
	log.Info("all fine")
	done(0)
	if p, err := runlog.LoadProblems(cfg.StateDir); err != nil || p == nil || p.Kind != runlog.KindNight || p.Errors != 1 {
		t.Errorf("after the night: problems %+v, err %v", p, err)
	}
	cfg.Datasets = nil
	cfg.StateDir = t.TempDir()
	log, done = recordDryRun(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), cfg)
	log.Warn("no datasets")
	done(0)
	if p, err := runlog.LoadProblems(cfg.StateDir); p != nil || err != nil {
		t.Errorf("off: problems %+v, err %v", p, err)
	}
}
