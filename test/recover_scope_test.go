//go:build integration

package test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/zfs"
)

// windowHook writes a window hook script (mover.WindowHookEnv; arguments
// pool, dataset) and returns its environment entry.
func windowHook(t *testing.T, body string) []string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hook")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{mover.WindowHookEnv + "=" + p}
}

// leftOpen checks that recover (without --all) reports the window of
// zfs-tierd on ds as an ERROR with recover --all, exits 1 and does not
// say "no open windows"; and that status names the same fix.
func leftOpen(t *testing.T, what, cfg, ds string) {
	t.Helper()
	r := cli(t, nil, "--config", cfg, "recover")
	w := r.find(zfs.OutsideWindowMsg)
	if r.code != 1 || w == nil || w.str("level") != "ERROR" || w.str("dataset") != ds || w.str("fix") != zfs.AllFix {
		t.Errorf("%s: recover exit %d, want 1 and an ERROR with %q:\n%s", what, r.code, zfs.AllFix, r.raw)
	}
	h := human(t, "--config", cfg, "recover")
	if h.code != 1 || strings.Contains(h.stdout, "no open windows") || !strings.Contains(h.stdout, zfs.AllFix) {
		t.Errorf("%s: recover on a terminal:\n%s", what, h)
	}
	h = human(t, "--config", cfg, "status")
	if !strings.Contains(h.stdout, "open window:") || !strings.Contains(h.stdout, ds+"\n  "+zfs.AllFix+"\n") {
		t.Errorf("%s: status does not name %q for %s:\n%s", what, zfs.AllFix, ds, h)
	}
	if _, src := prop(t, ds, zfs.PropWindow); src != "local" {
		t.Fatalf("%s: window on %s closed", what, ds)
	}
}

// closeAll closes the window on ds with recover --all and checks that
// special_small_blocks is back.
func closeAll(t *testing.T, cfg, ds string) {
	t.Helper()
	if r := cli(t, nil, "--config", cfg, "--all", "recover"); r.code != 0 || r.find("closed window left open by a crash") == nil {
		t.Errorf("recover --all: exit %d\n%s", r.code, r.raw)
	}
	if v, src := prop(t, ds, "special_small_blocks"); v != "1048576" || src != "local" {
		t.Errorf("recover --all: %s special_small_blocks %s %s", ds, v, src)
	}
}

// A configured dataset renamed with zfs rename -u during its window
// (chaos DR3): the run's fix, status, check and recover name recover
// --all, recover exits 1, also after the next run; recover --all closes
// it.
// Not parallel: recover --all would close the windows of the parallel
// tests' runs.
func TestRecoverRenamedDataset(t *testing.T) {
	pool := testPool(t, "recover-dr3", 12, "h1", "special", "s1")
	ds := mkds(t, pool+"/data")
	writeRandom(t, "/var/tmp/"+pool+"/mnt/data/a.bin", MiB)
	run(t, "zpool", "sync", pool)
	cfg := writeConfig(t, "name: "+ds)
	renamed := ds + "-r"
	r := cliEnv(t, windowHook(t, `zfs rename -u "$2" "$2-r"`+"\n"), nil, "--config", cfg, "--now", "run-once")
	if e := r.find(mover.CloseFailedMsg); r.code != 1 || e == nil || e.str("fix") != zfs.AllFix {
		t.Fatalf("run-once: exit %d, want 1 and %q:\n%s", r.code, zfs.AllFix, r.raw)
	}
	leftOpen(t, "after the run", cfg, renamed)
	h := human(t, "--config", cfg, "check")
	if h.code != 1 || !strings.Contains(h.stdout, renamed+": "+zfs.OutsideWindowMsg+"\n  "+zfs.AllFix+"\n") {
		t.Errorf("check:\n%s", h)
	}
	r = cli(t, nil, "--config", cfg, "--now", "run-once")
	if w := r.find(zfs.OutsideWindowMsg); w == nil || w.str("level") != "ERROR" || w.str("fix") != zfs.AllFix {
		t.Errorf("second run-once: exit %d:\n%s", r.code, r.raw)
	}
	leftOpen(t, "after the second run", cfg, renamed)
	closeAll(t, cfg, renamed)
}

// A dataset with a window left open by a crash, then removed from the
// config while another dataset of its pool stays (chaos CR1): recover
// exits 1 with recover --all, also after a run dropped the removed
// dataset's correction (it once removed the night state, then recover
// called the window foreign, exited 0 and its fix left
// special_small_blocks at 0). After recover --all the next run drops
// the night.
// Not parallel: recover --all (see TestRecoverRenamedDataset).
func TestRecoverRemovedDataset(t *testing.T) {
	pool := testPool(t, "recover-cr1", 12, "h1", "special", "s1")
	a := mkds(t, pool+"/a")
	b := mkds(t, pool+"/b")
	writeRandom(t, "/var/tmp/"+pool+"/mnt/a/a.bin", MiB)
	writeRandom(t, "/var/tmp/"+pool+"/mnt/b/b.bin", MiB)
	run(t, "zpool", "sync", pool)
	cfg := writeConfig(t, "name: "+a, "name: "+b)
	hook := windowHook(t, `[ "$2" = `+b+" ] || exit 0\nkill -9 $PPID\nsleep 1\n")
	if r := cliEnv(t, hook, nil, "--config", cfg, "--now", "run-once"); r.code != -1 {
		t.Fatalf("run-once was not killed (exit %d):\n%s", r.code, r.raw)
	}
	if h := human(t, "--config", cfg, "dataset", "remove", b); h.code != 0 {
		t.Fatalf("dataset remove: %s", h)
	}
	leftOpen(t, "after dataset remove", cfg, b)
	cli(t, nil, "--config", cfg, "--now", "run-once")
	leftOpen(t, "after the run", cfg, b)
	closeAll(t, cfg, b)
	r := cli(t, nil, "--config", cfg, "--now", "run-once")
	if r.code != 0 || r.find("unfinished night of a removed dataset: correction dropped") == nil {
		t.Errorf("run-once after recover --all: exit %d\n%s", r.code, r.raw)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cfg), "night-"+pool+".jsonl")); !os.IsNotExist(err) {
		t.Errorf("night state left after the correction was dropped: %v", err)
	}
}
