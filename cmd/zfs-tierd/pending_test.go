package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/metrics"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// markerFake answers the marker listing of pool tiertest-scrub with
// markers, the tree of tiertest-scrub/data (members data/forged and
// data/rc) and the pool health from file.
func markerFake(t *testing.T, markers, health string) *zfstest.Fake {
	f := zfstest.New(t)
	f.OnMarkers("tiertest-scrub", markers)
	f.On("zpool get -Hp -o value guid tiertest-scrub", "4242\n")
	f.On(treeCmd+"tiertest-scrub/data", zfstest.GetJSON(treeProps("tiertest-scrub/data", "filesystem", "local")+
		treeProps("tiertest-scrub/data/forged", "filesystem", "inherited from tiertest-scrub/data")+
		treeProps("tiertest-scrub/data/rc", "filesystem", "inherited from tiertest-scrub/data")))
	f.On(statusCmd, testdata(t, health))
	f.On("zfs inherit "+zfs.PropPending+" tiertest-scrub/data/rc", "")
	return f
}

func markerCfg(t *testing.T) *config.Config {
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tiertest-scrub/data\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir()
	return cfg
}

// A marker property zfs-tierd did not record (here a valid value of this
// pool that would cover every file since 1970) is not trusted: a warning
// with the command that removes it, nothing planned or corrected (the
// fake fails the test on any other command), the property kept. Markers
// of another pool are removed only inside the configured trees and only
// after the pool passed its health gate.
func TestCorrectMarkedTrust(t *testing.T) {
	markers := "tiertest-scrub/data/forged\t4242,1,1\tlocal\n" +
		"tiertest-scrub/data/rc\t4242,10,1765000000\treceived\n" +
		"tiertest-scrub/backup\t77,10,1765000000\treceived\n"
	for _, tc := range []struct {
		health  string
		cleared bool
	}{
		{"zpool-status-scrub-paused.json", true},
		{"zpool-status-degraded.json", false},
	} {
		f := markerFake(t, markers, tc.health)
		cfg := markerCfg(t)
		var logs bytes.Buffer
		log := slog.New(slog.NewTextHandler(&logs, nil))
		g := newGuard(log, &zfs.Client{R: f}, cfg, true)
		correctMarked(context.Background(), log, nil, &zfs.Client{R: f}, cfg, g)
		s := logs.String()
		if !strings.Contains(s, `level=WARN msg="`+mover.MarkerUnrecordedMsg+`" dataset=tiertest-scrub/data/forged`) ||
			!strings.Contains(s, "fix=\"zfs inherit "+zfs.PropPending+" tiertest-scrub/data/forged\"") {
			t.Errorf("%s: no warning about the forged marker:\n%s", tc.health, s)
		}
		var inherits []string
		for _, c := range f.Calls {
			if strings.HasPrefix(c, "zfs inherit") || strings.HasPrefix(c, "zfs set") {
				inherits = append(inherits, c)
			}
		}
		want := []string(nil)
		if tc.cleared {
			want = []string{"zfs inherit " + zfs.PropPending + " tiertest-scrub/data/rc"}
		}
		if !slices.Equal(inherits, want) {
			t.Errorf("%s: property writes %q, want %q", tc.health, inherits, want)
		}
		if !strings.Contains(s, mover.MarkerForeignOutMsg) {
			t.Errorf("%s: backup marker not reported:\n%s", tc.health, s)
		}
	}
}

// Records of a filesystem that no longer exists are dropped; those of a
// pool not in the config too, once every configured pool was read.
func TestCorrectMarkedDropsRecords(t *testing.T) {
	f := markerFake(t, "", "zpool-status-scrub-paused.json")
	f.OnGUIDs("tiertest-scrub", "tiertest-scrub/data\t11\n")
	cfg := markerCfg(t)
	store := night.AwayStore{Dir: cfg.StateDir}
	t0 := time.Unix(1765000000, 0)
	if _, err := store.Mark([]night.Away{
		{Pool: "tiertest-scrub", PoolGUID: 4242, Dataset: "tiertest-scrub/data/gone", GUID: 5, Txg: 10, Started: t0},
		{Pool: "elsewhere", PoolGUID: 1, Dataset: "elsewhere/x", GUID: 6, Txg: 10, Started: t0},
	}); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	g := newGuard(log, &zfs.Client{R: f}, cfg, true)
	correctMarked(context.Background(), log, nil, &zfs.Client{R: f}, cfg, g)
	if as, err := store.Load(); err != nil || len(as) != 0 {
		t.Errorf("records %+v %v\n%s", as, err, &logs)
	}
	if s := logs.String(); !strings.Contains(s, mover.MarkerGoneMsg) || !strings.Contains(s, "level=WARN msg=\"correction record of a pool not in the config") {
		t.Errorf("log:\n%s", s)
	}
}

// The emergency run corrects the members back since a night before it
// moves anything, like run-once and the daemon.
func TestEmergencyCorrectsMarkersFirst(t *testing.T) {
	passSelfTest(t)
	f := markerFake(t, "", "zpool-status-scrub-paused.json")
	f.On(zfstest.WindowsCmd, "")
	cfg := markerCfg(t)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	emergencyRuns(context.Background(), log, nil, &zfs.Client{R: f}, cfg, nil, nil, nil, time.Now().Add(time.Hour), func(string) {}, "daemon")
	if !slices.Contains(f.Calls, zfs.MarkersCmd+"tiertest-scrub") {
		t.Errorf("markers not handled: %q\n%s", f.Calls, &logs)
	}
}

// passSelfTest lets the self-tests pass for the test (they need root).
func passSelfTest(t *testing.T) {
	oldC, oldL, oldO, oldS := capsAccess, leaseAccess, openat2Access, sendAccess
	t.Cleanup(func() { capsAccess, leaseAccess, openat2Access, sendAccess = oldC, oldL, oldO, oldS })
	capsAccess = func() error { return nil }
	leaseAccess = func() error { return nil }
	openat2Access = func() error { return nil }
	sendAccess = func() bool { return true }
}

// Without the capabilities the runs need nothing is corrected either:
// run-once and move (startRun), the daemon's runs and emergency runs stop
// before the corrections of unfinished nights and markers.
func TestSelfTestBeforeCorrections(t *testing.T) {
	passSelfTest(t)
	for _, missing := range []bool{false, true} {
		capsAccess = func() error { return nil }
		if missing {
			capsAccess = func() error { return &scan.CapsError{Cause: "CAP_DAC_OVERRIDE is missing"} }
		}
		for name, fn := range map[string]func(*zfstest.Fake, *config.Config, *slog.Logger) bool{
			"startRun": func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) bool {
				p := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(p, []byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tiertest-scrub/data\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				_, _, _, ok := startRun(context.Background(), log, nil, &zfs.Client{R: f}, nil, p, cfg.StateDir, nil)
				return ok
			},
			"daemonRun": func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) bool {
				return daemonRun(context.Background(), log, &zfs.Client{R: f}, cfg, "", time.Now(), func(string) {}) == 0
			},
			"emergencyRuns": func(f *zfstest.Fake, cfg *config.Config, log *slog.Logger) bool {
				return emergencyRuns(context.Background(), log, nil, &zfs.Client{R: f}, cfg, nil, nil, nil, time.Now().Add(time.Hour), func(string) {}, "daemon") == 0
			},
		} {
			f := markerFake(t, "", "zpool-status-scrub-paused.json")
			f.On(zfstest.WindowsCmd, "")
			f.On("zpool status -j --json-int", testdata(t, "zpool-status-scrub-paused.json"))
			f.On(zfstest.ReceivedCmd, "")
			f.On("zfs version", testdata(t, "zfs-version.txt"))
			// The daemon's preflight (logAdvice).
			f.On("zpool get -H -o value feature@physical_rewrite tiertest-scrub", "active\n")
			f.Fail("zfs get -j -p "+strings.Join(check.DatasetPropNames, ",")+" tiertest-scrub/data", "")
			cfg := markerCfg(t)
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))
			ok := fn(f, cfg, log)
			corrected := slices.Contains(f.Calls, zfs.MarkersCmd+"tiertest-scrub")
			if missing && (ok || corrected || !strings.Contains(logs.String(), "level=ERROR msg=\""+scan.CapsMsg)) {
				t.Errorf("%s without caps: ok %v, corrections %v\n%s", name, ok, corrected, &logs)
			}
			if !missing && !corrected {
				t.Errorf("%s: no corrections: %q\n%s", name, f.Calls, &logs)
			}
		}
	}
}

// run-once --emergency passes no status function: an unfinished night
// to correct first must not make it panic.
func TestEmergencyNilStatusPending(t *testing.T) {
	passSelfTest(t)
	f := markerFake(t, "", "zpool-status-scrub-paused.json")
	f.On(zfstest.WindowsCmd, "")
	f.On("zpool status -j --json-int", testdata(t, "zpool-status-scrub-paused.json"))
	f.On(zfstest.ReceivedCmd, "")
	f.On("zfs version", testdata(t, "zfs-version.txt"))
	cfg := markerCfg(t)
	if _, err := (night.Store{Dir: cfg.StateDir}).Begin("elsewhere", 1, 10, time.Unix(1765000000, 0), "elsewhere/x", 6); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic: %v\n%s", r, &logs)
		}
	}()
	emergencyRuns(context.Background(), log, nil, &zfs.Client{R: f}, cfg, nil, nil, nil, time.Now().Add(time.Hour), nil, "run-once")
}

// A member waiting for its correction because of its mountpoint is a
// warning, like check says (chaos 2026-12-18: INFO only).
func TestKeptLevel(t *testing.T) {
	if l := keptLevel(mover.SkippedMember{Status: "skipped", Reason: "mountpoint /x shows y"}); l != slog.LevelWarn {
		t.Errorf("mountpoint: %v", l)
	}
	if l := keptLevel(mover.SkippedMember{Status: "pending", Info: true}); l != slog.LevelInfo {
		t.Errorf("info: %v", l)
	}
}

// The night state of a pool not in the config stays while a window of
// its datasets is open (under any name): it is what tells recovery that
// window is zfs-tierd's own (recover --all, an ERROR).
func TestNightWindowOpen(t *testing.T) {
	n := &night.Night{Pool: "tank", Datasets: map[string]*night.Dataset{"tank/data": {GUID: 42}}}
	f := zfstest.New(t)
	f.OnWindows("tank2/data\t1048576,local\n")
	f.On("zfs get -H -p -o name,value guid tank2/data", "tank2/data\t42\n")
	if !nightWindowOpen(context.Background(), &zfs.Client{R: f}, n) {
		t.Error("window of the night not found")
	}
	f = zfstest.New(t)
	f.OnWindows("tank2/data\t1048576,local\n")
	f.On("zfs get -H -p -o name,value guid tank2/data", "tank2/data\t43\n")
	if nightWindowOpen(context.Background(), &zfs.Client{R: f}, n) {
		t.Error("another dataset's window taken for the night's")
	}
	f = zfstest.New(t)
	f.OnWindows("")
	if nightWindowOpen(context.Background(), &zfs.Client{R: f}, n) {
		t.Error("no windows")
	}
}

// What the correction of an unfinished night and of members back since
// a night bring to the SSD counts in the run's to_ssd files and in the
// metrics totals (moved_*_total{direction="to_ssd"}), like the
// correction run of a night.
func TestCorrectionsCounted(t *testing.T) {
	oldP, oldM := envCorrectPending, envCorrectMarked
	t.Cleanup(func() { envCorrectPending, envCorrectMarked = oldP, oldM })
	envCorrectPending = func(*mover.Env, context.Context, config.Dataset, []string, *night.Night, mover.Options) (mover.Result, error) {
		return mover.Result{Corrected: mover.Tally{Files: 3, Bytes: 3000}}, nil
	}
	envCorrectMarked = func(_ *mover.Env, _ context.Context, _ config.Dataset, _ []string, ms []night.Away, _ mover.Options) (mover.Result, []string, []mover.SkippedMember, error) {
		return mover.Result{Corrected: mover.Tally{Files: 2, Bytes: 200}}, awayNames(ms), nil, nil
	}
	t0 := time.Unix(1765000000, 0)
	f := markerFake(t, "tiertest-scrub/data/rc\t4242,10,1765000000\tlocal\n", "zpool-status-scrub-paused.json")
	f.On("zfs version", testdata(t, "zfs-version.txt"))
	f.On("zpool get -H -o value feature@physical_rewrite tiertest-scrub", "active\n")
	f.OnGUIDs("tiertest-scrub", "tiertest-scrub/data\t11\ntiertest-scrub/data/rc\t12\n")
	cfg := markerCfg(t)
	if _, err := (night.Store{Dir: cfg.StateDir}).Begin("tiertest-scrub", 4242, 10, t0, "tiertest-scrub/data", 11); err != nil {
		t.Fatal(err)
	}
	if _, err := (night.AwayStore{Dir: cfg.StateDir}).Mark([]night.Away{
		{Pool: "tiertest-scrub", PoolGUID: 4242, Dataset: "tiertest-scrub/data/rc", GUID: 12, Txg: 10, Started: t0},
	}); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	s, ctx, log := newRunSum(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), runlog.KindNight, "daemon")
	g := newGuard(log, &zfs.Client{R: f}, cfg, true)
	code := correctPending(ctx, log, nil, &zfs.Client{R: f}, cfg, g)
	code = max(code, correctMarked(ctx, log, nil, &zfs.Client{R: f}, cfg, g))
	if code != 0 {
		t.Errorf("exit %d\n%s", code, &logs)
	}
	if s.run.ToSSD != 5 {
		t.Errorf("run to_ssd files %d, want 5\n%s", s.run.ToSSD, &logs)
	}
	want := []metrics.Moved{{Pool: "tiertest-scrub", Direction: metrics.ToSSD, Files: 5, Bytes: 3200}}
	if !slices.Equal(s.totals.Moved, want) {
		t.Errorf("totals %+v, want %+v\n%s", s.totals.Moved, want, &logs)
	}
}

// What the daemon corrects at its start counts in the metrics totals,
// without a last run.
func TestDaemonCorrectCounted(t *testing.T) {
	selfTestsPass(t)
	old := envCorrectPending
	t.Cleanup(func() { envCorrectPending = old })
	envCorrectPending = func(*mover.Env, context.Context, config.Dataset, []string, *night.Night, mover.Options) (mover.Result, error) {
		return mover.Result{Corrected: mover.Tally{Files: 3, Bytes: 3000}}, nil
	}
	f := markerFake(t, "tiertest-scrub/data/rc\t4242,10,1765000000\tlocal\n", "zpool-status-scrub-paused.json")
	f.On("zfs version", testdata(t, "zfs-version.txt"))
	f.On("zpool get -H -o value feature@physical_rewrite tiertest-scrub", "active\n")
	f.OnGUIDs("tiertest-scrub", "tiertest-scrub/data\t11\ntiertest-scrub/data/rc\t12\n")
	cfg := markerCfg(t)
	if _, err := (night.Store{Dir: cfg.StateDir}).Begin("tiertest-scrub", 4242, 10, time.Unix(1765000000, 0), "tiertest-scrub/data", 11); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	if code := daemonCorrect(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), &zfs.Client{R: f}, cfg); code != 0 {
		t.Fatalf("exit %d\n%s", code, &logs)
	}
	tot, err := metrics.LoadTotals(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	want := []metrics.Moved{{Pool: "tiertest-scrub", Direction: metrics.ToSSD, Files: 3, Bytes: 3000}}
	if !slices.Equal(tot.Moved, want) || len(tot.Last) != 0 {
		t.Errorf("totals %+v last %v, want %+v and no last run\n%s", tot.Moved, tot.Last, want, &logs)
	}
}
