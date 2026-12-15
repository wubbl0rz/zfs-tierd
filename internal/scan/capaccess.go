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
	CapsMsg = "missing capabilities: nothing moved"
	// CapsFix is the suggestion for CapsMsg.
	CapsFix = "systemctl edit zfs-tierd   # keep CAP_SYS_ADMIN, CAP_DAC_OVERRIDE"
	// FownerMsg is the warning without CAP_FOWNER.
	FownerMsg = "CAP_FOWNER missing: moves update the access time of other users' files"
	// FownerFix is the suggestion for FownerMsg.
	FownerFix = "systemctl edit zfs-tierd   # keep CAP_FOWNER"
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
