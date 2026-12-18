//go:build integration

package test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/zfs"
)

// check and dry run while a run holds the mover lock (a monitoring cron
// at night): the run's window and night state are in use, not left by a
// crash. Both report INFO "a run is in progress" and exit 0; dry run
// leaves the dataset with the window out.
func TestCheckDuringRun(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "checkrun")
	writeRandom(t, mp+"/a.bin", MiB)
	poolSync(t)
	cfg := config(t, ds, "")
	lock := filepath.Join(t.TempDir(), "lock")
	dir := t.TempDir()
	hook := filepath.Join(dir, "hook")
	common := fmt.Sprintf("%s --log-format json --state-dir %s --config %s --lock %s", binOf(t), filepath.Dir(cfg), cfg, lock)
	script := fmt.Sprintf(`#!/bin/sh
%[2]s check 2>%[1]s/check.out; echo $? >%[1]s/check.rc
%[2]s run-once --dry-run 2>%[1]s/dry.out; echo $? >%[1]s/dry.rc
`, dir, common)
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := cliEnv(t, []string{mover.WindowHookEnv + "=" + hook}, nil, "--config", cfg, "--lock", lock, "--now", "run-once")
	if r.code != 0 {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		return strings.TrimSpace(string(b))
	}
	for _, c := range []string{"check", "dry"} {
		out := read(c + ".out")
		if rc := read(c + ".rc"); rc != "0" {
			t.Errorf("%s during the run: exit %q\n%s", c, rc, out)
		}
		if !strings.Contains(out, check.RunningMsg) || !strings.Contains(out, check.RunningWindowMsg) {
			t.Errorf("%s: run in progress not reported:\n%s", c, out)
		}
		if strings.Contains(out, "window open: new writes") || strings.Contains(out, "crash or stop") || strings.Contains(out, `"level":"ERROR"`) {
			t.Errorf("%s: the run's window reported as a crash:\n%s", c, out)
		}
	}
	expectClosed(t, ds)
}

// A window left open on a pool that is then imported under another name
// (not in the config; the night state knows its dataset GUID): recover,
// run-once and check report an ERROR with recover --all, recover exits 1;
// recover --all closes it.
// Not parallel: recover --all would close the windows of the parallel
// tests' runs (they use other locks).
func TestRecoverRenamedPool(t *testing.T) {
	pool := testPool(t, "rcrename", 12, "h1", "special", "s1")
	renamed := pool + "x"
	assertThrowaway(t, renamed)
	t.Cleanup(func() { destroyPool(t, renamed) })
	ds := mkds(t, pool+"/data")
	writeRandom(t, "/var/tmp/"+pool+"/mnt/data/a.bin", MiB)
	run(t, "zpool", "sync", pool)
	cfg := writeConfig(t, "name: "+ds)
	hook := filepath.Join(t.TempDir(), "hook")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nkill -9 $PPID\nsleep 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if r := cliEnv(t, []string{mover.WindowHookEnv + "=" + hook}, nil, "--config", cfg, "--now", "run-once"); r.code != -1 {
		t.Fatalf("run-once was not killed (exit %d):\n%s", r.code, r.raw)
	}
	run(t, "zpool", "export", pool)
	run(t, "zpool", "import", "-d", "/var/tmp/"+pool, pool, renamed)
	moved := renamed + "/data"
	if _, src := prop(t, moved, zfs.PropWindow); src != "local" {
		t.Fatalf("no open window on %s", moved)
	}
	// The windows of this pool only (TestMain hides other pools').
	seen := []string{zfs.OtherPoolsEnv + "=" + renamed}
	warned := func(name string, r result) {
		t.Helper()
		w := r.find(zfs.OtherPoolWindowMsg)
		if w == nil || w.str("level") != "ERROR" || w.str("dataset") != moved || w.str("fix") != "zfs-tierd recover --all" {
			t.Errorf("%s: exit %d, no error:\n%s", name, r.code, r.raw)
		}
	}
	r := cliEnv(t, seen, nil, "--config", cfg, "recover")
	warned("recover", r)
	if r.code != 1 {
		t.Errorf("recover exit %d, want 1", r.code)
	}
	warned("run-once", cliEnv(t, seen, nil, "--config", cfg, "--now", "run-once"))
	if h := humanWith(t, seen, "--config", cfg, "status"); !strings.Contains(h.stdout, moved+"\n  "+zfs.AllFix+"\n") {
		t.Errorf("status does not name %q:\n%s", zfs.AllFix, h)
	}
	r = cliEnv(t, seen, nil, "--config", cfg, "check")
	found := false
	for _, rec := range r.logs {
		if rec.msg() == zfs.OtherPoolWindowMsg && rec.str("level") == "ERROR" {
			b, _ := json.Marshal(rec)
			found = strings.Contains(string(b), "zfs-tierd recover --all")
		}
	}
	if !found || r.code != 1 {
		t.Errorf("check: exit %d, no error:\n%s", r.code, r.raw)
	}
	if r := cli(t, nil, "--config", cfg, "--all", "recover"); r.code != 0 || r.find("closed window left open by a crash") == nil {
		t.Errorf("recover --all: exit %d\n%s", r.code, r.raw)
	}
	if _, src := prop(t, moved, zfs.PropWindow); src == "local" {
		t.Errorf("recover --all left the window open")
	}
	run(t, "zpool", "export", renamed)
	run(t, "zpool", "import", "-d", "/var/tmp/"+pool, renamed, pool)
}
