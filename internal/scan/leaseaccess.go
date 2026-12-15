package scan

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Messages of the open-file self-test.
const (
	// BlindMsg is the error when the mover cannot probe files for other
	// openers: their writers would be invisible and their files moved
	// while they write.
	BlindMsg = "cannot probe files for other openers (file leases are not available): nothing is moved"
	// BlindFix is the suggestion for BlindMsg.
	BlindFix = "run zfs-tierd as root with CAP_LEASE (the shipped unit keeps it) and leases enabled: sysctl fs.leases-enable=1"
)

// BlindError says that open files cannot be probed.
type BlindError struct {
	Cause string
}

func (e *BlindError) Error() string { return BlindMsg + ": " + e.Cause }

// IsBlind tells whether err is (or wraps) a *BlindError.
func IsBlind(err error) bool {
	var b *BlindError
	return errors.As(err, &b)
}

// capLease is the bit of CAP_LEASE (linux/capability.h).
const capLease = 28

// LeaseAccess is the self-test of the open-file detection, run before any
// plan: the detection takes a read lease on every file it probes
// (rewrite.Root.Probe), which needs leases enabled
// (/proc/sys/fs/leases-enable) and, for files of other users, CAP_LEASE.
// It fails with a *BlindError naming every cause found. procRoot is
// "/proc" outside of tests.
func LeaseAccess(procRoot string) error {
	var causes []string
	if caps, ok := effectiveCaps(procRoot); ok && caps&(1<<capLease) == 0 {
		causes = append(causes, "CAP_LEASE is missing")
	}
	if b, err := os.ReadFile(filepath.Join(procRoot, "sys", "fs", "leases-enable")); err == nil && strings.TrimSpace(string(b)) == "0" {
		causes = append(causes, "leases are disabled (fs.leases-enable=0)")
	}
	if len(causes) == 0 {
		return nil
	}
	return &BlindError{Cause: strings.Join(causes, "; ")}
}

// effectiveCaps reads CapEff of the own process.
func effectiveCaps(procRoot string) (uint64, bool) {
	v, ok := statusField(filepath.Join(procRoot, "self", "status"), "CapEff")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 16, 64)
	return n, err == nil
}

// statusField returns the value of name in a /proc/<pid>/status file.
func statusField(path, name string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if ok && k == name {
			return strings.TrimSpace(v), true
		}
	}
	return "", false
}
