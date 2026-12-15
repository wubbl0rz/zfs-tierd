//go:build integration

package test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Moving data shared with snapshots stores it a second
// time; under a quota that would end in "Disk quota exceeded" for the
// applications (and for zfs rewrite). The space guard leaves the file
// that does not fit on the SSD and warns; a file without snapshot
// blocks still moves.
func TestSpaceGuardQuota(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "quota", "-o", "quota=45M")
	writeRandom(t, mp+"/big.bin", 20*MiB)
	poolSync(t)
	run(t, "zfs", "snapshot", ds+"@a")
	run(t, "zfs", "snapshot", ds+"@b")
	writeRandom(t, mp+"/new.bin", 4*MiB) // after the snapshots: no growth
	poolSync(t)
	cfg := config(t, ds, "")

	r := runOnce(t, cfg)
	if strings.Contains(r.raw, "quota exceeded") {
		t.Errorf("quota exceeded:\n%s", r.raw)
	}
	cut := r.must(t, "not enough space to move everything: moving data shared with snapshots or block clones stores it a "+
		"second time (the old copy stays until the snapshots are destroyed); files that do not fit stay on the SSD tonight")
	if cut.str("level") != "WARN" || cut.num("files") != 1 || !strings.Contains(cut.str("limits"), "quota of "+ds) {
		t.Errorf("cut: %v", cut)
	}
	if p := r.must(t, "plan"); p.str("skipped.no_space") != "1 (20.0 MiB)" {
		t.Errorf("plan: %v", p)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"big.bin": onSSD, "new.bin": onHDD})

	// check notes the tight room (no inventory needed).
	c := cli(t, nil, "--config", cfg, "check")
	if !hasPrefixRecord(c, "space guard: moving data shared with snapshots stores it a second time, and this tree member has "+
		"less room than it references; the mover moves only what fits and warns when it leaves files on the SSD") {
		t.Errorf("check: no space note:\n%s", c.raw)
	}

	// Snapshots gone: it moves.
	run(t, "zfs", "destroy", ds+"@a,b")
	r = runOnce(t, cfg)
	if r.find("plan").str("skipped.no_space") != "" {
		t.Errorf("still cut:\n%s", r.raw)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"big.bin": onHDD, "new.bin": onHDD})
}

// With a pool checkpoint nothing the mover frees is freed:
// the pool is skipped; check warns with the fix. A
// running device removal holds the mover too; afterwards the blocks that
// still name the removed special vdev count as SSD blocks (its class is
// kept in its top-level ZAP, zpool remove copies within the class) and
// move.
//
// Parallel although it sets a module tunable: zfs_removal_suspend_progress
// only holds device removals, and no other parallel test removes a vdev.
func TestCheckpointAndRemoval(t *testing.T) {
	t.Parallel()
	pool := testPool(t, "gate", 12, "h1", "special", "s1", "s2")
	dir := "/var/tmp/" + pool
	ds := mkds(t, pool+"/ds")
	mp := dir + "/mnt/ds"
	writeRandom(t, mp+"/a.bin", 16*MiB)
	run(t, "zpool", "sync", pool)
	cfg := writeConfig(t, "name: "+ds)

	run(t, "zpool", "checkpoint", pool)
	h := human(t, "--config", cfg, "--now", "run-once")
	if h.code != 0 || statusOf(t, h.stdout, ds) != "skipped: pool checkpoint exists" ||
		!strings.Contains(h.stderr, "zpool checkpoint -d "+pool) {
		t.Errorf("run-once with checkpoint: %s", h)
	}
	r := cli(t, nil, "--config", cfg, "check")
	expectRecord(t, r, "pool has a checkpoint: blocks the mover moves stay on the SSD as well until it is discarded, so the mover leaves the pool alone",
		"WARN", pool, "zpool checkpoint -d "+pool+"   # discard it (often forgotten after an upgrade); the mover skips the pool until then")
	run(t, "zpool", "checkpoint", "-d", "-w", pool)

	// Removal of one special vdev, held by the tunable.
	const suspend = "/sys/module/zfs/parameters/zfs_removal_suspend_progress"
	if err := os.WriteFile(suspend, []byte("1"), 0o644); err != nil {
		t.Skipf("%s: %v", suspend, err)
	}
	t.Cleanup(func() { os.WriteFile(suspend, []byte("0"), 0o644) })
	run(t, "zpool", "remove", pool, dir+"/s1")
	h = human(t, "--config", cfg, "dry-run")
	if h.code != 0 || statusOf(t, h.stdout, ds) != "skipped: device removal running" {
		t.Errorf("dry-run during removal: %s", h)
	}
	r = cli(t, nil, "--config", cfg, "check")
	expectRecord(t, r, "a device removal (zpool remove) is running: the mover leaves the pool alone until it is done",
		"WARN", pool, "zpool status "+pool+"   # the mover waits for the next night after it is done")
	os.WriteFile(suspend, []byte("0"), 0o644)
	run(t, "zpool", "wait", "-t", "remove", pool)

	if pl := placementPool(t, pool, ds, mp); pl["a.bin"] != onSSD {
		t.Fatalf("a.bin after the removal: %s", pl["a.bin"])
	}
	r = cli(t, nil, "--config", cfg, "--now", "run-once")
	if r.code != 0 || strings.Contains(r.raw, "removed") {
		t.Fatalf("run-once: %s", r.raw)
	}
	if p := r.must(t, "plan"); p.num("move.files") != 1 {
		t.Errorf("plan: %v", p)
	}
	if pl := placementPool(t, pool, ds, mp); pl["a.bin"] != onHDD {
		t.Errorf("a.bin: %s", pl["a.bin"])
	}
}

// Block-cloned files (cp --reflink) without -C are copied
// apart by the move; the plan, the run and check say so.
func TestBlockCloned(t *testing.T) {
	t.Parallel()
	if b, _ := os.ReadFile("/sys/module/zfs/parameters/zfs_bclone_enabled"); strings.TrimSpace(string(b)) != "1" {
		t.Skip("block cloning disabled")
	}
	ds, mp := dataset(t, "bclone")
	writeRandom(t, mp+"/a.bin", 8*MiB)
	poolSync(t)
	run(t, "cp", "--reflink=always", mp+"/a.bin", mp+"/b.bin")
	poolSync(t)
	cfg := config(t, ds, "rewrite_flags:\n  skip_cloned: off\n")

	c := cli(t, nil, "--config", cfg, "check")
	if !hasPrefixRecord(c, "pool has block-cloned data (cp --reflink=auto is the default of coreutils 9): zfs rewrite without -C copies "+
		"clones in tiered datasets apart; a copy into an untiered dataset keeps its blocks on the SSD for good, the mover never moves it") {
		t.Errorf("check: no bclone note:\n%s", c.raw)
	}
	r := runOnce(t, cfg)
	if p := r.must(t, "block-cloned data will be copied apart: zfs rewrite without -C stores each clone separately on the HDDs"); p.str("bytes") != "16.0 MiB" {
		t.Errorf("plan: %v", p)
	}
	if m := r.must(t, "block-cloned data were copied apart (now stored separately on the HDDs)"); m.str("bytes") != "16.0 MiB" {
		t.Errorf("moved: %v", m)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"a.bin": onHDD, "b.bin": onHDD})
	if out, err := exec.Command("cmp", mp+"/a.bin", mp+"/b.bin").CombinedOutput(); err != nil {
		t.Errorf("contents differ: %s", out)
	}
}

// hasPrefixRecord reports whether a record's message starts with prefix
// (check appends the attributes of notes to the message).
func hasPrefixRecord(r result, prefix string) bool {
	for _, l := range r.logs {
		if strings.HasPrefix(l.msg(), prefix) {
			return true
		}
	}
	return false
}
