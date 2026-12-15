//go:build integration

package test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/rewrite"
)

// physicalCalls counts the rewrite hook calls (lines "path flags offset
// length", flags in hex) for a path ending in suffix with -P set. The
// other bits depend on the kernel module (-C from 2.4.5).
func physicalCalls(calls, suffix string) int {
	n := 0
	for _, l := range strings.Split(calls, "\n") {
		f := strings.Fields(l)
		if len(f) < 2 || !strings.HasSuffix(f[0], suffix) {
			continue
		}
		if v, err := strconv.ParseUint(f[1], 16, 64); err == nil && v&rewrite.FlagPhysical != 0 {
			n++
		}
	}
	return n
}

// sendRecv pipes `zfs send <send...>` into `zfs recv <recv...>`.
func sendRecv(t *testing.T, send, recv []string) {
	t.Helper()
	cmd := fmt.Sprintf("zfs send %s | zfs recv %s", strings.Join(send, " "), strings.Join(recv, " "))
	if out, err := exec.Command("sh", "-c", cmd).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", cmd, err, out)
	}
}

// The after-check (OpenZFS #19368): a file appended to while it is rewritten
// with -P – by a writer the open-file detection cannot see, here the
// rewrite test hook, which runs between opening the file and the ioctl –
// is rewritten again without -P on the same fd, and the next incremental
// send carries the appended data: a replica received from it has the
// same contents.
func TestChangedDuringPhysicalRewrite(t *testing.T) {
	pool := testPool(t, "opte", 12, "h1", "special", "mirror", "s1", "s2")
	if v := strings.TrimSpace(run(t, "zpool", "get", "-H", "-o", "value", "feature@physical_rewrite", pool)); v != "enabled" && v != "active" {
		t.Skipf("physical_rewrite is %s", v)
	}
	replica := testPool(t, "opterecv", 12, "h1")
	ds := mkds(t, pool+"/data")
	mp := "/var/tmp/" + pool + "/mnt/data"
	writeRandom(t, mp+"/grow.bin", 8*MiB)
	writeRandom(t, mp+"/other.bin", 4*MiB)
	poolSync(t)
	run(t, "zfs", "snapshot", ds+"@1")
	sendRecv(t, []string{ds + "@1"}, []string{replica + "/data"})

	calls := filepath.Join(t.TempDir(), "calls")
	// The appender: at the first rewrite of grow.bin with -P (flags 1,
	// or 5 with -C on a 2.4.5 module), 3 MiB are appended.
	hook := rewriteHook(t, fmt.Sprintf(`echo "$*" >> %[1]q
case "$1:$2" in
*/grow.bin:1|*/grow.bin:5)
	if [ ! -e %[1]q.done ]; then
		touch %[1]q.done
		head -c 3145728 /dev/urandom >> "$1"
	fi ;;
esac
`, calls))
	r := cliEnv(t, []string{hook}, nil, "--config", writeConfig(t, "name: "+ds), "--now", "run-once")
	if r.code != 0 {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	info := r.must(t, mover.UnphysicalMsg)
	if info.str("level") != "INFO" || info.num("files") != 1 || !strings.Contains(fmt.Sprint(info.get("first")), "grow.bin") {
		t.Errorf("unphysical log: %v", info)
	}
	b, _ := os.ReadFile(calls)
	if n := physicalCalls(string(b), "/grow.bin"); n != 1 {
		t.Errorf("rewrites of grow.bin with -P: %d, want 1:\n%s", n, b)
	}
	if fi, err := os.Stat(mp + "/grow.bin"); err != nil || fi.Size() != 11*MiB {
		t.Fatalf("grow.bin: %v %v", fi, err)
	}

	// The incremental send carries everything: same contents on the
	// replica.
	poolSync(t)
	run(t, "zfs", "snapshot", ds+"@2")
	sendRecv(t, []string{"-i", "@1", ds + "@2"}, []string{"-F", replica + "/data"})
	rmp := "/var/tmp/" + replica + "/mnt/data"
	for _, f := range []string{"grow.bin", "other.bin"} {
		if a, b := sha(t, mp+"/"+f), sha(t, rmp+"/"+f); a != b {
			t.Errorf("%s: replica differs after the incremental send (%s vs %s)", f, a, b)
		}
	}
}

// A zfs receive target inside a tiered tree is skipped
// (check and run-once warn with the fix), so the next incremental
// receive still works.
func TestReplicationTargetInTree(t *testing.T) {
	t.Parallel()
	pool := testPool(t, "repl", 12, "h1", "special", "mirror", "s1", "s2")
	src := mkds(t, pool+"/src")
	tier := mkds(t, pool+"/tier")
	srcMp := "/var/tmp/" + pool + "/mnt/src"
	tierMp := "/var/tmp/" + pool + "/mnt/tier"
	writeRandom(t, srcMp+"/a.bin", 4*MiB)
	writeRandom(t, tierMp+"/own.bin", 2*MiB)
	run(t, "zfs", "snapshot", src+"@1")
	// The receive creates the filesystem later than the snapshot
	// (creation is in seconds).
	time.Sleep(1100 * time.Millisecond)
	rep := tier + "/rep"
	sendRecv(t, []string{src + "@1"}, []string{rep})
	if _, s := prop(t, rep, "special_small_blocks"); s != "inherited from "+tier {
		t.Fatalf("receive target not in the tree: %s", s)
	}

	cfg := writeConfig(t, "name: "+tier)
	c := cli(t, nil, "--config", cfg, "check")
	msg := "tree member " + rep + " is replication target: created by zfs receive (snapshot " + rep + "@1 is older than the filesystem) and nothing changed since its newest snapshot; " +
		"zfs rewrite would break the next incremental receive, the mover skips it"
	w := c.must(t, msg)
	if w.str("level") != "INFO" || w.str("fix") != "move the replication target outside the tiered tree, or: zfs set special_small_blocks=0 "+rep {
		t.Errorf("check: %v", w)
	}
	h := human(t, "--config", cfg, "check")
	if !strings.Contains(h.stdout, "zfs set special_small_blocks=0 "+rep) {
		t.Errorf("human check:\n%s", h)
	}

	r := runOnce(t, cfg)
	var skipped record
	for _, l := range r.logs {
		if l.msg() == "tree member skipped" && l.str("member") == rep {
			skipped = l
		}
	}
	if skipped == nil || skipped.str("level") != "INFO" || !strings.HasPrefix(skipped.str("reason"), "replication target: created by zfs receive") ||
		skipped.str("fix") != "move the replication target outside the tiered tree, or: zfs set special_small_blocks=0 "+rep {
		t.Errorf("run-once: %v\n%s", skipped, r.raw)
	}
	expectPlaces(t, placementPool(t, pool, tier, tierMp), map[string]place{"own.bin": onHDD})

	// The next incremental receive (no -F) works. (Before anything here
	// reads the replica's directories: atime updates modify it too.)
	writeRandom(t, srcMp+"/b.bin", 2*MiB)
	run(t, "zfs", "snapshot", src+"@2")
	sendRecv(t, []string{"-i", "@1", src + "@2"}, []string{rep})
	if sha(t, srcMp+"/b.bin") != sha(t, tierMp+"/rep/b.bin") {
		t.Error("b.bin differs after the incremental receive")
	}
	expectPlaces(t, placementPool(t, pool, rep, tierMp+"/rep"), map[string]place{"a.bin": onSSD, "b.bin": onSSD})
}

// With a PATH without zpool (cron:
// PATH=/usr/bin:/bin on a system without /usr/bin/zpool) the rewrite
// child finds zpool like the parent (/usr/sbin, /sbin): the zpool sync
// before the rewrite without -P after a race works, the change reaches
// the next incremental send.
func TestRaceRedoWithoutZpoolInPATH(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "redopath")
	if v := strings.TrimSpace(run(t, "zpool", "get", "-H", "-o", "value", "feature@physical_rewrite", itPool(t))); v != "enabled" && v != "active" {
		t.Skipf("physical_rewrite is %s", v)
	}
	writeRandom(t, mp+"/grow.bin", 8*MiB)
	poolSync(t)
	marker := filepath.Join(t.TempDir(), "appended")
	// Absolute paths: the PATH below is an empty directory.
	hook := rewriteHook(t, fmt.Sprintf(`case "$1:$2" in
*/grow.bin:1|*/grow.bin:5)
	if [ ! -e %[1]q ]; then
		/usr/bin/touch %[1]q
		/usr/bin/head -c 1048576 /dev/urandom >> "$1"
	fi ;;
esac
`, marker))
	r := cliEnv(t, []string{hook, "PATH=" + t.TempDir()}, nil, "--config", config(t, ds, ""), "--now", "run-once")
	if r.code != 0 || r.find(mover.RedoFailedMsg) != nil {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	for _, rec := range r.logs {
		if l := rec.str("level"); l == "ERROR" || (l == "WARN" && strings.Contains(rec.msg(), "without -P")) {
			t.Errorf("%s: %s", l, rec.msg())
		}
	}
	if info := r.must(t, mover.UnphysicalMsg); info.num("files") != 1 {
		t.Errorf("unphysical log: %v", info)
	}
	expectClosed(t, ds)
}
