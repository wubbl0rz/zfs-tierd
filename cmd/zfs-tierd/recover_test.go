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
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

const (
	allStatusCmd = "zpool status -j --json-int"
)

// statusJSON is `zpool status -j --json-int` with the given pool states.
func statusJSON(states map[string]string) string {
	var parts []string
	for p, s := range states {
		parts = append(parts, `"`+p+`":{"name":"`+p+`","state":"`+s+`","pool_guid":1}`)
	}
	return `{"pools":{` + strings.Join(parts, ",") + `}}`
}

// recover warns about a configured pool that is SUSPENDED or not
// imported (zfs get leaves it out silently); it exits 1 only for the
// SUSPENDED one (a pool may be exported on purpose).
func TestRecoverUnreachablePools(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n  - name: susp/b\n  - name: gone/c\n"), 0o644)
	for _, tc := range []struct {
		name   string
		states map[string]string
		code   int
		want   []string
	}{
		{"healthy", map[string]string{"tank": "ONLINE", "susp": "ONLINE", "gone": "DEGRADED"}, 0, nil},
		{"missing", map[string]string{"tank": "ONLINE", "susp": "ONLINE"}, 0, []string{
			"pool gone is not imported: its windows are closed once it is back",
		}},
		{"suspended and missing", map[string]string{"tank": "ONLINE", "susp": "SUSPENDED"}, 1, []string{
			"pool gone is not imported: its windows are closed once it is back",
			"pool susp is SUSPENDED: its windows are closed once it is back",
		}},
	} {
		f := zfstest.New(t)
		f.On(allStatusCmd, statusJSON(tc.states))
		f.OnWindows("")
		f.OnReceived("")
		var logs bytes.Buffer
		log := slog.New(slog.NewTextHandler(&logs, nil))
		code := cmdRecover(context.Background(), log, nil, &zfs.Client{R: f}, cfg, dir, filepath.Join(dir, "lock"), false)
		if code != tc.code {
			t.Errorf("%s: exit %d, want %d\n%s", tc.name, code, tc.code, logs.String())
		}
		for _, w := range tc.want {
			if !strings.Contains(logs.String(), "level=WARN msg=\""+w+"\"") {
				t.Errorf("%s: no warning %q:\n%s", tc.name, w, logs.String())
			}
		}
		if tc.want == nil && strings.Contains(logs.String(), "WARN") {
			t.Errorf("%s: warnings:\n%s", tc.name, logs.String())
		}
	}
	// The check failing is an error, too.
	f := zfstest.New(t)
	f.Fail(allStatusCmd, "boom")
	f.OnWindows("")
	f.OnReceived("")
	var logs bytes.Buffer
	if code := cmdRecover(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), nil, &zfs.Client{R: f}, cfg, dir, filepath.Join(dir, "lock"), false); code != 1 ||
		!strings.Contains(logs.String(), "cannot check whether the pools are imported and readable") {
		t.Errorf("failing check: exit %d\n%s", code, logs.String())
	}
}

// A journal that came with zfs receive (a send -p/-R taken
// while a window was open) is reported with its fix, on the pools of the
// config only (all pools with --all); recover does not touch it.
func TestRecoverReportsReceivedJournals(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n"), 0o644)
	for _, all := range []bool{false, true} {
		f := zfstest.New(t)
		f.On(allStatusCmd, statusJSON(map[string]string{"tank": "ONLINE", "backup": "ONLINE"}))
		f.OnWindows("")
		f.OnReceived("tank/copy\tzfs-tierd:window\t16777216,local\ntank/copy\tspecial_small_blocks\t0\n" +
			"backup/a\tzfs-tierd:window\t0,inherited\n")
		var logs bytes.Buffer
		code := cmdRecover(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), nil, &zfs.Client{R: f}, cfg, dir, filepath.Join(dir, "lock"), all)
		got := logs.String()
		if code != 0 || !strings.Contains(got, `level=WARN msg="received an open window`) ||
			!strings.Contains(got, `dataset=tank/copy journal=16777216,local special_small_blocks=0 fix="zfs set special_small_blocks=16777216 tank/copy" fix="zfs inherit zfs-tierd:window tank/copy"`) {
			t.Errorf("all=%v: exit %d\n%s", all, code, got)
		}
		if strings.Contains(got, "dataset=backup/a") != all {
			t.Errorf("all=%v: backup/a reported %v\n%s", all, !all, got)
		}
		if all && !strings.Contains(got, `fix="zfs inherit special_small_blocks backup/a   # not -S: that restores the received 0"`) {
			t.Errorf("inherit fix:\n%s", got)
		}
		for _, c := range f.Calls {
			if strings.HasPrefix(c, "zfs set") || strings.HasPrefix(c, "zfs inherit") {
				t.Errorf("recover changed a received journal: %s", c)
			}
		}
	}
}

// The daemon's recover loop logs a pool's state once, and when it is back.
func TestPoolWatchLogsOnce(t *testing.T) {
	f := zfstest.New(t)
	c := &zfs.Client{R: f}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	w := &poolWatch{}
	pools := map[string]bool{"tank": true, "susp": true}
	pass := func(states map[string]string) string {
		logs.Reset()
		f.On(allStatusCmd, statusJSON(states))
		w.check(context.Background(), log, c, pools)
		return logs.String()
	}
	if got := pass(map[string]string{"tank": "ONLINE", "susp": "SUSPENDED"}); strings.Count(got, "level=WARN") != 1 || !strings.Contains(got, "pool susp is SUSPENDED") {
		t.Errorf("first pass:\n%s", got)
	}
	if got := pass(map[string]string{"tank": "ONLINE", "susp": "SUSPENDED"}); got != "" {
		t.Errorf("second pass logged again:\n%s", got)
	}
	if got := pass(map[string]string{"tank": "ONLINE"}); !strings.Contains(got, "pool susp is not imported") {
		t.Errorf("exported:\n%s", got)
	}
	if got := pass(map[string]string{"tank": "ONLINE", "susp": "ONLINE"}); !strings.Contains(got, "level=INFO msg=\"pool is back, recovering its windows\" pool=susp") {
		t.Errorf("back:\n%s", got)
	}
	if got := pass(map[string]string{"tank": "ONLINE", "susp": "ONLINE"}); got != "" {
		t.Errorf("healthy pass logged:\n%s", got)
	}
	f.Fail(allStatusCmd, "boom")
	w.check(context.Background(), log, c, pools)
	w.check(context.Background(), log, c, pools)
	if n := strings.Count(logs.String(), "cannot check whether the pools"); n != 1 {
		t.Errorf("failing check logged %d times:\n%s", n, logs.String())
	}
}

// recover closes only windows of the
// configured datasets. A journal on another dataset of a configured pool
// is reported with its fix (exit 0); an invalid journal of a configured
// dataset is an ERROR (exit 1) but does not keep the others open.
func TestRecoverOnlyConfiguredDatasets(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n  - name: tank/b\n"), 0o644)
	for _, tc := range []struct {
		b    string
		code int
	}{{"1048576,local", 0}, {"garbage", 1}} {
		f := zfstest.New(t)
		f.On(allStatusCmd, statusJSON(map[string]string{"tank": "ONLINE"}))
		f.OnWindows("tank/a\t1048576,local\ntank/b\t" + tc.b + "\ntank/vm\t16777216,local\n")
		f.OnReceived("")
		f.On("zfs get -H -p -o value,source special_small_blocks tank/a", "0\tlocal\n")
		f.On("zfs set special_small_blocks=1048576 tank/a", "")
		f.On("zfs inherit zfs-tierd:window tank/a", "")
		f.On("zfs get -H -p -o value,source special_small_blocks tank/b", "0\tlocal\n")
		f.On("zfs set special_small_blocks=1048576 tank/b", "")
		f.On("zfs inherit zfs-tierd:window tank/b", "")
		var logs bytes.Buffer
		code := cmdRecover(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), nil, &zfs.Client{R: f}, cfg, dir, filepath.Join(dir, "lock"), false)
		got := logs.String()
		if code != tc.code || !strings.Contains(got, `level=WARN msg="closed window left open by a crash" dataset=tank/a`) ||
			!strings.Contains(got, `level=WARN msg="`+zfs.ForeignWindowMsg+`" dataset=tank/vm journal=16777216,local`) {
			t.Errorf("%s: exit %d\n%s", tc.b, code, got)
		}
		if tc.code == 1 && !strings.Contains(got, `level=ERROR msg="`+zfs.InvalidJournalMsg+`" dataset=tank/b journal=garbage`) {
			t.Errorf("%s: no error\n%s", tc.b, got)
		}
		for _, c := range f.Calls {
			if strings.HasSuffix(c, " tank/vm") && !strings.HasPrefix(c, "zfs get") {
				t.Errorf("touched tank/vm: %s", c)
			}
		}
	}
}

// A window on a pool that is not in the config. Of an unfinished night
// (dataset GUID in the night state: a configured pool imported under
// another name after a crash): an ERROR with recover --all and exit 1,
// so ExecStopPost and boot logs show it; --all closes it. Without that
// record anyone allowed to set user properties may have written it: a
// WARN whose fix only removes the journal, exit 0.
func TestRecoverOtherPool(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n"), 0o644)
	fake := func() *zfstest.Fake {
		f := zfstest.New(t)
		f.On(allStatusCmd, statusJSON(map[string]string{"tank": "ONLINE", "tank2": "ONLINE"}))
		f.OnWindows("tank2/a\t1048576,local\n")
		f.OnReceived("")
		f.On("zfs get -H -p -o name,value guid tank2/a", "tank2/a\t42\n")
		f.On("zfs get -H -p -o value,source special_small_blocks tank2/a", "0\tlocal\n")
		f.On("zfs set special_small_blocks=1048576 tank2/a", "")
		f.On("zfs inherit zfs-tierd:window tank2/a", "")
		return f
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	f := fake()
	code := cmdRecover(context.Background(), log, nil, &zfs.Client{R: f}, cfg, dir, filepath.Join(dir, "lock"), false)
	want := `level=WARN msg="` + zfs.ForeignWindowMsg + `" dataset=tank2/a journal=1048576,local fix="zfs inherit zfs-tierd:window tank2/a"` + "\n"
	if code != 0 || !strings.Contains(logs.String(), want) {
		t.Errorf("exit %d\n%s\nwant %s", code, logs.String(), want)
	}

	if _, err := (night.Store{Dir: dir}).Begin("tank", 7, 100, time.Now(), "tank/a", 42); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	f = fake()
	code = cmdRecover(context.Background(), log, nil, &zfs.Client{R: f}, cfg, dir, filepath.Join(dir, "lock"), false)
	want = `level=ERROR msg="` + zfs.OtherPoolWindowMsg + `" dataset=tank2/a journal=1048576,local fix="zfs-tierd recover --all"`
	if code != 1 || !strings.Contains(logs.String(), want) {
		t.Errorf("exit %d\n%s\nwant %s", code, logs.String(), want)
	}
	for _, c := range f.Calls {
		if strings.HasSuffix(c, " tank2/a") && !strings.HasPrefix(c, "zfs get") {
			t.Errorf("touched tank2/a: %s", c)
		}
	}
	logs.Reset()
	if code := cmdRecover(context.Background(), log, nil, &zfs.Client{R: fake()}, cfg, dir, filepath.Join(dir, "lock"), true); code != 0 ||
		!strings.Contains(logs.String(), `msg="closed window left open by a crash" dataset=tank2/a`) {
		t.Errorf("--all: exit %d\n%s", code, logs.String())
	}
}

// A configured dataset renamed while its window was open (zfs rename -u,
// chaos 2026-12-18): recover leaves the window alone, does not say "no
// open windows", names recover --all and exits 1.
func TestRecoverRenamedDataset(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/data\n"), 0o644)
	if _, err := (night.Store{Dir: dir}).Begin("tank", 7, 100, time.Now(), "tank/data", 42); err != nil {
		t.Fatal(err)
	}
	f := zfstest.New(t)
	f.On(allStatusCmd, statusJSON(map[string]string{"tank": "ONLINE"}))
	f.OnWindows("tank/data-r\t1048576,local\n")
	f.OnReceived("")
	f.On("zfs get -H -p -o name,value guid tank/data-r", "tank/data-r\t42\n")
	var stdout, logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	code := cmdRecover(context.Background(), log, ui.New(&stdout, &stdout, false, false, false), &zfs.Client{R: f}, cfg, dir,
		filepath.Join(dir, "lock"), false)
	want := `level=ERROR msg="` + zfs.OutsideWindowMsg + `" dataset=tank/data-r journal=1048576,local fix="zfs-tierd recover --all"`
	if code != 1 || !strings.Contains(logs.String(), want) || strings.Contains(stdout.String(), "no open windows") ||
		stdout.String() != "left 1 open window outside the configured trees\n  zfs-tierd recover --all\n" {
		t.Errorf("exit %d\nstdout:\n%s\nlog:\n%s\nwant %s", code, stdout.String(), logs.String(), want)
	}
}

// Without datasets (tiering off) recover closes windows on all pools: a
// window left open by a crash must not stay open because its dataset
// was removed from the config. The runs only recover and say it is off.
func TestOffConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("datasets: []\n"), 0o644)
	fake := func() *zfstest.Fake {
		f := zfstest.New(t)
		f.On(allStatusCmd, statusJSON(map[string]string{"tank": "ONLINE"}))
		f.OnWindows("tank/vm\t16777216,local\n")
		f.OnReceived("")
		f.On("zfs get -H -p -o value,source special_small_blocks tank/vm", "0\tlocal\n")
		f.On("zfs set special_small_blocks=16777216 tank/vm", "")
		f.On("zfs inherit zfs-tierd:window tank/vm", "")
		return f
	}
	closed := `level=WARN msg="closed window left open by a crash" dataset=tank/vm`
	// off is the line with the run= of kind (runCommand marks dry runs).
	off := func(kind string) string {
		if kind != "" {
			kind = " run=" + kind
		}
		return `level=WARN msg="` + config.OffMsg + `"` + kind + ` fix="zfs-tierd dataset add DATASET"`
	}
	f := fake()
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if code := cmdRecover(context.Background(), log, nil, &zfs.Client{R: f}, cfg, dir, filepath.Join(dir, "lock"), false); code != 0 ||
		!strings.Contains(logs.String(), closed) {
		t.Errorf("recover: exit %d\n%s", code, logs.String())
	}

	for name, tc := range map[string]struct {
		run  func(*zfs.Client) int
		kind string
	}{
		"run-once": {func(c *zfs.Client) int {
			return cmdRunOnce(context.Background(), log, nil, c, cfg, dir, filepath.Join(dir, "lock"), true, nil)
		}, runlog.KindManual},
		"run-once --emergency": {func(c *zfs.Client) int {
			return cmdRunOnceEmergency(context.Background(), log, nil, c, cfg, dir, filepath.Join(dir, "lock"), nil)
		}, runlog.KindEmergency},
		"run-once --dry-run": {func(c *zfs.Client) int {
			return cmdDryRun(context.Background(), log, nil, c, &config.Config{StateDir: dir}, "")
		}, ""},
		"run-once --dry-run --emergency": {func(c *zfs.Client) int {
			return cmdDryRunEmergency(context.Background(), log, nil, c, &config.Config{StateDir: dir}, nil, "")
		}, ""},
	} {
		logs.Reset()
		f := fake()
		if code := tc.run(&zfs.Client{R: f}); code != 0 || !strings.Contains(logs.String(), off(tc.kind)) {
			t.Errorf("%s: exit %d\n%s", name, code, logs.String())
		}
		for _, c := range f.Calls {
			if !strings.HasPrefix(c, allStatusCmd) && !strings.Contains(c, "tank/vm") && !strings.HasPrefix(c, "zfs get") {
				t.Errorf("%s: unexpected call %s", name, c)
			}
		}
	}
}
