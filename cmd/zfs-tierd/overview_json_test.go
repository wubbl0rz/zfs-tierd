package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// dataset --json: the table, the pool findings and CAN BE ADDED (ready
// and settable first) as one document; nothing else on stdout.
func TestDatasetJSON(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	f := poolFake(t)
	var out, logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if rc := cmdDataset(context.Background(), log, nil, &zfs.Client{R: f}, path, &out); rc != 0 {
		t.Fatalf("rc %d\n%s", rc, &logs)
	}
	noZFSChange(t, f)
	m := decode(t, out.Bytes())
	wantAt(t, m, map[string]any{
		"version":                    1.0,
		"config_path":                path,
		"config_exists":              true,
		"datasets.0.dataset":         "tiertest/media",
		"datasets.0.enabled":         true,
		"datasets.0.ssd_value_bytes": 16.0 * 1024 * 1024,
		"datasets.0.min_age_seconds": 7.0 * 86400,
		"datasets.0.min_size_bytes":  0.0,
		"datasets.0.max_size_bytes":  0.0,
		"datasets.0.pinned":          []any{},
		"datasets.0.snapshot_shared": "move",
		"datasets.0.filesystems":     1.0,
		"datasets.0.reason":          nil,
		"datasets.0.fixes":           []any{},
		"datasets.1.dataset":         "tiertest/gone",
		"datasets.1.min_age_seconds": 86400.0,
		"datasets.1.filesystems":     0.0,
		"datasets.1.reason":          "no such dataset",
		"pool_findings.0.level":      "warn",
		"pool_findings.0.scope":      "tiertest",
		"pool_findings.0.note":       false,
		"can_be_added.0.dataset":     "tiertest/data",
		"can_be_added.0.status":      "ready",
		"can_be_added.0.filesystems": 3.0,
		"can_be_added.0.reason":      nil,
		"can_be_added.0.fixes":       []any{},
		"can_be_added.1.dataset":     "tiertest/big",
		"can_be_added.1.status":      "needs_special_small_blocks",
		"can_be_added.1.fixes":       []any{"zfs-tierd dataset add tiertest/big"},
		"can_be_added.2.dataset":     "tiertest/nossb",
		"can_be_added.3.dataset":     "tiertest/enc",
		"can_be_added.3.status":      "not_ready",
		"can_be_added.3.reason":      "locked",
		"can_be_added.3.fixes":       []any{"zfs mount -l tiertest/enc"},
	})
	if n := len(jsonAt(t, m, "can_be_added").([]any)); n != 4 {
		t.Errorf("%d datasets can be added, want 4 (configured ones left out)", n)
	}

	// Without a config: no datasets, what can be added.
	out.Reset()
	missing := filepath.Join(t.TempDir(), "config.yaml")
	if rc := cmdDataset(context.Background(), log, nil, &zfs.Client{R: poolFake(t)}, missing, &out); rc != 0 {
		t.Fatalf("no config: rc %d\n%s", rc, &logs)
	}
	m = decode(t, out.Bytes())
	wantAt(t, m, map[string]any{"config_exists": false, "datasets": []any{}, "can_be_added.0.dataset": "tiertest/data",
		"can_be_added.1.dataset": "tiertest/media"})

	// An invalid config: an error, nothing on stdout.
	out.Reset()
	bad := writeConfigFile(t, "schedule: never\n", 0o600)
	if rc := cmdDataset(context.Background(), log, nil, &zfs.Client{R: zfstest.New(t)}, bad, &out); rc != 1 || out.Len() > 0 {
		t.Errorf("invalid config: rc %d, stdout %q", rc, &out)
	}
}

// config --json: the options in effect, defaults included, in the units
// of the other documents; null options without a config.
func TestConfigJSON(t *testing.T) {
	path := writeConfigFile(t, existing+"hooks:\n  after: /usr/local/sbin/ntfy\n", 0o600)
	var out, logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if rc := cmdConfig(log, nil, path, &out); rc != 0 {
		t.Fatalf("rc %d\n%s", rc, &logs)
	}
	wantAt(t, decode(t, out.Bytes()), map[string]any{
		"version":                    1.0,
		"path":                       path,
		"exists":                     true,
		"schedule":                   "01:00-05:00",
		"batch.max_bytes":            512.0 * 1024 * 1024,
		"batch.max_seconds":          3.0,
		"batch.max_open_ratio":       0.5,
		"emergency.enabled":          true,
		"emergency.start_at_percent": 90.0,
		"emergency.stop_at_percent":  75.0,
		"emergency.min_age_seconds":  3600.0,
		"emergency.cooldown_seconds": 7200.0,
		"rewrite_flags.physical":     "auto",
		"rewrite_flags.skip_cloned":  "auto",
		"hooks.before":               nil,
		"hooks.after":                "/usr/local/sbin/ntfy",
		"hooks.timeout_seconds":      60.0,
		"datasets":                   []any{"tiertest/media", "tiertest/gone"},
	})

	out.Reset()
	missing := filepath.Join(t.TempDir(), "config.yaml")
	if rc := cmdConfig(log, nil, missing, &out); rc != 0 {
		t.Fatalf("no config: rc %d\n%s", rc, &logs)
	}
	wantAt(t, decode(t, out.Bytes()), map[string]any{"path": missing, "exists": false, "schedule": nil, "batch": nil,
		"emergency": nil, "rewrite_flags": nil, "hooks": nil, "datasets": []any{}})

	out.Reset()
	bad := writeConfigFile(t, "schedule: never\n", 0o600)
	if rc := cmdConfig(log, nil, bad, &out); rc != 1 || out.Len() > 0 {
		t.Errorf("invalid config: rc %d, stdout %q", rc, &out)
	}
}

// The check report as a document: header, rows in numbers, every
// finding with level, scope and fixes, the counts.
func TestCheckDoc(t *testing.T) {
	p, c, fill, ssb, used, limit := true, false, 41.66, uint64(1<<20), uint64(41<<30), uint64(100<<30)
	r := &check.Report{Userland: "2.4.4", Kmod: "2.4.4", RewriteP: &p, RewriteC: &c,
		Rows: []check.Row{
			{Name: "tank", Type: "pool", Special: "mirror", Fill: "41G of 100G (42%)", FillPct: &fill, FillUsed: &used,
				FillLimit: &limit, Status: "warning"},
			{Name: "tank/data", Type: "dataset", SSB: "1M", SSBBytes: &ssb, Filesystems: 3, Status: "error"},
		},
		Findings: []check.Finding{
			{Level: slog.LevelInfo, Scope: "tank", Msg: "pool health ok"},
			{Level: slog.LevelWarn, Scope: "tank", Msg: "ashift 9 on sda", Fix: []string{"zpool add ..."}},
			{Level: slog.LevelError, Scope: "tank/data", Msg: "cannot read", Attrs: []any{"err", errors.New("boom")}},
			{Level: slog.LevelInfo, Msg: check.NotScannedMsg, Fix: []string{check.NotScannedFix}, Note: true},
		}}
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.FixedZone("CET", 3600))
	var out bytes.Buffer
	if err := writeJSON(&out, checkDocOf(r, now)); err != nil {
		t.Fatal(err)
	}
	wantAt(t, decode(t, out.Bytes()), map[string]any{
		"version":                           1.0,
		"time":                              "2026-12-17T10:00:00+01:00",
		"zfs_version":                       "2.4.4",
		"kmod_version":                      "2.4.4",
		"rewrite_physical":                  true,
		"rewrite_skip_cloned":               false,
		"files_scanned":                     false,
		"rows.0.name":                       "tank",
		"rows.0.type":                       "pool",
		"rows.0.special":                    "mirror",
		"rows.0.fill_percent":               41.7,
		"rows.0.ssd_used_bytes":             float64(41 << 30),
		"rows.0.data_limit_bytes":           float64(100 << 30),
		"rows.0.special_small_blocks_bytes": nil,
		"rows.0.filesystems":                nil,
		"rows.0.status":                     "warning",
		"rows.1.special":                    nil,
		"rows.1.fill_percent":               nil,
		"rows.1.ssd_used_bytes":             nil,
		"rows.1.data_limit_bytes":           nil,
		"rows.1.special_small_blocks_bytes": float64(1 << 20),
		"rows.1.filesystems":                3.0,
		"rows.1.status":                     "error",
		"findings.0":                        map[string]any{"level": "info", "scope": "tank", "message": "pool health ok", "note": false, "fixes": []any{}},
		"findings.1.level":                  "warn",
		"findings.1.fixes":                  []any{"zpool add ..."},
		"findings.2.level":                  "error",
		"findings.2.scope":                  "tank/data",
		"findings.2.message":                "cannot read: boom",
		"findings.3.scope":                  nil,
		"findings.3.note":                   true,
		"findings.3.fixes":                  []any{"zfs-tierd check --full"},
		"errors":                            1.0,
		"warnings":                          1.0,
	})
}

// check --json: one document and the exit status of check, 1 on errors
// (here ZFS cannot be read); none when a signal cut the check short.
func TestCheckJSON(t *testing.T) {
	old := checkEnv
	t.Cleanup(func() { checkEnv = old })
	checkEnv = func() check.Env { return testEnv }
	cfg, err := config.Parse([]byte("datasets: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir()
	f := zfstest.New(t)
	f.Fail("zfs version", "boom")
	f.OnWindows("")
	f.OnReceived("")
	var out, logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	rc := cmdCheck(context.Background(), log, nil, &zfs.Client{R: f}, cfg, false, "", &out)
	if rc != 1 {
		t.Errorf("rc %d, want 1\n%s", rc, &out)
	}
	wantAt(t, decode(t, out.Bytes()), map[string]any{"errors": 1.0, "findings.0.level": "error", "findings.0.scope": nil,
		"zfs_version": nil, "rows": []any{}})
	if logs.Len() > 0 {
		t.Errorf("findings logged with --json:\n%s", &logs)
	}

	// No errors: exit 0, with the warning of a config without datasets.
	out.Reset()
	f.On("zfs version", testdata(t, "zfs-version.txt"))
	if rc := cmdCheck(context.Background(), log, nil, &zfs.Client{R: f}, cfg, false, "", &out); rc != 0 {
		t.Errorf("rc %d, want 0\n%s", rc, &out)
	}
	wantAt(t, decode(t, out.Bytes()), map[string]any{"errors": 0.0, "warnings": 1.0, "zfs_version": "2.4.1",
		"findings.2": map[string]any{"level": "warn", "scope": nil, "message": config.OffMsg, "note": false,
			"fixes": []any{config.OffFix}}})

	out.Reset()
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if cmdCheck(stopped, log, nil, &zfs.Client{R: f}, cfg, true, "", &out); out.Len() > 0 {
		t.Errorf("stopped: stdout %q", &out)
	}
}

// The command lines: dataset --json and check --full --json write their
// document to stdout, nothing else; check keeps its exit status.
func TestOverviewJSONCommandLine(t *testing.T) {
	f := poolFake(t)
	oldProbe, oldNew, oldEnv := zfsProbe, newZFS, checkEnv
	t.Cleanup(func() { zfsProbe, newZFS, checkEnv = oldProbe, oldNew, oldEnv })
	zfsProbe = zfs.Probe{Find: func(string) bool { return true }, Stat: func(string) error { return nil }}
	newZFS = func(log *slog.Logger) *zfs.Client { return &zfs.Client{R: f, Log: log} }
	checkEnv = func() check.Env { return testEnv }

	path := writeConfigFile(t, existing, 0o600)
	stdout, log, code := runPrechecked(t, "--config", path, "dataset", "--json")
	if code != 0 {
		t.Fatalf("dataset --json: code %d\n%s", code, log)
	}
	wantAt(t, decode(t, []byte(stdout)), map[string]any{"datasets.0.dataset": "tiertest/media",
		"can_be_added.0.dataset": "tiertest/data"})

	off := writeConfigFile(t, "datasets: []\n", 0o600)
	stdout, log, code = runPrechecked(t, "--config", off, "--state-dir", t.TempDir(), "check", "--full", "--json")
	if code != 0 {
		t.Fatalf("check --json: code %d\n%s", code, log)
	}
	wantAt(t, decode(t, []byte(stdout)), map[string]any{"errors": 0.0, "warnings": 1.0, "files_scanned": true})
}
