package scan

import (
	"strings"

	"golang.org/x/sys/unix"
)

// Messages of the capability self-test.
const (
	// CapsMsg is the error when capabilities the mover cannot work
	// without are missing: no window could be opened (CAP_SYS_ADMIN) or
	// files of other users would be skipped every night
	// (CAP_DAC_OVERRIDE).
	CapsMsg = "zfs-tierd lacks capabilities it cannot work without: nothing is moved"
	// CapsFix is the suggestion for CapsMsg.
	CapsFix = "run zfs-tierd as root with CAP_SYS_ADMIN and CAP_DAC_OVERRIDE (the shipped unit keeps them; " +
		"an override of CapabilityBoundingSet= must keep them too)"
	// FownerMsg is the warning without CAP_FOWNER.
	FownerMsg = "CAP_FOWNER is missing: moving a file of another user updates its access time"
	// FownerFix is the suggestion for FownerMsg.
	FownerFix = "run zfs-tierd as root with CAP_FOWNER (the shipped unit keeps it)"
)

// CapsError names the missing capabilities.
type CapsError struct {
	Cause string
}

func (e *CapsError) Error() string { return CapsMsg + ": " + e.Cause }

// CapsAccess is the self-test of the capabilities every run needs:
// CAP_SYS_ADMIN for the ZFS ioctls (zfs set opens the windows) and
// CAP_DAC_OVERRIDE to scan and rewrite files of other users. It fails
// with a *CapsError naming each missing one. An unreadable status file
// passes (the run fails loudly later). procRoot is "/proc" outside of
// tests.
func CapsAccess(procRoot string) error {
	eff, ok := effectiveCaps(procRoot)
	if !ok {
		return nil
	}
	var causes []string
	for _, c := range []struct {
		bit  uint
		name string
	}{{unix.CAP_SYS_ADMIN, "CAP_SYS_ADMIN"}, {unix.CAP_DAC_OVERRIDE, "CAP_DAC_OVERRIDE"}} {
		if eff&(1<<c.bit) == 0 {
			causes = append(causes, c.name+" is missing")
		}
	}
	if len(causes) == 0 {
		return nil
	}
	return &CapsError{Cause: strings.Join(causes, "; ")}
}

// FownerAccess reports whether the own process has CAP_FOWNER (O_NOATIME
// on files of other users); true if it cannot be read.
func FownerAccess(procRoot string) bool {
	eff, ok := effectiveCaps(procRoot)
	return !ok || eff&(1<<unix.CAP_FOWNER) != 0
}
