//go:build integration

package test

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/mover"
)

// slowRewrite returns the environment for a zfs-tierd that sleeps 3 s
// before every file it rewrites (rewrite test hook), so a window stays
// open long enough to change special_small_blocks by hand.
func slowRewrite(t *testing.T) string {
	t.Helper()
	return rewriteHook(t, "sleep 3\n")
}

const keptMsg = "special_small_blocks was changed while a tiering window was open; kept it instead of restoring the value from before the window"

// A special_small_blocks set by hand while a window is open survives the
// window's close; so does one set while a crashed
// window waits for recover. Tree members follow the root.
func TestWindowKeepsUserChange(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "ssbkeep")
	child := ds + "/child"
	run(t, "zfs", "create", child)
	writeRandom(t, mp+"/a.bin", 2*MiB)
	writeRandom(t, mp+"/child/c.bin", 2*MiB)
	poolSync(t)

	changed := make(chan error, 1)
	go func() {
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			out, err := exec.Command("zfs", "get", "-H", "-o", "source", "zfs-tierd:window", ds).Output()
			if err == nil && string(out) == "local\n" {
				changed <- exec.Command("zfs", "set", "special_small_blocks=128K", ds).Run()
				return
			}
		}
		changed <- fmt.Errorf("no window opened")
	}()
	r := cliEnv(t, []string{slowRewrite(t)}, nil, "--config", config(t, ds, ""), "--now", "run-once")
	if err := <-changed; err != nil {
		t.Fatal(err)
	}
	if r.code != 0 {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	w := r.must(t, keptMsg)
	if w.str("special_small_blocks") != "131072" || w.str("source") != "local" || w.str("journal") != "1048576,local" {
		t.Errorf("warning %v", w)
	}
	if v, src := prop(t, ds, "special_small_blocks"); v != "131072" || src != "local" {
		t.Errorf("%s: special_small_blocks %s %s, want the value set by hand", ds, v, src)
	}
	if v, src := prop(t, child, "special_small_blocks"); v != "131072" || src != "inherited from "+ds {
		t.Errorf("%s: special_small_blocks %s %s", child, v, src)
	}
	if _, src := prop(t, ds, "zfs-tierd:window"); src == "local" {
		t.Error("journal left behind")
	}

	// Crash with an open window, then `zfs inherit` by hand: recover
	// keeps the inherited value and only removes the journal.
	run(t, "zfs", "set", "zfs-tierd:window=131072,local", "special_small_blocks=0", ds)
	run(t, "zfs", "inherit", "special_small_blocks", ds)
	r = cli(t, nil, "--config", config(t, ds, ""), "recover")
	if r.code != 0 || r.find(keptMsg) == nil || r.find("closed window left open by a crash") != nil {
		t.Errorf("recover exit %d:\n%s", r.code, r.raw)
	}
	if _, src := prop(t, ds, "special_small_blocks"); src == "local" {
		t.Errorf("recover restored the journal over zfs inherit")
	}
	if _, src := prop(t, ds, "zfs-tierd:window"); src == "local" {
		t.Error("journal left behind after recover")
	}
}

// A user with the userprop permission on
// a dataset of his own forges the journal line of another dataset
// (newline + "<victim>\t16777216,local") or breaks the listing with a
// tab. Recovery (recover, run-once) must close the real window, leave
// the victim (an opted-out dataset, special_small_blocks=0 local) and the
// forged journals alone, and report the forged ones.
func TestWindowJournalInjection(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "inj")
	victim, _ := dataset(t, "injvictim")
	run(t, "zfs", "set", "special_small_blocks=0", victim)
	evil, _ := dataset(t, "injevil")
	evil2, _ := dataset(t, "injevil2")
	writeRandom(t, mp+"/a.bin", MiB)
	for _, d := range []string{evil, evil2} {
		run(t, "zfs", "allow", "-u", "nobody", "userprop", d)
	}
	asNobody := func(ds, value string) {
		t.Helper()
		cmd := exec.Command("zfs", "set", "zfs-tierd:window="+value, ds)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("zfs set as nobody: %v %s", err, out)
		}
	}
	forged := "0,default\n" + victim + "\t16777216,local"
	journals := map[string]string{evil: forged}
	asNobody(evil, forged)
	cfg := config(t, ds, "")
	openWindow := func() {
		run(t, "zfs", "set", "zfs-tierd:window=1048576,local", "special_small_blocks=0", ds)
	}
	check := func(what string, r result) {
		t.Helper()
		if v, src := prop(t, victim, "special_small_blocks"); v != "0" || src != "local" {
			t.Errorf("%s: victim special_small_blocks %s %s, want 0 local", what, v, src)
		}
		if v, src := prop(t, ds, "special_small_blocks"); v != "1048576" || src != "local" {
			t.Errorf("%s: real window not closed: %s %s\n%s", what, v, src, r.raw)
		}
		for d, want := range journals {
			out := run(t, "zfs", "get", "-H", "-o", "value", "zfs-tierd:window", d)
			if out != want+"\n" {
				t.Errorf("%s: journal of %s changed: %q", what, d, out)
			}
			found := false
			for _, l := range r.logs {
				if strings.HasPrefix(l.msg(), "tiering window journal on a dataset outside the configured trees") &&
					l.str("dataset") == d && l.str("journal") == want && l.str("level") == "WARN" {
					found = true
				}
			}
			if !found {
				t.Errorf("%s: %s not reported:\n%s", what, d, r.raw)
			}
		}
	}

	// The forged line alone (it would restore the victim to 16M).
	openWindow()
	r := cli(t, nil, "--config", cfg, "recover")
	if r.code != 0 {
		t.Errorf("recover exit %d:\n%s", r.code, r.raw)
	}
	check("recover", r)

	// A tab in another journal must not fail every recovery.
	asNobody(evil2, "x\ty")
	journals[evil2] = "x\ty"
	openWindow()
	r = cli(t, nil, "--config", cfg, "recover")
	if r.code != 0 {
		t.Errorf("recover exit %d:\n%s", r.code, r.raw)
	}
	check("recover with tab", r)

	openWindow()
	r = cli(t, nil, "--config", cfg, "--now", "run-once")
	if r.code != 0 || r.find("recover failed; not moving anything") != nil {
		t.Errorf("run-once exit %d:\n%s", r.code, r.raw)
	}
	check("run-once", r)
}

// SIGHUP (the SSH connection of a
// run-once dropped) while a window is open stops the run like SIGTERM:
// the window is closed, exit 128 + 1, no ERROR.
func TestWindowSIGHUP(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "sighup")
	writeRandom(t, mp+"/a.bin", MiB)
	poolSync(t)
	hook := filepath.Join(t.TempDir(), "hook")
	// The hook runs inside the window; its parent is zfs-tierd.
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nkill -HUP $PPID\nsleep 0.5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := cliEnv(t, []string{mover.WindowHookEnv + "=" + hook}, nil, "--config", config(t, ds, ""), "--now", "run-once")
	if s := r.find("stopped by signal"); r.code != 129 || s == nil || s.str("signal") != "SIGHUP" || s.str("level") != "WARN" {
		t.Errorf("exit %d:\n%s", r.code, r.raw)
	}
	for _, rec := range r.logs {
		if rec.str("level") == "ERROR" {
			t.Errorf("ERROR after SIGHUP: %v", rec)
		}
	}
	expectClosed(t, ds)
}

// A reader of the log that quits while the run goes on (`| head`)
// must not kill the run with SIGPIPE: it completes, the window is closed.
func TestWindowClosedStderr(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "sigpipe")
	writeRandom(t, mp+"/a.bin", MiB)
	writeRandom(t, mp+"/b.bin", MiB)
	poolSync(t)
	cmd := tierd(t, "--log-format", "json", "--debug", "--lock", filepath.Join(t.TempDir(), "lock"),
		"--config", config(t, ds, ""), "--now", "run-once")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var seen []string
	sc := bufio.NewScanner(stderr)
	for sc.Scan() {
		seen = append(seen, sc.Text())
		if strings.Contains(sc.Text(), "member roots held during the window") {
			break
		}
	}
	stderr.Close() // the reader quits with the window (about to be) open
	err = cmd.Wait()
	if err != nil {
		t.Errorf("run-once: %v (state %v)\n%s", err, cmd.ProcessState, strings.Join(seen, "\n"))
	}
	expectClosed(t, ds)
	for _, f := range []string{"a.bin", "b.bin"} {
		if pl := placement(t, ds, mp)[f]; pl != onHDD {
			t.Errorf("%s: %s, want on the HDDs", f, pl)
		}
	}
}
