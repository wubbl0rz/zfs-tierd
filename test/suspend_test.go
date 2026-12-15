//go:build integration

package test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// poolState returns the health column of zpool list ("" if not imported).
func poolState(pool string) string {
	out, err := exec.Command("zpool", "list", "-H", "-o", "health", pool).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// `zfs get` without a dataset silently leaves out a SUSPENDED pool, so
// recover must look for such pools itself instead of saying "no open
// windows". The pool's
// file vdevs live on a 200 MiB tmpfs; filling the dataset makes the vdev
// writes fail with ENOSPC and the pool (failmode=wait) suspends. Growing
// the tmpfs and `zpool clear` resume it (measured 2026-12-05, ZFS 2.4.4).
func TestSuspendedPool(t *testing.T) {
	pool := throwawayPrefix + "suspend"
	assertThrowaway(t, pool)
	dir := "/var/tmp/" + pool
	fs := dir + "/fs"
	resume := func() {
		exec.Command("mount", "-o", "remount,size=2G", fs).Run()
		if poolState(pool) == "SUSPENDED" {
			exec.Command("zpool", "clear", pool).Run()
		}
	}
	cleanup := func() {
		resume()
		destroyPool(t, pool)
		exec.Command("umount", fs).Run()
		os.RemoveAll(dir)
	}
	cleanup()
	t.Cleanup(cleanup)
	if err := os.MkdirAll(fs, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, "mount", "-t", "tmpfs", "-o", "size=200M", "tmpfs", fs)
	run(t, "truncate", "-s", "1G", fs+"/h1")
	run(t, "truncate", "-s", "256M", fs+"/s1")
	run(t, "zpool", "create", "-f", "-o", "ashift=12", "-m", dir+"/mnt", pool, fs+"/h1", "special", fs+"/s1")
	ds := mkds(t, pool+"/ds")
	// A window left open by a crash.
	run(t, "zfs", "set", "zfs-tierd:window=1048576,local", "special_small_blocks=0", ds)
	cfg := writeConfig(t, "name: "+ds, "name: "+throwawayPrefix+"notimported/ds")

	// Fill it until it suspends. The writer blocks in the kernel until
	// the pool is back.
	writer := exec.Command("sh", "-c", `dd if=/dev/urandom of="$1" bs=1M count=400 2>/dev/null; zpool sync "$2"`,
		"sh", dir+"/mnt/ds/fill", pool)
	if err := writer.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		resume()
		done := make(chan error, 1)
		go func() { done <- writer.Wait() }()
		select {
		case <-done:
		case <-time.After(2 * time.Minute):
			t.Error("writer still blocked after resume")
		}
	}()
	for deadline := time.Now().Add(2 * time.Minute); poolState(pool) != "SUSPENDED"; {
		if time.Now().After(deadline) {
			t.Fatalf("pool did not suspend: %s", poolState(pool))
		}
		time.Sleep(500 * time.Millisecond)
	}
	// A plain zfs get leaves the suspended pool out.
	if out := run(t, "zfs", "get", "-H", "-s", "local", "-t", "filesystem", "-o", "name", "zfs-tierd:window"); strings.Contains(out, pool) {
		t.Fatalf("zfs get lists the suspended pool now:\n%s", out)
	}

	r := cli(t, nil, "--config", cfg, "recover")
	if r.code != 1 {
		t.Errorf("recover on a suspended pool: exit %d\n%s", r.code, r.raw)
	}
	for _, msg := range []string{
		"pool " + pool + " is SUSPENDED: can't check it for open windows; recover runs again after the pool is back",
		"pool " + throwawayPrefix + "notimported is not imported: can't check it for open windows; recover runs again after the pool is back",
	} {
		if l := r.find(msg); l == nil || l.str("level") != "WARN" {
			t.Errorf("no warning %q:\n%s", msg, r.raw)
		}
	}
	h := human(t, "--config", cfg, "recover")
	if h.code != 1 || !strings.Contains(h.stdout, "no open windows on the readable pools") || !strings.Contains(h.stderr, "is SUSPENDED") {
		t.Errorf("human recover: %s", h)
	}

	r = cli(t, nil, "--config", cfg, "check")
	if l := r.find("pool is SUSPENDED: the mover leaves it alone until it is ONLINE again; open tiering windows on it can't be seen, recover closes them once the pool is back"); l == nil {
		t.Errorf("check:\n%s", r.raw)
	}
	if r.find("pool not found (not imported?): open tiering windows on it can't be seen or closed until it is imported") == nil {
		t.Errorf("check, missing pool:\n%s", r.raw)
	}

	// Back: recover closes the window. The missing pool is only a
	// warning now (it may be exported on purpose): exit 0.
	resume()
	for deadline := time.Now().Add(time.Minute); poolState(pool) != "ONLINE"; {
		if time.Now().After(deadline) {
			t.Fatalf("pool did not resume: %s", poolState(pool))
		}
		time.Sleep(500 * time.Millisecond)
	}
	r = cli(t, nil, "--config", cfg, "recover")
	if r.code != 0 || r.find("closed window left open by a crash") == nil || r.find("pool "+pool+" is SUSPENDED: can't check it for open windows; recover runs again after the pool is back") != nil ||
		r.find("pool "+throwawayPrefix+"notimported is not imported: can't check it for open windows; recover runs again after the pool is back") == nil {
		t.Errorf("recover after resume: exit %d\n%s", r.code, r.raw)
	}
	if v := strings.TrimSpace(run(t, "zfs", "get", "-H", "-o", "value,source", "special_small_blocks", ds)); v != "1048576\tlocal" && v != "1M\tlocal" {
		t.Errorf("special_small_blocks after recover: %q", v)
	}
}
