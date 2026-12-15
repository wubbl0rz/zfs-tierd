package caps

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// childEnv makes the test binary the helper of TestLimit: it limits its
// capabilities and prints the sets of its threads and of a program it
// starts afterwards.
const childEnv = "ZFS_TIERD_CAPS_TEST_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(childEnv) != "" {
		os.Exit(limitChild())
	}
	os.Exit(m.Run())
}

func limitChild() int {
	// A thread of its own that sleeps through Limit: the drop must
	// reach every thread, not only the calling one.
	locked := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		close(locked)
		select {}
	}()
	<-locked
	if err := Limit(); err != nil {
		fmt.Println("limit:", err)
		return 1
	}
	tasks, _ := filepath.Glob("/proc/self/task/*/status")
	for _, p := range tasks {
		b, _ := os.ReadFile(p)
		fmt.Print(capLines("thread", string(b)))
	}
	b, err := exec.Command("/bin/cat", "/proc/self/status").Output()
	if err != nil {
		fmt.Println("cat:", err)
		return 1
	}
	fmt.Print(capLines("program", string(b)))
	return 0
}

// capLines returns "<who> <field> <hex>" for the capability sets of a
// /proc/<pid>/status text.
func capLines(who, status string) string {
	var sb strings.Builder
	for l := range strings.Lines(status) {
		k, v, _ := strings.Cut(l, ":")
		if k == "CapPrm" || k == "CapEff" || k == "CapBnd" {
			fmt.Fprintf(&sb, "%s %s %s\n", who, k, strings.TrimSpace(v))
		}
	}
	return sb.String()
}

// Limit as root of a new user namespace: every thread and a program run
// afterwards keep exactly Needed in their bounding, permitted and
// effective sets.
func TestLimit(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), childEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Skipf("no user namespace: %v", err)
		}
		t.Fatalf("%v\n%s", err, out)
	}
	threads, program := 0, 0
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 3 {
			t.Fatalf("output: %q", sc.Text())
		}
		v, err := strconv.ParseUint(f[2], 16, 64)
		if err != nil {
			t.Fatal(err)
		}
		if v != Mask() {
			t.Errorf("%s %s = %016x, want %016x", f[0], f[1], v, Mask())
		}
		if f[0] == "thread" {
			threads++
		} else {
			program++
		}
	}
	if threads < 2*3 || program != 3 {
		t.Errorf("want sets of 2+ threads and the program:\n%s", out)
	}
}

// Without CAP_SETPCAP (a normal user) Limit fails with an error instead
// of half-dropping silently or crashing.
func TestLimitUnprivileged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as root")
	}
	if err := Limit(); err == nil || !errors.Is(err, syscall.EPERM) {
		t.Errorf("Limit = %v, want EPERM", err)
	}
}
