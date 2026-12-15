package zfs

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// KilledError: a tool (zdb, the rewrite child) ended by SIGKILL that
// zfs-tierd did not send: the kernel's OOM killer, the unit's MemoryMax,
// or someone's kill -9. OOM says which, from the oom_kill counter of
// zfs-tierd's cgroup (WatchOOM): without it a kill -9 would be reported
// as out of memory.
type KilledError struct {
	Tool string // "zdb", "the rewrite child"
	Err  error  // the wait error ("signal: killed")
	OOM  OOMKill
}

// OOMKill is what the cgroup's oom_kill counter says about a SIGKILL.
type OOMKill int

const (
	// OOMUnknown: the counter cannot be read (cgroup v1, no memory
	// controller, the root cgroup).
	OOMUnknown OOMKill = iota
	// OOMYes: the counter went up while the tool ran.
	OOMYes
	// OOMNo: the counter stayed: killed by someone else.
	OOMNo
)

func (e *KilledError) Error() string {
	switch e.OOM {
	case OOMYes:
		return fmt.Sprintf("%s was killed by the OOM killer (signal 9): out of memory (OOM killer or MemoryMax)", e.Tool)
	case OOMNo:
		return fmt.Sprintf("%s was killed by SIGKILL from outside (not the OOM killer: the cgroup's oom_kill count did not change)", e.Tool)
	}
	return fmt.Sprintf("%s was killed by SIGKILL (out of memory or killed externally)", e.Tool)
}

func (e *KilledError) Unwrap() error { return e.Err }

// cgroupRoot and procSelfCgroup locate zfs-tierd's cgroup (v2); variables
// for tests.
var (
	cgroupRoot     = "/sys/fs/cgroup"
	procSelfCgroup = "/proc/self/cgroup"
)

// oomKills reads the oom_kill counter of memory.events of zfs-tierd's
// own cgroup v2. It counts the processes of the cgroup and its children
// killed by any OOM killer (the cgroup's limit or the system's), so it
// covers the tools zfs-tierd starts (they stay in its cgroup). ok is
// false if it cannot be read. A variable for tests.
var oomKills = func() (n uint64, ok bool) {
	b, err := os.ReadFile(procSelfCgroup)
	if err != nil {
		return 0, false
	}
	var path string
	for _, line := range strings.Split(string(b), "\n") {
		if rest, found := strings.CutPrefix(line, "0::"); found {
			path = rest
		}
	}
	if path == "" {
		return 0, false
	}
	return readOOMKills(filepath.Join(cgroupRoot, filepath.Clean("/"+path), "memory.events"))
}

// readOOMKills reads the oom_kill line of a memory.events file.
func readOOMKills(file string) (uint64, bool) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, found := strings.CutPrefix(line, "oom_kill "); found {
			n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// OOMWatch is the oom_kill count before a tool started (WatchOOM).
type OOMWatch struct {
	n  uint64
	ok bool
}

// WatchOOM samples the oom_kill counter before a tool starts.
func WatchOOM() OOMWatch {
	n, ok := oomKills()
	return OOMWatch{n: n, ok: ok}
}

// Killed returns the KilledError of tool, ended by a SIGKILL zfs-tierd
// did not send (wait error err), with what the counter says now.
func (w OOMWatch) Killed(tool string, err error) *KilledError {
	ke := &KilledError{Tool: tool, Err: err}
	if n, ok := oomKills(); ok && w.ok {
		ke.OOM = OOMNo
		if n > w.n {
			ke.OOM = OOMYes
		}
	}
	return ke
}

// OOMHint sizes the memory a run needs (measured 2026-12-05, ZFS 2.4.4).
const OOMHint = "zfs-tierd needs about 0.3 GB RAM per million files of the planned pool " +
	"(0.55 GB on the first night), zdb about 0.6 GB flat plus up to 1.3 GB per million dedup'd " +
	"and 0.15 GB per million block-cloned blocks of the pool; MemoryMax=: 1 GB + 0.6 GB per million files; " +
	"`journalctl -k | grep -i oom` shows the OOM killer"

// OOMFix are the suggested remedies.
var OOMFix = []string{
	"systemctl edit zfs-tierd   # raise or remove MemoryMax= (e.g. MemoryMax=8G), or add Environment=GOGC=50",
}

// Killed reports whether err wraps a *KilledError and returns the
// message ("zdb was killed by the OOM killer …") and the log attributes:
// with the sizing hint and the fixes unless the cgroup shows that no OOM
// kill happened.
func Killed(err error) (msg string, attrs []any, ok bool) {
	var ke *KilledError
	if !errors.As(err, &ke) {
		return "", nil, false
	}
	attrs = []any{"err", err}
	if ke.OOM == OOMNo {
		return ke.Error(), attrs, true
	}
	attrs = append(attrs, "hint", OOMHint)
	for _, f := range OOMFix {
		attrs = append(attrs, "fix", f)
	}
	return ke.Error(), attrs, true
}

// SIGKILLed tells whether err is the wait error of a process ended by
// SIGKILL.
func SIGKILLed(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL
}
