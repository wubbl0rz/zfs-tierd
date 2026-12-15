//go:build integration

package test

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/scan"
)

// mmapEnv makes the test binary a writer that maps a file shared and
// writable, closes the fd and keeps writing through the mapping.
const mmapEnv = "ZFS_TIERD_IT_MMAP"

// mmapWriter is the helper process of TestMmapWriter.
func mmapWriter(path string) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	st, _ := f.Stat()
	m, err := syscall.Mmap(int(f.Fd()), 0, int(st.Size()), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	f.Close() // no fd left: only the mapping
	fmt.Println("ready")
	for i := 0; ; i++ {
		m[(i*4096)%len(m)]++
		time.Sleep(10 * time.Millisecond)
	}
}

// A process that maps a file MAP_SHARED with PROT_WRITE,
// closes the fd and keeps writing has no fd of it; the mapping keeps
// the file's write count, so the read-lease probe sees it as open for
// writing.
func TestMmapWriter(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "mmap")
	writeRandom(t, mp+"/mm.bin", 2*MiB)
	writeRandom(t, mp+"/other.bin", 2*MiB)
	poolSync(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), mmapEnv+"="+mp+"/mm.bin")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	if line, _ := bufio.NewReader(out).ReadString('\n'); strings.TrimSpace(line) != "ready" {
		t.Fatalf("mmap writer: %q", line)
	}
	pid := strconv.Itoa(cmd.Process.Pid)
	fds, _ := os.ReadDir("/proc/" + pid + "/fd")
	for _, fd := range fds {
		if l, _ := os.Readlink("/proc/" + pid + "/fd/" + fd.Name()); l == mp+"/mm.bin" {
			t.Fatalf("writer still holds fd %s", fd.Name())
		}
	}

	cfg := config(t, ds, "")
	dr := cli(t, nil, "--config", cfg, "run-once", "--dry-run")
	if dr.code != 0 {
		t.Fatalf("dry run exit %d:\n%s", dr.code, dr.raw)
	}
	if p := dr.must(t, "plan"); !strings.HasPrefix(p.str("skipped.open_for_writing"), "1 ") || p.num("move.files") != 1 {
		t.Errorf("dry run plan: %v", p)
	}
	runOnce(t, cfg)
	expectPlaces(t, placement(t, ds, mp), map[string]place{"mm.bin": onSSD, "other.bin": onHDD})
}

// Without CAP_LEASE or with leases disabled the self-test
// stops every command before the first plan (ERROR with cause and fix,
// exit 1), check reports it as an error. The reason: a writer of
// another user (like an LXC container process) would be invisible and
// its file moved; with leases it is seen.
func TestBlindSelfTest(t *testing.T) {
	ds, mp := dataset(t, "blind")
	writeRandom(t, mp+"/held.bin", 2*MiB)
	poolSync(t)
	// A writer of another user.
	h := exec.Command("setpriv", "--reuid", "54321", "--regid", "54321", "--clear-groups",
		"sh", "-c", `exec 3>>"$1"; echo ready; exec sleep 600`, "sh", mp+"/held.bin")
	run(t, "chmod", "666", mp+"/held.bin")
	out, err := h.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Process.Kill(); h.Wait() })
	if line, _ := bufio.NewReader(out).ReadString('\n'); strings.TrimSpace(line) != "ready" {
		t.Fatalf("holder: %q", line)
	}
	cfg := config(t, ds, "")
	state := filepath.Dir(cfg)
	leases, err := os.ReadFile("/proc/sys/fs/leases-enable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.WriteFile("/proc/sys/fs/leases-enable", leases, 0o644) })
	for _, c := range []struct {
		name   string
		wrap   []string
		cause  string
		leases string
	}{
		{"no CAP_LEASE", []string{"setpriv", "--bounding-set", "-lease"}, "CAP_LEASE is missing", "1"},
		{"leases disabled", nil, "fs.leases-enable=0", "0"},
	} {
		if err := os.WriteFile("/proc/sys/fs/leases-enable", []byte(c.leases), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, cmdArgs := range [][]string{
			{"run-once", "--dry-run"}, {"--now", "run-once", "--lock", filepath.Join(t.TempDir(), "lock")}, {"check"},
		} {
			args := append(append(slices.Clone(c.wrap), bin, "--log-format", "json", "--state-dir", state, "--config", cfg), cmdArgs...)
			b, err := exec.Command(args[0], args[1:]...).CombinedOutput()
			s := string(b)
			code := 0
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			}
			if code != 1 || !strings.Contains(s, scan.BlindMsg) || !strings.Contains(s, c.cause) {
				t.Errorf("%s, %s: exit %d (%v):\n%s", c.name, cmdArgs[len(cmdArgs)-1], code, err, s)
			}
			if strings.Contains(s, `"msg":"plan"`) || strings.Contains(s, "would move") {
				t.Errorf("%s, %s: planned:\n%s", c.name, cmdArgs[len(cmdArgs)-1], s)
			}
		}
	}
	if err := os.WriteFile("/proc/sys/fs/leases-enable", leases, 0o644); err != nil {
		t.Fatal(err)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"held.bin": onSSD})
	// With all capabilities the writer of the other user is seen.
	r := runOnce(t, cfg)
	if p := r.must(t, "plan"); !strings.HasPrefix(p.str("skipped.open_for_writing"), "1 ") {
		t.Errorf("plan: %v", p)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"held.bin": onSSD})
}

// Under a seccomp filter that blocks openat2 (systemd's
// RestrictSUIDSGID=yes answers ENOSYS) no file can be opened: every
// command stops before the first plan with an ERROR naming the cause
// and the fix (exit 1), check reports it as an error. Without the
// self-test every file looked changed since the plan and the run ended
// with exit 0.
func TestOpenat2Blocked(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "openat2")
	writeRandom(t, mp+"/a.bin", 2*MiB)
	poolSync(t)
	cfg := config(t, ds, "")
	state := filepath.Dir(cfg)
	for _, cmdArgs := range [][]string{
		{"run-once", "--dry-run"}, {"--now", "run-once", "--lock", filepath.Join(t.TempDir(), "lock")}, {"check"},
	} {
		args := append([]string{"systemd-run", "--quiet", "--wait", "--pipe", "--collect", "-p", "RestrictSUIDSGID=yes",
			bin, "--log-format", "json", "--state-dir", state, "--config", cfg}, cmdArgs...)
		b, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		s := string(b)
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		name := cmdArgs[len(cmdArgs)-1]
		if code != 1 || !strings.Contains(s, `"level":"ERROR"`) || !strings.Contains(s, scan.Openat2Msg) ||
			!strings.Contains(s, "ENOSYS") || !strings.Contains(s, `"fix":"systemctl edit zfs-tierd   # allow openat2"`) {
			t.Errorf("%s: exit %d (%v):\n%s", name, code, err, s)
		}
		if strings.Contains(s, `"msg":"plan"`) || strings.Contains(s, "would move") {
			t.Errorf("%s: planned:\n%s", name, s)
		}
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"a.bin": onSSD})
}

// Without CAP_SYS_ADMIN (no window opens) or CAP_DAC_OVERRIDE (files of
// other users are never moved) every command stops before the first
// plan with an ERROR naming the capability and the fix (exit 1); check
// reports it as an error. Without the self-test a missing
// CAP_DAC_OVERRIDE left files of other users on the SSD with exit 0.
func TestCapsSelfTest(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "capself")
	writeRandom(t, mp+"/priv/u.bin", 2*MiB)
	for _, p := range []string{mp + "/priv/u.bin", mp + "/priv"} {
		if err := os.Chown(p, 54321, 54321); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(mp+"/priv/u.bin", 0o600); err != nil {
		t.Fatal(err)
	}
	poolSync(t)
	cfg := config(t, ds, "")
	state := filepath.Dir(cfg)
	for _, c := range []struct{ drop, cause string }{
		{"-dac_override", "CAP_DAC_OVERRIDE is missing"},
		{"-sys_admin", "CAP_SYS_ADMIN is missing"},
	} {
		for _, cmdArgs := range [][]string{
			{"run-once", "--dry-run"}, {"--now", "run-once", "--lock", filepath.Join(t.TempDir(), "lock")}, {"check"},
		} {
			args := []string{"setpriv", "--bounding-set", c.drop, bin, "--log-format", "json", "--state-dir", state, "--config", cfg}
			b, err := exec.Command(args[0], append(args[1:], cmdArgs...)...).CombinedOutput()
			s := string(b)
			code := 0
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			}
			name := strings.TrimPrefix(strings.Join(cmdArgs[:min(2, len(cmdArgs))], " "), "--now ")
			if code != 1 || !strings.Contains(s, scan.CapsMsg) || !strings.Contains(s, c.cause) {
				t.Errorf("%s, %s: exit %d (%v):\n%s", c.drop, name, code, err, s)
			}
			if strings.Contains(s, `"msg":"plan"`) || strings.Contains(s, "would move") {
				t.Errorf("%s, %s: planned:\n%s", c.drop, name, s)
			}
		}
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"priv/u.bin": onSSD})
}
