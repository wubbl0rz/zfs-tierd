//go:build integration

// Integration tests of the emergency run on throwaway pools
// tiertest-emg*: a small special vdev filled above emergency.start_at.
package test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// emgPool creates the throwaway pool tiertest-<name>: a 2 GiB HDD image
// and a special mirror of two 256 MiB images, mounted below
// /var/tmp/tiertest-<name>/mnt, destroyed when the test ends.
func emgPool(t *testing.T, name string) string {
	t.Helper()
	pool := throwawayPrefix + name
	assertThrowaway(t, pool)
	dir := "/var/tmp/" + pool
	destroyPool(t, pool)
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		destroyPool(t, pool)
		os.RemoveAll(dir)
	})
	run(t, "truncate", "-s", "2G", dir+"/h1")
	run(t, "truncate", "-s", "256M", dir+"/s1", dir+"/s2")
	run(t, "zpool", "create", "-f", "-o", "ashift=12", "-m", dir+"/mnt", pool, dir+"/h1", "special", "mirror", dir+"/s1", dir+"/s2")
	return pool
}

// specialFill returns the special class allocation of pool in percent of
// its data limit (size less the metadata reserve).
func specialFill(t *testing.T, pool string) float64 {
	t.Helper()
	out, err := exec.Command("zpool", "status", "-j", "--json-int", pool).Output()
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Pools map[string]struct {
			Special map[string]struct {
				Alloc uint64 `json:"alloc_space"`
				Total uint64 `json:"total_space"`
			} `json:"special"`
		} `json:"pools"`
	}
	if err := json.Unmarshal(out, &st); err != nil {
		t.Fatal(err)
	}
	reserve := 25.0
	if b, err := os.ReadFile("/sys/module/zfs/parameters/zfs_special_class_metadata_reserve_pct"); err == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64); err == nil {
			reserve = v
		}
	}
	var alloc, total uint64
	for _, v := range st.Pools[pool].Special {
		alloc += v.Alloc
		total += v.Total
	}
	return float64(alloc) * 100 / (float64(total) * (100 - reserve) / 100)
}

// fillSpecial writes 4 MiB files of random data into mp until the
// special class of pool is at least pct of its data limit.
func fillSpecial(t *testing.T, pool, mp string, pct float64) int {
	t.Helper()
	n := 0
	for specialFill(t, pool) < pct {
		for range 4 {
			writeRandom(t, filepath.Join(mp, fmt.Sprintf("f%03d.bin", n)), 4<<20)
			n++
		}
		run(t, "zpool", "sync", pool)
		if n > 200 {
			t.Fatalf("special vdev of %s not above %.0f%% after %d files: %.1f%%", pool, pct, n, specialFill(t, pool))
		}
	}
	return n
}

// emgConfig writes a config for ds with the schedule window three hours
// ahead and the emergency options.
func emgConfig(t *testing.T, ds, emergency string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	c := fmt.Sprintf("schedule: %q\nbatch:\n  max_bytes: 16M\n  max_seconds: 5\n  max_open_ratio: 1\n"+
		"emergency:\n%s\ndatasets:\n  - name: %s\n    ssd_value: 1M\n    rules:\n      min_age: 24h\n", schedule(false), emergency, ds)
	if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// emgState reads emergency.json next to cfg.
func emgState(t *testing.T, cfg string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(filepath.Dir(cfg), "emergency.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Runs []map[string]any `json:"runs"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st.Runs
}

// The daemon starts an emergency run outside the schedule window when the
// special vdev reached start_at, moves the oldest files until the fill is
// below stop_at, and keeps the cooldown.
func TestEmergencyDaemon(t *testing.T) {
	pool := emgPool(t, "emg")
	ds := mkds(t, pool+"/ds")
	mp := "/var/tmp/" + pool + "/mnt/ds"
	files := fillSpecial(t, pool, mp, 92)
	before := specialFill(t, pool)
	cfg := emgConfig(t, ds, "  start_at: 90%\n  stop_at: 75%\n  min_age: 0\n  cooldown: 1h")

	d := startDaemon(t, []string{"ZFS_TIERD_TEST_EMERGENCY_INTERVAL=1s"}, "--config", cfg)
	start := d.waitFor(t, "emergency run started: the SSD is filling up", "", time.Minute)
	if start.str("pool") != pool || start.str("level") != "WARN" || start.str("start_at") != "90%" || start.str("stop_at") != "75%" ||
		start.str("run") != "emergency" {
		t.Errorf("start: %v", start)
	}
	done := d.waitFor(t, "emergency run finished", "", 3*time.Minute)
	// One start line: the emergency run logs no "run started".
	if strings.Contains(d.output(), `"msg":"run started"`) || done.str("run") != "emergency" {
		t.Errorf("start lines or run kind:\n%s", d.output())
	}
	after := specialFill(t, pool)
	if done.str("outcome") != "done" || after >= 75 || after >= before {
		t.Errorf("done: %v; fill %.1f%% → %.1f%%", done, before, after)
	}
	t.Logf("fill %.1f%% → %.1f%%, %d files written, run: %v", before, after, files, done)
	// The oldest files moved, not everything: stop_at stops early.
	if md := d.find("mover done", ds); md == nil || md.str("enough") != "fill below stop_at" ||
		md.num("moved.files") == 0 || md.num("moved.files") >= files {
		t.Errorf("mover done: %v (files %d)", md, files)
	}
	// Cooldown: no second run although the checks go on.
	time.Sleep(4 * time.Second)
	n := strings.Count(d.output(), `"msg":"emergency run started`)
	if n != 1 {
		t.Errorf("%d emergency runs", n)
	}
	runs := emgState(t, cfg)
	if len(runs) != 1 || runs[0]["pool"] != pool || runs[0]["outcome"] != "done" {
		t.Errorf("state: %v", runs)
	}
	// Windows closed, the dataset's rule back.
	if v, src := prop(t, ds, "special_small_blocks"); v != "1048576" || src != "local" {
		t.Errorf("special_small_blocks %s %s", v, src)
	}
	d.signal(t, os.Interrupt)
	if code := d.wait(t, time.Minute); code != 0 {
		t.Errorf("daemon exit %d", code)
	}
}

// A snapshot holds the blocks: moving does not lower the fill, the run
// stops after a few batches with the cause, the outcome is stored, and
// check reports it (run-once --emergency).
func TestEmergencyNoProgress(t *testing.T) {
	t.Parallel()
	pool := emgPool(t, "emg-snap")
	ds := mkds(t, pool+"/ds")
	mp := "/var/tmp/" + pool + "/mnt/ds"
	fillSpecial(t, pool, mp, 85)
	run(t, "zfs", "snapshot", ds+"@hold")
	cfg := emgConfig(t, ds, "  min_age: 0")

	// run-once --dry-run --emergency previews the run and changes nothing.
	before := specialFill(t, pool)
	r := cli(t, nil, "--config", cfg, "run-once", "--dry-run", "--emergency")
	if r.code != 0 || r.find("emergency run preview") == nil {
		t.Fatalf("--dry-run --emergency exit %d:\n%s", r.code, r.raw)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cfg), "emergency.json")); err == nil {
		t.Error("dry run wrote the emergency state")
	}

	r = cli(t, nil, "--config", cfg, "run-once", "--emergency")
	if r.code != 0 {
		t.Fatalf("run-once --emergency exit %d:\n%s", r.code, r.raw)
	}
	w := r.must(t, "emergency run stopped: the SSD fill does not drop")
	if w.str("level") != "WARN" || !strings.Contains(w.str("usedbysnapshots"), ds+": ") || w.str("snapshot_shared") != ds+": move" {
		t.Errorf("no progress: %v", w)
	}
	if done := r.must(t, "emergency run finished"); done.str("outcome") != "no_progress" {
		t.Errorf("done: %v", done)
	}
	if md := r.must(t, "mover done"); md.str("enough") != "no progress: the SSD fill does not drop" {
		t.Errorf("mover done: %v", md)
	}
	t.Logf("no progress: %v", w)
	if after := specialFill(t, pool); after < before-1 {
		t.Errorf("fill dropped %.1f%% → %.1f%% with the snapshot", before, after)
	}
	if runs := emgState(t, cfg); len(runs) != 1 || runs[0]["outcome"] != "no_progress" {
		t.Errorf("state: %v", runs)
	}
	c := cli(t, nil, "--config", cfg, "check")
	rec := c.find("last emergency run freed no SSD space")
	if rec == nil || rec.str("level") != "WARN" || rec.str("scope") != pool {
		t.Errorf("check:\n%s", c.raw)
	}

	// Below stop_at: nothing to do.
	run(t, "zfs", "destroy", ds+"@hold")
	r = cli(t, nil, "--config", cfg, "--now", "run-once", "--min-age", "0")
	if r.code != 0 {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	// That run freed space: the warning is not true any more.
	if c := cli(t, nil, "--config", cfg, "check"); c.find("last emergency run freed no SSD space") != nil {
		t.Errorf("check after a run that freed space:\n%s", c.raw)
	}
	r = cli(t, nil, "--config", cfg, "run-once", "--emergency")
	if r.code != 0 || r.find("SSD fill below emergency.stop_at: nothing to do") == nil ||
		r.find("emergency run started: the SSD is filling up") != nil {
		t.Errorf("below stop_at: exit %d\n%s", r.code, r.raw)
	}
}

// The correction run after a move brings back what was written in its
// window: with more of it than the SSD has room for, it stops at the
// data limit with a warning and counts only the files it rewrote before
// (one may straddle the limit).
func TestCorrectionStopsAtDataLimit(t *testing.T) {
	t.Parallel()
	pool := emgPool(t, "emg-cut")
	ds := mkds(t, pool+"/ds")
	mp := "/var/tmp/" + pool + "/mnt/ds"
	writeRandom(t, mp+"/cold.bin", 2*MiB)
	fillSpecial(t, pool, mp+"/fill", 80)
	cfg := emgConfig(t, ds, "  enabled: false")
	// 40 MiB written in the window, once.
	marker := filepath.Join(t.TempDir(), "written")
	hook := rewriteHook(t, fmt.Sprintf(`[ -e %[1]q ] && exit 0
touch %[1]q
mkdir -p %[2]q
for i in $(seq 10 49); do head -c 1048576 /dev/urandom > %[2]q/w$i.bin; done
`, marker, mp+"/hot"))

	r := cliEnv(t, []string{hook, shortCtimeTolerance}, nil, "--config", cfg, "move", "--to", "hdd", "--yes", mp+"/cold.bin")
	w := r.must(t, "SSD reached its data limit: correction run stopped")
	back := r.must(t, "mover done").num("to_ssd.files")
	if w.str("level") != "WARN" || w.num("files_left") < 1 || back+w.num("files_left") != 40 {
		t.Errorf("back %d, warning %v\n%s", back, w, r.raw)
	}
	withSSD := 0
	for p, pl := range placementPool(t, pool, ds, mp) {
		if strings.HasPrefix(p, "hot/") && pl != onHDD {
			withSSD++
		}
	}
	if withSSD < back {
		t.Errorf("%d files counted back to the SSD, %d have SSD blocks", back, withSSD)
	}
	t.Logf("back %d, with SSD blocks %d, fill %.1f%%", back, withSSD, specialFill(t, pool))
}
