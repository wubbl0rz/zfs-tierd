//go:build integration

package test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A zfs send -p taken while a window was open carries
// special_small_blocks=0 and the journal to the copy. check and recover
// report the received journal with its fix and leave it alone; the fix
// works.
func TestReceivedWindow(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "recvw")
	cp := itPool(t) + "/it-recvw-copy"
	exec.Command("zfs", "destroy", "-r", cp).Run()
	t.Cleanup(func() { exec.Command("zfs", "destroy", "-r", cp).Run() })
	writeRandom(t, mp+"/a.bin", MiB)
	// A window as the mover opens it.
	run(t, "zfs", "set", "zfs-tierd:window=1048576,local", "special_small_blocks=0", ds)
	run(t, "zfs", "snapshot", ds+"@s")
	run(t, "sh", "-c", fmt.Sprintf("zfs send -p %s@s | zfs receive -u %s", ds, cp))
	run(t, "zfs", "set", "special_small_blocks=1048576", ds)
	run(t, "zfs", "inherit", "zfs-tierd:window", ds)
	cfg := config(t, ds, "")

	const msg = "received an open window"
	findRecv := func(r result) record {
		for _, l := range r.logs {
			if strings.HasPrefix(l.msg(), msg) && l.str("dataset") == cp {
				return l
			}
		}
		return nil
	}
	fix := "zfs inherit zfs-tierd:window " + cp // the last fix
	c := cli(t, nil, "--config", cfg, "check")
	if l := findRecv(c); l == nil || l.str("level") != "WARN" || l.str("fix") != fix || l.str("special_small_blocks") != "0" {
		t.Errorf("check: %v\n%s", l, c.raw)
	}
	r := cli(t, nil, "--config", cfg, "recover")
	if l := findRecv(r); r.code != 0 || l == nil || l.str("level") != "WARN" || l.str("journal") != "1048576,local" {
		t.Errorf("recover: %v\n%s", l, r.raw)
	}
	if v, src := prop(t, cp, "special_small_blocks"); v != "0" || src != "received" {
		t.Errorf("recover touched the copy: %s %s", v, src)
	}
	r = cli(t, nil, "--config", cfg, "run-once", "--dry-run")
	if findRecv(r) == nil {
		t.Errorf("dry run: not reported\n%s", r.raw)
	}
	// The fix.
	run(t, "zfs", "set", "special_small_blocks=1048576", cp)
	run(t, "zfs", "inherit", "zfs-tierd:window", cp)
	if v, src := prop(t, cp, "special_small_blocks"); v != "1048576" || src != "local" {
		t.Errorf("after the fix: %s %s", v, src)
	}
	if v, _ := prop(t, cp, "zfs-tierd:window"); v != "-" {
		t.Errorf("journal after the fix: %s", v)
	}
	if c := cli(t, nil, "--config", cfg, "check"); findRecv(c) != nil {
		t.Errorf("still reported:\n%s", c.raw)
	}
}

// While a zfs send -p of the dataset runs (here held up
// by a slow reader), the mover opens no window; it moves once the send
// is done.
func TestSendDelaysWindow(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "sendwait")
	writeRandom(t, mp+"/a.bin", 8*MiB)
	poolSync(t)
	run(t, "zfs", "snapshot", ds+"@s")
	writeRandom(t, mp+"/b.bin", 8*MiB)
	poolSync(t)
	send := exec.Command("sh", "-c", fmt.Sprintf("zfs send -p %s@s | { sleep 6; cat >/dev/null; }", ds))
	if err := send.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { send.Process.Kill(); send.Wait() })
	time.Sleep(time.Second) // the shell starts zfs send

	start := time.Now()
	r := runOnce(t, config(t, ds, "    rules:\n      snapshot_shared: skip\n"))
	w := r.must(t, "zfs send -p of the dataset running: waiting before the next window")
	if !strings.HasPrefix(w.str("command"), "zfs send -p "+ds+"@s") {
		t.Errorf("wait: %v", w)
	}
	r.must(t, "zfs send finished, windows open again")
	if d := time.Since(start); d < 4*time.Second {
		t.Errorf("run took %v: did not wait", d)
	}
	if err := send.Wait(); err != nil {
		t.Errorf("send: %v", err)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"a.bin": onSSD, "b.bin": onHDD})
}

// Without CAP_SYS_PTRACE zfs-tierd cannot read /proc/PID/exe of a zfs
// send of root (it has capabilities zfs-tierd lacks): the process cannot
// be told from a fake, so it is waited for like a send, with a WARN
// naming the fix. Before, the send was not seen and windows opened.
func TestSendUnverified(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "sendunv")
	writeRandom(t, mp+"/a.bin", 8*MiB)
	poolSync(t)
	run(t, "zfs", "snapshot", ds+"@s")
	writeRandom(t, mp+"/b.bin", 8*MiB)
	poolSync(t)
	send := exec.Command("sh", "-c", fmt.Sprintf("zfs send -p %s@s | { sleep 6; cat >/dev/null; }", ds))
	if err := send.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { send.Process.Kill(); send.Wait() })
	time.Sleep(time.Second) // the shell starts zfs send
	wrap := filepath.Join(t.TempDir(), "zfs-tierd")
	if err := os.WriteFile(wrap, fmt.Appendf(nil, "#!/bin/sh\nexec setpriv --bounding-set -sys_ptrace %s \"$@\"\n", bin), 0o755); err != nil {
		t.Fatal(err)
	}
	useBin(t, wrap)

	start := time.Now()
	r := runOnce(t, config(t, ds, "    rules:\n      snapshot_shared: skip\n"))
	w := r.must(t, "cannot verify a process is a zfs send: waiting anyway")
	if w.str("level") != "WARN" || !strings.HasPrefix(w.str("command"), "zfs send -p "+ds+"@s") ||
		w.str("fix") != "systemctl edit zfs-tierd   # keep CAP_SYS_PTRACE" {
		t.Errorf("wait: %v", w)
	}
	r.must(t, "zfs send finished, windows open again")
	if d := time.Since(start); d < 4*time.Second {
		t.Errorf("run took %v: did not wait", d)
	}
	if err := send.Wait(); err != nil {
		t.Errorf("send: %v", err)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"a.bin": onSSD, "b.bin": onHDD})
}

// A process of another user that only looks like a
// zfs send (its command line) does not hold the window back.
func TestFakeSendIgnored(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "fakesend")
	writeRandom(t, mp+"/a.bin", 8*MiB)
	poolSync(t)
	fake := exec.Command("/bin/sleep", "600")
	fake.Args[0] = "zfs: sending " + ds + "@fake"
	fake.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	if err := fake.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fake.Process.Kill(); fake.Wait() })

	const wait = "zfs send -p of the dataset running: waiting before the next window"
	r := cli(t, func(l record, _ *os.Process) {
		if l.msg() == wait {
			fake.Process.Kill() // else the run waits for the end of the window
		}
	}, "--config", config(t, ds, ""), "--now", "run-once")
	if r.code != 0 || r.find(wait) != nil {
		t.Errorf("exit %d, waited for the fake:\n%s", r.code, r.raw)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"a.bin": onHDD})
}

// A mountpoint=legacy member that is mounted (fstab,
// Docker's zfs driver) is moved at its mount; one mounted nowhere is
// skipped, check says how to mount it.
func TestLegacyMember(t *testing.T) {
	t.Parallel()
	ds, _ := dataset(t, "legacy")
	leg, off := ds+"/leg", ds+"/off"
	run(t, "zfs", "create", "-o", "mountpoint=legacy", leg)
	run(t, "zfs", "create", "-o", "mountpoint=legacy", off)
	dir := filepath.Join(t.TempDir(), "graph", "abc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, "mount", "-t", "zfs", leg, dir)
	t.Cleanup(func() { exec.Command("umount", dir).Run() })
	writeRandom(t, dir+"/l.bin", 4*MiB)
	poolSync(t)
	cfg := config(t, ds, "")

	r := runOnce(t, cfg)
	if p := r.must(t, "plan"); p.num("members") != 2 || p.num("move.files") != 1 {
		t.Errorf("plan: %v\n%s", p, r.raw)
	}
	expectPlaces(t, placement(t, leg, dir), map[string]place{"l.bin": onHDD})

	c := cli(t, nil, "--config", cfg, "check")
	l := c.find(off + ": mountpoint=legacy and not mounted anywhere, skipped")
	if l == nil || l.str("level") != "WARN" || l.str("fix") != "mount -t zfs "+off+" DIR" {
		t.Errorf("check: %v\n%s", l, c.raw)
	}
}

// The backing file of a loop device is open for writing
// (by the kernel, no fd); a large one skipped for OpenNights nights is
// reported by the run and by check.
func TestLoopBackingFile(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "loop")
	img := mp + "/disk.raw"
	writeRandom(t, img, 4*MiB)
	run(t, "truncate", "-s", "1100M", img)
	poolSync(t)
	dev := strings.TrimSpace(run(t, "losetup", "-f", "--show", img))
	t.Cleanup(func() { exec.Command("losetup", "-d", dev).Run() })
	cfg := config(t, ds, "")
	// Two nights already counted.
	state := fmt.Sprintf(`{"datasets":{%q:{"%s:%d":{"path":"disk.raw","size":1153433600,"nights":2,"last":"2000-01-01"}}}}`,
		ds, ds, inode(t, img))
	if err := os.WriteFile(filepath.Join(filepath.Dir(cfg), "open-files.json"), []byte(state), 0o644); err != nil {
		t.Fatal(err)
	}

	r := runOnce(t, cfg)
	if p := r.must(t, "plan"); !strings.HasPrefix(p.str("skipped.open_for_writing"), "1 ") {
		t.Errorf("plan: %v", p)
	}
	w := r.must(t, "open for writing every night, never moved")
	if w.str("level") != "WARN" || w.num("files") != 1 {
		t.Errorf("warning: %v", w)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"disk.raw": onSSD})
	c := cli(t, nil, "--config", cfg, "check")
	found := false
	for _, l := range c.logs {
		if strings.HasPrefix(l.msg(), "open for writing every night") && strings.Contains(l.msg(), "disk.raw (3 nights)") && l.str("level") == "WARN" {
			found = true
		}
	}
	if !found {
		t.Errorf("check:\n%s", c.raw)
	}
	// Detached: moved, and the state forgets it.
	run(t, "losetup", "-d", dev)
	runOnce(t, cfg)
	expectPlaces(t, placement(t, ds, mp), map[string]place{"disk.raw": onHDD})
	if b, _ := os.ReadFile(filepath.Join(filepath.Dir(cfg), "open-files.json")); strings.Contains(string(b), "disk.raw") {
		t.Errorf("state keeps it:\n%s", b)
	}
}
