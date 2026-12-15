//go:build integration

// Integration tests of the pool health gate and the zfs
// rewrite safety rules on throwaway pools tiertest-<name>.
package test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const scanSuspend = "/sys/module/zfs/parameters/zfs_scan_suspend_progress"

// suspendScans holds every scrub and resilver of the host without
// progress until the test ends (the module tunable made for the ZFS test
// suite; there is no zinject or dm-delay on the dev VM). It is global,
// so the test is skipped while another pool scans.
func suspendScans(t *testing.T, own string) {
	t.Helper()
	out, err := exec.Command("zpool", "status", "-j", "--json-int").Output()
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Pools map[string]struct {
			ScanStats *struct {
				State string `json:"state"`
			} `json:"scan_stats"`
		} `json:"pools"`
	}
	if err := json.Unmarshal(out, &st); err != nil {
		t.Fatal(err)
	}
	for name, p := range st.Pools {
		if name != own && p.ScanStats != nil && p.ScanStats.State == "SCANNING" {
			t.Skipf("pool %s is scanning; not touching %s", name, scanSuspend)
		}
	}
	old, err := os.ReadFile(scanSuspend)
	if err != nil {
		t.Skipf("no %s: %v", scanSuspend, err)
	}
	if err := os.WriteFile(scanSuspend, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.WriteFile(scanSuspend, []byte(strings.TrimSpace(string(old))), 0o644) })
}

// statusOf returns the STATUS cell(s) of dataset ds in a dry-run or
// run-once table.
func statusOf(t *testing.T, out, ds string) string {
	t.Helper()
	for _, r := range tableRows(t, out, "DATASET ") {
		if len(r) > 0 && r[0] == ds {
			// The status is the text after the last number column; the
			// skip statuses have spaces ("skipped: scrub running").
			for i, c := range r {
				if strings.HasSuffix(c, ":") || c == "ready" || c == "done" || c == "failed" {
					return strings.Join(r[i:], " ")
				}
			}
			return r[len(r)-1]
		}
	}
	t.Fatalf("no row %s in:\n%s", ds, out)
	return ""
}

// A scrub, a resilver, an offline disk and new checksum errors make the
// mover leave the pool alone (exit 0, files stay); check warns; after
// zpool clear the pool runs again.
//
// Parallel although it holds every scan of the host (suspendScans): no
// other parallel test scrubs or resilvers.
func TestHealthGate(t *testing.T) {
	t.Parallel()
	pool := testPool(t, "health", 12, "mirror", "h1", "h2", "special", "mirror", "s1", "s2")
	dir := "/var/tmp/" + pool
	ds := mkds(t, pool+"/ds")
	mp := dir + "/mnt/ds"
	for _, f := range []string{"a.bin", "b.bin"} {
		writeRandom(t, mp+"/"+f, 8*MiB)
	}
	run(t, "zpool", "sync", pool)
	cfg := writeConfig(t, "name: "+ds)
	state := filepath.Join(filepath.Dir(cfg), "pool-health.json")
	onSSDAll := map[string]place{"a.bin": onSSD, "b.bin": onSSD}

	// Scrub running.
	suspendScans(t, pool)
	run(t, "zpool", "scrub", pool)
	t.Cleanup(func() { exec.Command("zpool", "scrub", "-s", pool).Run() })
	h := human(t, "--config", cfg, "dry-run")
	if h.code != 0 || statusOf(t, h.stdout, ds) != "skipped: scrub running" {
		t.Errorf("dry-run during scrub: %s", h)
	}
	h = human(t, "--config", cfg, "--now", "run-once")
	if h.code != 0 || statusOf(t, h.stdout, ds) != "skipped: scrub running" || !strings.Contains(h.stderr, "pool skipped tonight") {
		t.Errorf("run-once during scrub: %s", h)
	}
	if _, err := os.Stat(state); err == nil {
		t.Error("a skipped run saved the baseline")
	}
	r := cli(t, nil, "--config", cfg, "check")
	expectRecord(t, r, "a scrub is running: the mover leaves the pool alone until it is done", "WARN", pool,
		"zpool status "+pool+"   # the mover waits for the next night after it is done")
	expectPlaces(t, placementPool(t, pool, ds, mp), onSSDAll)
	// A paused scrub does no I/O: the pool is fine.
	run(t, "zpool", "scrub", "-p", pool)
	h = human(t, "--config", cfg, "dry-run")
	if h.code != 0 || statusOf(t, h.stdout, ds) != "ready" {
		t.Errorf("dry-run with a paused scrub: %s", h)
	}
	run(t, "zpool", "scrub", "-s", pool)

	// Degraded: one side of the data mirror offline.
	run(t, "zpool", "offline", pool, dir+"/h2")
	// Data the offline side misses (the pool root writes to the HDDs),
	// so that zpool online starts a resilver.
	writeRandom(t, dir+"/mnt/root.bin", 4*MiB)
	run(t, "zpool", "sync", pool)
	h = human(t, "--config", cfg, "--now", "run-once")
	if h.code != 0 || statusOf(t, h.stdout, ds) != "skipped: pool DEGRADED" {
		t.Errorf("run-once degraded: %s", h)
	}
	r = cli(t, nil, "--config", cfg, "check")
	expectRecord(t, r, "pool is DEGRADED: the mover leaves it alone until it is ONLINE again", "WARN", pool, "zpool status -v "+pool)
	expectPlaces(t, placementPool(t, pool, ds, mp), onSSDAll)

	// Resilver running after zpool online (held by the tunable).
	run(t, "zpool", "online", pool, dir+"/h2")
	h = human(t, "--config", cfg, "--now", "run-once")
	if h.code != 0 || statusOf(t, h.stdout, ds) != "skipped: resilver running" {
		t.Errorf("run-once during resilver: %s", h)
	}
	os.WriteFile(scanSuspend, []byte("0"), 0o644)
	run(t, "zpool", "wait", "-t", "resilver", pool)
	run(t, "zpool", "clear", pool)

	// Healthy: the run moves and stores the baseline.
	h = human(t, "--config", cfg, "--now", "run-once")
	if h.code != 0 || statusOf(t, h.stdout, ds) != "done" {
		t.Fatalf("healthy run: %s", h)
	}
	if b, err := os.ReadFile(state); err != nil || !strings.Contains(string(b), `"checksum": 0`) {
		t.Fatalf("baseline: %v\n%s", err, b)
	}
	expectPlaces(t, placementPool(t, pool, ds, mp), map[string]place{"a.bin": onHDD, "b.bin": onHDD})

	// New checksum errors: overwrite most of one side of the data
	// mirror (not the labels) and scrub; the scrub repairs from the
	// other side and counts the errors.
	img, err := os.OpenFile(dir+"/h2", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	junk := make([]byte, MiB)
	for i := range junk {
		junk[i] = byte(i*7 + 3)
	}
	for off := int64(4 * MiB); off < 248*MiB; off += MiB {
		if _, err := img.WriteAt(junk, off); err != nil {
			t.Fatal(err)
		}
	}
	img.Close()
	run(t, "zpool", "scrub", "-w", pool)
	writeRandom(t, mp+"/c.bin", 4*MiB)
	run(t, "zpool", "sync", pool)
	h = human(t, "--config", cfg, "--now", "run-once")
	if h.code != 0 || statusOf(t, h.stdout, ds) != "skipped: new pool errors" ||
		!strings.Contains(h.stderr, "zpool clear "+pool) {
		t.Errorf("run-once with new errors: %s", h)
	}
	r = cli(t, nil, "--config", cfg, "check")
	found := false
	for _, rec := range r.logs {
		if strings.HasPrefix(rec.msg(), "pool has errors (mirror-0/h2 checksum") && strings.Contains(rec.msg(), "they went up since the last run") &&
			rec.str("level") == "WARN" {
			found = true
		}
	}
	if !found {
		t.Errorf("check: no pool error warning:\n%s", r.raw)
	}
	expectPlaces(t, placementPool(t, pool, ds, mp), map[string]place{"c.bin": onSSD})

	// zpool clear: the next run moves again.
	run(t, "zpool", "clear", pool)
	h = human(t, "--config", cfg, "--now", "run-once")
	if h.code != 0 || statusOf(t, h.stdout, ds) != "done" {
		t.Errorf("run after zpool clear: %s", h)
	}
	expectPlaces(t, placementPool(t, pool, ds, mp), map[string]place{"c.bin": onHDD})
}

// The known zfs rewrite bugs (measured on ZFS 2.4.4):
// check reports a dataset with a nopwrite checksum, a member with dedup
// and an encrypted member with physical: on as errors; the mover refuses
// the root (failed, exit 1) or leaves the member out.
func TestRewriteSafety(t *testing.T) {
	pool := testPool(t, "safety", 12, "h1", "special", "mirror", "s1", "s2")
	dir := "/var/tmp/" + pool
	nop := mkds(t, pool+"/nop", "checksum=sha256", "compression=lz4")
	tree := mkds(t, pool+"/tree")
	// Children without special_small_blocks inherit it: tree members.
	mkds(t, tree+"/dd", "dedup=on", "special_small_blocks=")
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte(strings.Repeat("ab", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	mkds(t, tree+"/enc", "encryption=on", "keyformat=hex", "keylocation=file://"+keyFile, "special_small_blocks=")
	for _, f := range []string{dir + "/mnt/nop/a.bin", dir + "/mnt/tree/a.bin", dir + "/mnt/tree/dd/a.bin", dir + "/mnt/tree/enc/a.bin"} {
		writeRandom(t, f, 4*MiB)
	}
	run(t, "zpool", "sync", pool)

	// physical: auto. nop: error; dd: error naming the member; enc: note.
	cfg := writeConfig(t, "name: "+nop, "name: "+tree)
	r := cli(t, nil, "--config", cfg, "check")
	if r.code != 1 {
		t.Errorf("check exit %d", r.code)
	}
	expectRecord(t, r, "zfs rewrite has no effect on "+nop+": checksum=sha256 with compression=lz4 lets ZFS skip unchanged blocks "+
		"(nopwrite, OpenZFS #19372); the mover cannot move its files", "ERROR", nop,
		"zfs set checksum=on "+nop+"   # affects only blocks written afterwards; zfs rewrite counts, so the mover moves the existing files then")
	expectRecord(t, r, "zfs rewrite has no effect on "+tree+"/dd: with dedup=on rewritten blocks stay where they are "+
		"(OpenZFS PR #19389); the mover cannot move its files", "ERROR", tree,
		"zfs set dedup=off "+tree+"/dd   # affects only blocks written afterwards; zfs rewrite counts, so the mover moves the existing files then (they lose deduplication)")
	note := r.find("encrypted, moved without -P: " + tree + "/enc. zfs rewrite -P on an encrypted dataset breaks raw incremental sends on this ZFS " +
		"(the replica cannot be mounted, OpenZFS #19366, fixed in no release yet); without -P, replicas fed by incremental zfs send receive the moved data again")
	if note == nil || note.str("level") != "INFO" {
		t.Errorf("no encryption note:\n%s", r.raw)
	}

	h := human(t, "--config", cfg, "--now", "run-once")
	if h.code != 1 || statusOf(t, h.stdout, nop) != "failed" || statusOf(t, h.stdout, tree) != "done" {
		t.Errorf("run-once: %s", h)
	}
	expectPlaces(t, placementPool(t, pool, nop, dir+"/mnt/nop"), map[string]place{"a.bin": onSSD})
	expectPlaces(t, placementPool(t, pool, tree, dir+"/mnt/tree"), map[string]place{"a.bin": onHDD})
	expectPlaces(t, placementPool(t, pool, tree+"/dd", dir+"/mnt/tree/dd"), map[string]place{"a.bin": onSSD})
	// Encrypted member: moved, without -P.
	expectPlaces(t, placementPool(t, pool, tree+"/enc", dir+"/mnt/tree/enc"), map[string]place{"a.bin": onHDD})

	// physical: on refuses the encrypted member.
	writeRandom(t, dir+"/mnt/tree/enc/b.bin", 4*MiB)
	run(t, "zpool", "sync", pool)
	on := filepath.Join(t.TempDir(), "on.yaml")
	b, _ := os.ReadFile(cfg)
	os.WriteFile(on, []byte(strings.Replace(string(b), "datasets:\n", "rewrite_flags:\n  physical: on\ndatasets:\n", 1)), 0o644)
	r = cli(t, nil, "--config", on, "check")
	expectRecord(t, r, tree+"/enc is encrypted and rewrite_flags.physical is on: zfs rewrite -P on an encrypted dataset breaks raw incremental "+
		"sends on this ZFS (the replica cannot be mounted, OpenZFS #19366, fixed in no release yet), so the mover refuses it", "ERROR", tree,
		"set rewrite_flags.physical: auto in the config   # encrypted datasets are then moved without -P")
	r = cli(t, nil, "--config", on, "--now", "run-once")
	skipped := false
	for _, rec := range r.logs {
		if rec.msg() == "tree member skipped" && rec.str("member") == tree+"/enc" && rec.str("reason") == "encrypted, and rewrite_flags.physical is on" {
			skipped = true
		}
	}
	if !skipped {
		t.Errorf("run-once with physical on: encrypted member not refused:\n%s", r.raw)
	}
	expectPlaces(t, placementPool(t, pool, tree+"/enc", dir+"/mnt/tree/enc"), map[string]place{"b.bin": onSSD})

	// setup hides the nopwrite dataset with the reason.
	setupCfg := filepath.Join(t.TempDir(), "setup.yaml")
	h = human(t, "--config", setupCfg, "setup", "--yes")
	if !strings.Contains(h.stdout+h.stderr, nop) || !strings.Contains(h.stdout+h.stderr, "checksum=sha256 with compression: zfs rewrite has no effect (nopwrite)") {
		t.Errorf("setup: %s", h)
	}
}
