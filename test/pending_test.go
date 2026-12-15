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
	"zfs-tierd/internal/zfs"
)

// pendingRules: new.bin (256K) stays where it is by min_size, so no
// later night moves or corrects it from the inventory; a.bin (1 MiB) is
// moved and opens a window.
const pendingRules = "    rules:\n      min_age: 0\n      min_size: 512KiB\n"

// pendingSetup creates the dataset with a.bin and returns it.
func pendingSetup(t *testing.T, name string) (ds, mp, cfg string) {
	t.Helper()
	ds, mp = dataset(t, name)
	writeRandom(t, mp+"/a.bin", MiB)
	poolSync(t)
	return ds, mp, config(t, ds, pendingRules)
}

// windowScript writes a window hook that runs body once, in the first
// window; it returns the environment entry.
func windowScript(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "hook")
	s := fmt.Sprintf("#!/bin/sh\n[ -e %[1]s/done ] && exit 0\ntouch %[1]s/done\nset -e\n%[2]s\n", dir, body)
	if err := os.WriteFile(p, []byte(s), 0o755); err != nil {
		t.Fatal(err)
	}
	return mover.WindowHookEnv + "=" + p
}

// writeIn mounts member, writes new.bin into it during the window and,
// with unmount, unmounts it again.
func writeIn(member string, unmount bool) string {
	s := fmt.Sprintf("zfs mount %[1]s\nhead -c 262144 /dev/urandom >/%[1]s/new.bin\nzpool sync \"$1\"\n", member)
	if unmount {
		s += "zfs unmount " + member + "\n"
	}
	return s
}

// marker returns the pending marker of ds ("" none) and checks that a
// set one belongs to the test pool.
func marker(t *testing.T, ds string) zfs.Pending {
	t.Helper()
	v, src := prop(t, ds, zfs.PropPending)
	if src != "local" {
		return zfs.Pending{}
	}
	p, err := zfs.ParsePending(v)
	if err != nil {
		t.Fatalf("%s: %v", ds, err)
	}
	g, err := strconv.ParseUint(strings.TrimSpace(run(t, "zpool", "get", "-Hp", "-o", "value", "guid", itPool(t))), 10, 64)
	if err != nil || p.GUID != g {
		t.Fatalf("%s: marker %v of another pool (guid %d, %v)", ds, p, g, err)
	}
	return p
}

// expectCorrected runs the mover with member back and checks that its
// new.bin is on the SSD and the marker is gone.
func expectCorrected(t *testing.T, cfg string, members ...string) {
	t.Helper()
	r := runOnce(t, cfg)
	done := r.must(t, mover.MarkerDoneMsg)
	if done.num("corrected.files") != len(members) {
		t.Errorf("done: %v\n%s", done, r.raw)
	}
	for _, m := range members {
		expectPlaces(t, placement(t, m, "/"+m), map[string]place{"new.bin": onSSD})
		if p := marker(t, m); p.Txg != 0 {
			t.Errorf("%s: marker left: %v", m, p)
		}
	}
}

// canmount=noauto members are skipped by the plan (INFO) but flip with
// every window. One mounted and written during a window gets a marker at the
// end of the run (whether it stays mounted or is unmounted again before
// the correction run) and is corrected by the next run.
func TestPendingNoautoWritten(t *testing.T) {
	t.Parallel()
	ds, _, cfg := pendingSetup(t, "noauto")
	stay, gone := ds+"/stay", ds+"/gone"
	run(t, "zfs", "create", "-o", "canmount=noauto", stay)
	run(t, "zfs", "create", "-o", "canmount=noauto", gone)
	r := cliEnv(t, []string{windowScript(t, writeIn(stay, false)+writeIn(gone, true))}, nil, "--config", cfg, "--now", "run-once")
	if r.code != 0 {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	// Unmounted on purpose, covered by the marker: INFO, no warning.
	for _, l := range r.logs {
		if l.msg() == "tree member skipped" && (l.str("level") != "INFO" || l.str("reason") != "not mounted (canmount=noauto)") {
			t.Errorf("skip: %v", l)
		}
	}
	if r.find("tree member skipped") == nil {
		t.Errorf("no skip logged:\n%s", r.raw)
	}
	if m := r.must(t, mover.MarkedAwayMsg); !strings.Contains(fmt.Sprint(m["members"]), gone) {
		t.Errorf("marked: %v", m)
	}
	for _, m := range []string{stay, gone} {
		if marker(t, m).Txg == 0 {
			t.Errorf("%s: no marker\n%s", m, r.raw)
		}
	}
	run(t, "zfs", "mount", gone)
	expectPlaces(t, placement(t, gone, "/"+gone), map[string]place{"new.bin": onHDD})
	expectCorrected(t, cfg, stay, gone)
}

// An unfinished night (crash in a window) with a noauto member that
// stays unmounted: the next run marks the member and closes the night
// instead of keeping it open (and warning) every run; the member is
// corrected once it is mounted.
func TestPendingUnfinishedNight(t *testing.T) {
	t.Parallel()
	ds, _, cfg := pendingSetup(t, "unfin")
	na := ds + "/na"
	run(t, "zfs", "create", "-o", "canmount=noauto", na)
	state := filepath.Join(filepath.Dir(cfg), "night-"+itPool(t)+".jsonl")
	// The hook's parent is zfs-tierd: killed inside the window.
	r := cliEnv(t, []string{windowScript(t, writeIn(na, true)+"kill -9 $PPID\nsleep 1\n")}, nil, "--config", cfg, "--now", "run-once")
	if r.code != -1 {
		t.Fatalf("run-once was not killed (exit %d):\n%s", r.code, r.raw)
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatalf("no night state after the crash: %v", err)
	}
	r = runOnce(t, cfg)
	r.must(t, mover.PendingMsg)
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("night state kept: %v\n%s", err, r.raw)
	}
	first := marker(t, na)
	if first.Txg == 0 {
		t.Fatalf("no marker:\n%s", r.raw)
	}
	// Still away: no unfinished night, the marker is reported and kept.
	r = runOnce(t, cfg)
	if r.find(mover.PendingMsg) != nil {
		t.Errorf("unfinished night again:\n%s", r.raw)
	}
	if p := r.must(t, mover.MarkerPendingMsg); p.str("member") != na || p["back"] != false {
		t.Errorf("pending: %v", p)
	}
	if p := marker(t, na); p != first {
		t.Errorf("marker %v, was %v", p, first)
	}
	run(t, "zfs", "mount", na)
	expectCorrected(t, cfg, na)
}

// A member whose key is not loaded: written during a window by someone
// who loads the key, mounts and locks it again; marked, then corrected
// once it is unlocked and mounted.
func TestPendingLockedMember(t *testing.T) {
	t.Parallel()
	ds, _, cfg := pendingSetup(t, "locked")
	enc := ds + "/enc"
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte(strings.Repeat("ab", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, "zfs", "create", "-o", "encryption=on", "-o", "keyformat=hex", "-o", "keylocation=file://"+key, enc)
	run(t, "zfs", "unmount", enc)
	run(t, "zfs", "unload-key", enc)
	body := "zfs load-key " + enc + "\n" + writeIn(enc, true) + "zfs unload-key " + enc + "\n"
	r := cliEnv(t, []string{windowScript(t, body)}, nil, "--config", cfg, "--now", "run-once")
	if r.code != 0 {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	if marker(t, enc).Txg == 0 {
		t.Fatalf("no marker:\n%s", r.raw)
	}
	run(t, "zfs", "load-key", enc)
	run(t, "zfs", "mount", enc)
	expectPlaces(t, placement(t, enc, "/"+enc), map[string]place{"new.bin": onHDD})
	expectCorrected(t, cfg, enc)
}

// Markers of another pool (other GUID, or received with zfs send -p)
// are removed without acting on their txg: the file they would cover
// stays on the HDDs. A received backup in the tree gets no marker.
func TestPendingForeignMarker(t *testing.T) {
	t.Parallel()
	ds, _, cfg := pendingSetup(t, "foreign")
	na, src, rc := ds+"/na", ds+"/src", ds+"/rc"
	run(t, "zfs", "create", na)
	// new.bin on the HDDs as if written in a window.
	run(t, "zfs", "set", "special_small_blocks=0", ds)
	writeRandom(t, "/"+na+"/new.bin", 256<<10)
	poolSync(t)
	run(t, "zfs", "set", "special_small_blocks=1048576", ds)
	run(t, "zfs", "set", zfs.PropPending+"=1,1,1000000000", na)
	run(t, "zfs", "create", src)
	run(t, "zfs", "set", zfs.PropPending+"="+zfs.NewPending(1, 1, time.Now()).String(), src)
	// A property of its own: received with zfs send -p (a replication
	// target, like Proxmox storage replication).
	run(t, "zfs", "set", "atime=off", src)
	run(t, "zfs", "snapshot", src+"@s")
	run(t, "sh", "-c", fmt.Sprintf("zfs send -p %s@s | zfs receive -u %s", src, rc))
	run(t, "zfs", "destroy", "-r", src)
	if _, s := prop(t, rc, zfs.PropPending); s != "received" {
		t.Fatalf("received marker: source %s", s)
	}
	r := runOnce(t, cfg)
	n := 0
	for _, l := range r.logs {
		if l.msg() == mover.MarkerForeignMsg {
			n++
		}
	}
	if n != 2 || r.find(mover.MarkerDoneMsg) != nil {
		t.Errorf("%d foreign markers reported:\n%s", n, r.raw)
	}
	if v, s := prop(t, na, zfs.PropPending); s != "-" {
		t.Errorf("%s: marker %s (%s) left", na, v, s)
	}
	// rc is unmounted (receive -u) but a replication target: nothing
	// writes into it between receives, so the night gives it no marker.
	if v, s := prop(t, rc, zfs.PropPending); s != "-" {
		t.Errorf("%s: marker %s (%s)", rc, v, s)
	}
	if sk := r.find("tree member skipped"); sk == nil || sk.str("member") != rc || !strings.Contains(sk.str("reason"), "replication target") {
		t.Errorf("skip of %s: %v\n%s", rc, sk, r.raw)
	}
	if m := r.find(mover.MarkedAwayMsg); m != nil {
		t.Errorf("marked: %v", m)
	}
	expectPlaces(t, placement(t, na, "/"+na), map[string]place{"new.bin": onHDD})
}

// A crash after the markers are set but before the night is closed: the
// next run corrects the night again, leaves the marker as it is and
// closes the night; the window props are as before.
func TestPendingCrashAfterMark(t *testing.T) {
	t.Parallel()
	ds, _, cfg := pendingSetup(t, "markcrash")
	na := ds + "/na"
	run(t, "zfs", "create", "-o", "canmount=noauto", na)
	state := filepath.Join(filepath.Dir(cfg), "night-"+itPool(t)+".jsonl")
	kill := filepath.Join(t.TempDir(), "kill")
	if err := os.WriteFile(kill, []byte("#!/bin/sh\nkill -9 $PPID\nsleep 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := cliEnv(t, []string{windowScript(t, writeIn(na, true)), mover.MarkHookEnv + "=" + kill}, nil, "--config", cfg, "--now", "run-once")
	if r.code != -1 || r.find(mover.MarkedAwayMsg) == nil {
		t.Fatalf("run-once was not killed after marking (exit %d):\n%s", r.code, r.raw)
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatalf("night closed before the crash: %v", err)
	}
	first := marker(t, na)
	if first.Txg == 0 {
		t.Fatal("no marker")
	}
	r = runOnce(t, cfg)
	r.must(t, mover.PendingMsg)
	if r.find(mover.MarkedAwayMsg) != nil {
		t.Errorf("marked again:\n%s", r.raw)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("night state kept: %v", err)
	}
	if p := marker(t, na); p != first {
		t.Errorf("marker %v, was %v", p, first)
	}
	if v, s := prop(t, ds, "special_small_blocks"); v != "1048576" || s != "local" {
		t.Errorf("special_small_blocks %s %s", v, s)
	}
	if _, s := prop(t, ds, zfs.PropWindow); s != "-" {
		t.Errorf("window journal left (%s)", s)
	}
	run(t, "zfs", "mount", na)
	expectCorrected(t, cfg, na)
}

// A marker zfs-tierd did not record is not trusted, whoever set it: a
// user with only `zfs allow userprop` on a member writes a valid value of
// this pool that covers every file since 1970. The run warns with the
// fix, corrects nothing (the files the run moved before stay on the
// HDDs) and keeps the property.
func TestPendingForgedMarker(t *testing.T) {
	t.Parallel()
	ds, _, cfg := pendingSetup(t, "forged")
	m := ds + "/m"
	run(t, "zfs", "create", m)
	writeRandom(t, "/"+m+"/b.bin", MiB)
	poolSync(t)
	runOnce(t, cfg)
	expectPlaces(t, placement(t, m, "/"+m), map[string]place{"b.bin": onHDD})
	guid := strings.TrimSpace(run(t, "zpool", "get", "-Hp", "-o", "value", "guid", itPool(t)))
	run(t, "zfs", "allow", "-u", "nobody", "userprop", m)
	run(t, "setpriv", "--reuid=65534", "--regid=65534", "--clear-groups", "zfs", "set", zfs.PropPending+"="+guid+",1,1", m)
	r := runOnce(t, cfg)
	w := r.must(t, mover.MarkerUnrecordedMsg)
	if w.str("level") != "WARN" || w.str("dataset") != m || !strings.Contains(w.str("fix"), "zfs inherit") {
		t.Errorf("warning: %v", w)
	}
	if d := r.find(mover.MarkerDoneMsg); d != nil {
		t.Errorf("forged marker corrected: %v", d)
	}
	expectPlaces(t, placement(t, m, "/"+m), map[string]place{"b.bin": onHDD})
	if v, s := prop(t, m, zfs.PropPending); s != "local" || v != guid+",1,1" {
		t.Errorf("property %s (%s)", v, s)
	}
}

// A zpool reguid between nights keeps the corrections: the record finds
// the member by its dataset GUID (warning naming the reguid), and an
// unfinished night whose datasets kept their GUIDs is still corrected.
func TestPendingReguid(t *testing.T) {
	t.Parallel()
	ds, mp, cfg := pendingSetup(t, "reguid")
	na := ds + "/na"
	run(t, "zfs", "create", "-o", "canmount=noauto", na)
	r := cliEnv(t, []string{windowScript(t, writeIn(na, true))}, nil, "--config", cfg, "--now", "run-once")
	if r.code != 0 || marker(t, na).Txg == 0 {
		t.Fatalf("run-once exit %d, no marker:\n%s", r.code, r.raw)
	}
	run(t, "zpool", "reguid", itPool(t))
	run(t, "zfs", "mount", na)
	r = runOnce(t, cfg)
	if w := r.must(t, mover.MarkerReguidMsg); w.str("level") != "WARN" || w.str("member") != na {
		t.Errorf("reguid: %v", w)
	}
	r.must(t, mover.MarkerDoneMsg)
	expectPlaces(t, placement(t, na, "/"+na), map[string]place{"new.bin": onSSD})

	// Crash in a window that wrote w.bin, reguid, next run.
	writeRandom(t, mp+"/c.bin", MiB)
	poolSync(t)
	body := fmt.Sprintf("head -c 262144 /dev/urandom >%s/w.bin\nzpool sync \"$1\"\nkill -9 $PPID\nsleep 1\n", mp)
	r = cliEnv(t, []string{windowScript(t, body)}, nil, "--config", cfg, "--now", "run-once")
	if r.code != -1 {
		t.Fatalf("run-once was not killed (exit %d):\n%s", r.code, r.raw)
	}
	run(t, "zpool", "reguid", itPool(t))
	r = runOnce(t, cfg)
	if w := r.must(t, "pool GUID changed since the night (zpool reguid?): its datasets are the same, the unfinished night is still corrected"); w.str("level") != "WARN" {
		t.Errorf("night reguid: %v", w)
	}
	if r.find("night state of another pool with the same name (recreated?), removed") != nil {
		t.Errorf("night dropped:\n%s", r.raw)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"w.bin": onSSD})
}

// A member with a pending marker correction is not moved until that
// correction finished: dry-run shows it held back (INFO), run-once
// corrects it first and then moves its old file.
func TestPendingHeldFromMoves(t *testing.T) {
	t.Parallel()
	ds, _, cfg := pendingSetup(t, "held")
	na := ds + "/na"
	run(t, "zfs", "create", "-o", "canmount=noauto", na)
	r := cliEnv(t, []string{windowScript(t, writeIn(na, true))}, nil, "--config", cfg, "--now", "run-once")
	if r.code != 0 || marker(t, na).Txg == 0 {
		t.Fatalf("run-once exit %d, no marker:\n%s", r.code, r.raw)
	}
	run(t, "zfs", "mount", na)
	writeRandom(t, "/"+na+"/big.bin", MiB)
	poolSync(t)
	r = cli(t, nil, "--config", cfg, "dry-run")
	held := false
	for _, l := range r.logs {
		if l.msg() == "tree member skipped" && l.str("member") == na {
			held = l.str("level") == "INFO" && l.str("reason") == mover.HeldReason
		}
	}
	if !held {
		t.Errorf("not held back in dry-run:\n%s", r.raw)
	}
	r = runOnce(t, cfg)
	r.must(t, mover.MarkerDoneMsg)
	expectPlaces(t, placement(t, na, "/"+na), map[string]place{"new.bin": onSSD, "big.bin": onHDD})
}

// A marked member that became a replication target (an incremental zfs
// receive -F rolled it back) is not corrected: the run logs what check
// reports (not back) and the plan's skip with the reason, and keeps the
// record although the receive removed the property.
func TestPendingReplicationTarget(t *testing.T) {
	t.Parallel()
	ds, _, cfg := pendingSetup(t, "repl")
	src, rc := itPool(t)+"/it-repl-src", ds+"/rc"
	exec.Command("zfs", "destroy", "-r", src).Run()
	run(t, "zfs", "create", "-o", "atime=off", src)
	t.Cleanup(func() { exec.Command("zfs", "destroy", "-r", src).Run() })
	writeRandom(t, "/"+src+"/s.bin", 64<<10)
	run(t, "zfs", "snapshot", src+"@1")
	run(t, "sh", "-c", fmt.Sprintf("zfs send %s@1 | zfs receive %s", src, rc))
	writeRandom(t, "/"+rc+"/local.bin", 64<<10) // in use: a normal member
	run(t, "zfs", "set", "canmount=noauto", rc)
	run(t, "zfs", "unmount", rc)
	r := cliEnv(t, []string{windowScript(t, writeIn(rc, true))}, nil, "--config", cfg, "--now", "run-once")
	if r.code != 0 || marker(t, rc).Txg == 0 {
		t.Fatalf("run-once exit %d, no marker:\n%s", r.code, r.raw)
	}
	run(t, "zfs", "snapshot", src+"@2")
	// -p: the received atime makes it a replication target while nothing
	// is written into it.
	run(t, "sh", "-c", fmt.Sprintf("zfs send -p -i @1 %s@2 | zfs receive -F -u %s", src, rc))
	run(t, "zfs", "mount", rc)
	r = runOnce(t, cfg)
	p := r.must(t, mover.MarkerPendingMsg)
	if p.str("member") != rc || p["back"] != false {
		t.Errorf("pending: %v", p)
	}
	if sk := r.find("tree member skipped"); sk == nil || sk.str("member") != rc || !strings.Contains(sk.str("reason"), "replication target") {
		t.Errorf("skip: %v\n%s", sk, r.raw)
	}
	if r.find(mover.MarkerDoneMsg) != nil {
		t.Errorf("corrected:\n%s", r.raw)
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(cfg), "pending.json"))
	if err != nil || !strings.Contains(string(b), rc) {
		t.Errorf("record: %s %v", b, err)
	}
}
