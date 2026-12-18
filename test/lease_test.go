//go:build integration

package test

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// leaseEnv makes the test binary hold read leases on the files of the
// directory it names whose names start with "l" (leaseHolder).
const leaseEnv = "ZFS_TIERD_IT_LEASE_DIR"

// leaseHolder is the helper process of TestLeasedFiles: it holds a read
// lease (F_SETLEASE F_RDLCK) on every file of dir starting with "l" and
// never lets go (SIGIO is caught and ignored by the Go runtime).
func leaseHolder(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), "l") {
			continue
		}
		fd, err := unix.Open(filepath.Join(dir, e.Name()), unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err == nil {
			_, err = unix.FcntlInt(uintptr(fd), unix.F_SETLEASE, unix.F_RDLCK)
		}
		if err != nil {
			fmt.Println(e.Name(), err)
			os.Exit(1)
		}
	}
	fmt.Println("ready")
	for {
		time.Sleep(time.Hour)
	}
}

// Files an unprivileged user holds read leases on count as open: the
// run skips them, moves the others and ends done with exit 0, far within
// the batch watchdog (max_seconds 5 + 10 s). Before, each leased file
// cost the rewrite child 3 s of retries: the watchdog failed the dataset
// (audit M1). The probe sees the leases in /proc/locks and never opens
// the files for writing, so no lease break starts.
func TestLeasedFiles(t *testing.T) {
	const leased, free = 40, 4
	ds, mp := dataset(t, "lease")
	dir := mp + "/u"
	for i := range leased {
		writeRandom(t, fmt.Sprintf("%s/l%02d.bin", dir, i), 64<<10)
	}
	for i := range free {
		writeRandom(t, fmt.Sprintf("%s/f%02d.bin", dir, i), 64<<10)
	}
	run(t, "chown", "-R", "65534:65534", dir)
	poolSync(t)

	// The test binary's own directory is root's alone: nobody runs a copy.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bdir, err := os.MkdirTemp("/var/tmp", "zfs-tierd-it-lease.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(bdir) })
	if err := os.Chmod(bdir, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, "cp", self, bdir+"/holder")
	h := exec.Command(bdir + "/holder")
	h.Env = append(os.Environ(), leaseEnv+"="+dir)
	h.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	out, err := h.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Process.Kill(); h.Wait() })
	if line, _ := bufio.NewReader(out).ReadString('\n'); strings.TrimSpace(line) != "ready" {
		t.Fatalf("holder did not start: %q", line)
	}

	start := time.Now()
	r := cli(t, nil, "--config", config(t, ds, ""), "--now", "run-once")
	took := time.Since(start)
	d := r.find("mover done")
	t.Logf("run-once: %v, exit %d, moved %d, skipped open at the plan %q, in the batches %d; %q",
		took.Round(100*time.Millisecond), r.code, d.num("moved.files"), r.find("plan").str("skipped.open_for_writing"),
		d.num("skipped.open_for_writing"), r.find("run finished").msg())
	if r.code != 0 || took > 10*time.Second || strings.Contains(r.raw, "watchdog") {
		t.Fatalf("exit %d after %v:\n%s", r.code, took, r.raw)
	}
	if d.num("moved.files") != free {
		t.Errorf("mover done: %v", d)
	}
	if p := r.must(t, "plan"); !strings.HasPrefix(p.str("skipped.open_for_writing"), strconv.Itoa(leased)+" ") {
		t.Errorf("plan: %v", p)
	}
	if f := r.must(t, "run finished"); f.num("errors") != 0 || strings.Contains(f.msg(), "fail") {
		t.Errorf("run finished: %v", f)
	}
	want := map[string]place{}
	for i := range leased {
		want[fmt.Sprintf("u/l%02d.bin", i)] = onSSD
	}
	for i := range free {
		want[fmt.Sprintf("u/f%02d.bin", i)] = onHDD
	}
	expectPlaces(t, placement(t, ds, mp), want)

	// No break started: every lease of the holder is still active.
	locks, err := os.ReadFile("/proc/locks")
	if err != nil {
		t.Fatal(err)
	}
	pid := strconv.Itoa(h.Process.Pid)
	active := 0
	for l := range strings.Lines(string(locks)) {
		if f := strings.Fields(l); len(f) >= 5 && f[1] == "LEASE" && f[4] == pid {
			if f[2] != "ACTIVE" {
				t.Errorf("lease broken: %s", l)
			}
			active++
		}
	}
	if active != leased {
		t.Errorf("%d leases held, want %d", active, leased)
	}
}
