//go:build integration

package test

import (
	"crypto/rand"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/mover"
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
	cut := r.must(t, "not enough space: files stay on the SSD tonight")
	if cut.str("level") != "WARN" || cut.num("files") != 1 || !strings.Contains(cut.str("limits"), "quota of "+ds) {
		t.Errorf("cut: %v", cut)
	}
	if p := r.must(t, "plan"); p.str("skipped.no_space") != "1 (20M)" {
		t.Errorf("plan: %v", p)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"big.bin": onSSD, "new.bin": onHDD})

	// check notes the tight room (no inventory needed).
	c := cli(t, nil, "--config", cfg, "check")
	if !hasPrefixRecord(c, "little room: data shared with snapshots is stored twice when moved") {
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
	expectRecord(t, r, "pool has a checkpoint: skipped until it is discarded",
		"WARN", pool, "zpool checkpoint -d "+pool+"   # irreversible: no rewind after it")
	run(t, "zpool", "checkpoint", "-d", "-w", pool)

	// Removal of one special vdev, held by the tunable.
	const suspend = "/sys/module/zfs/parameters/zfs_removal_suspend_progress"
	if err := os.WriteFile(suspend, []byte("1"), 0o644); err != nil {
		t.Skipf("%s: %v", suspend, err)
	}
	t.Cleanup(func() { os.WriteFile(suspend, []byte("0"), 0o644) })
	run(t, "zpool", "remove", pool, dir+"/s1")
	h = human(t, "--config", cfg, "run-once", "--dry-run")
	if h.code != 0 || statusOf(t, h.stdout, ds) != "skipped: device removal running" {
		t.Errorf("dry run during removal: %s", h)
	}
	r = cli(t, nil, "--config", cfg, "check")
	expectRecord(t, r, "device removal running: pool skipped until done", "WARN", pool, "zpool status "+pool)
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

// Block-cloned files (cp --reflink) with the default clone_shared move
// are copied apart by the move; the plan, the run and check say so.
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
	cfg := config(t, ds, "")

	c := cli(t, nil, "--config", cfg, "check")
	if !hasPrefixRecord(c, mover.BcloneMsg) {
		t.Errorf("check: no bclone note:\n%s", c.raw)
	}
	r := runOnce(t, cfg)
	if p := r.must(t, "block clones will be copied apart"); p.str("bytes") != "16M" {
		t.Errorf("plan: %v", p)
	}
	if m := r.must(t, "block clones copied apart"); m.str("bytes") != "16M" {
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

// Block clones (cp --reflink) next to unshared files. With clone_shared
// skip the unshared files and the unshared blocks of partly cloned files
// move to the HDDs, the cloned blocks stay on the SSD and stay shared.
// zfs rewrite -C would skip every block in the 16 MiB range of the vdev
// that holds a clone (brt_maybe_exists), so the mover never passes it.
// With move (the default) every file moves, the clones copied apart.
func TestBlockClonedNeighbours(t *testing.T) {
	t.Parallel()
	if b, _ := os.ReadFile("/sys/module/zfs/parameters/zfs_bclone_enabled"); strings.TrimSpace(string(b)) != "1" {
		t.Skip("block cloning disabled")
	}
	bcloneused := func(t *testing.T) uint64 {
		v := strings.TrimSpace(run(t, "zpool", "get", "-Hp", "-o", "value", "bcloneused", itPool(t)))
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatalf("bcloneused %q: %v", v, err)
		}
		return n
	}
	// One after the other: bcloneused is the pool's.
	for _, mode := range []string{"skip", "move"} {
		t.Run(mode, func(t *testing.T) {
			ds, mp := dataset(t, "bcn-"+mode)
			for _, f := range []string{"f1.bin", "f2.bin", "f3.bin"} {
				writeRandom(t, mp+"/"+f, 512*1024)
			}
			writeRandom(t, mp+"/c.bin", 2*MiB)
			writeRandom(t, mp+"/d.bin", MiB)
			poolSync(t)
			before := bcloneused(t)
			run(t, "cp", "--reflink=always", mp+"/c.bin", mp+"/c2.bin")
			run(t, "cp", "--reflink=always", mp+"/d.bin", mp+"/d2.bin")
			// c.bin and c2.bin: the first block their own, the second shared.
			f, err := os.OpenFile(mp+"/c2.bin", os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, MiB)
			rand.Read(buf)
			if _, err := f.WriteAt(buf, 0); err != nil {
				t.Fatal(err)
			}
			f.Close()
			poolSync(t)
			time.Sleep(1100 * time.Millisecond)
			used := bcloneused(t)
			if used <= before {
				t.Fatalf("no block clone: bcloneused %d, before %d", used, before)
			}
			extra := ""
			if mode == "skip" {
				extra = "    rules:\n      clone_shared: skip\n"
			}
			cfg := config(t, ds, extra)

			r := runOnce(t, cfg)
			p := r.must(t, "plan")
			if strings.Contains(r.raw, mover.WhyNoEffect) {
				t.Errorf("no-effect check failed a file:\n%s", r.raw)
			}
			if mode == "skip" {
				if p.str("kept_shared.block_cloned") != "4 files (4M)" || p.str("skipped.block_cloned") != "2 (2M)" || p.num("move.files") != 5 {
					t.Errorf("plan: %v", p)
				}
				expectPlaces(t, placement(t, ds, mp), map[string]place{
					"f1.bin": onHDD, "f2.bin": onHDD, "f3.bin": onHDD, "c.bin": mixed, "c2.bin": mixed, "d.bin": onSSD, "d2.bin": onSSD,
				})
				if u := bcloneused(t); u != used {
					t.Errorf("bcloneused %d, before %d: the clone was copied apart", u, used)
				}
			} else {
				if p.get("kept_shared.block_cloned") != nil || p.get("skipped.block_cloned") != nil || p.num("move.files") != 7 {
					t.Errorf("plan: %v", p)
				}
				if c := r.must(t, "block clones will be copied apart"); c.str("bytes") != "4M" {
					t.Errorf("plan: %v", c)
				}
				if m := r.must(t, "block clones copied apart"); m.str("bytes") != "4M" {
					t.Errorf("moved: %v", m)
				}
				expectPlaces(t, placement(t, ds, mp), map[string]place{
					"f1.bin": onHDD, "f2.bin": onHDD, "f3.bin": onHDD, "c.bin": onHDD, "c2.bin": onHDD, "d.bin": onHDD, "d2.bin": onHDD,
				})
				poolSync(t)
				// At most: the skip run's dataset may still be freed.
				if u := bcloneused(t); u > before {
					t.Errorf("bcloneused %d, %d before the clones: not copied apart", u, before)
				}
				if out, err := exec.Command("cmp", mp+"/d.bin", mp+"/d2.bin").CombinedOutput(); err != nil {
					t.Errorf("contents differ: %s", out)
				}
			}

			// The next night has nothing left to move.
			r = runOnce(t, cfg)
			if n := r.must(t, "plan").num("move.files"); n != 0 {
				t.Errorf("second run plans %d files:\n%s", n, r.raw)
			}
		})
	}
}
