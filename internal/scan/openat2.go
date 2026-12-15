package scan

import (
	"errors"

	"golang.org/x/sys/unix"
)

// Messages of the openat2 self-test.
const (
	// Openat2Msg is the error when openat2 fails: the scan and the
	// rewrite open every file with it (no symlinks, no mount crossing),
	// so every file would look changed since the plan.
	Openat2Msg = "openat2 is blocked: files cannot be opened safely, nothing is moved"
	// Openat2Fix is the suggestion for Openat2Msg.
	Openat2Fix = "remove the seccomp filter that blocks openat2 from the unit: RestrictSUIDSGID=yes, or a SystemCallFilter= without openat2 (systemctl edit zfs-tierd)"
)

// Openat2Error says that openat2 fails.
type Openat2Error struct {
	// Cause is the error with its errno name, e.g. "ENOSYS: function
	// not implemented" (systemd's RestrictSUIDSGID=).
	Cause string
}

func (e *Openat2Error) Error() string { return Openat2Msg + ": " + e.Cause }

// openat2Root opens "." beneath "/" with the resolve flags of the scan and
// the rewrite; tests replace it.
var openat2Root = func() error {
	root, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	fd, err := openat2(root, ".", unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	return unix.Close(fd)
}

// Openat2Access is the self-test of openat2, run before any plan. A
// seccomp filter fails every call alike (ENOSYS or EPERM), so one probe on
// "/" stands for every file. It fails with an *Openat2Error.
func Openat2Access() error {
	err := openat2Root()
	if err == nil {
		return nil
	}
	cause := err.Error()
	var errno unix.Errno
	if errors.As(err, &errno) && unix.ErrnoName(errno) != "" {
		cause = unix.ErrnoName(errno) + ": " + cause
	}
	return &Openat2Error{Cause: cause}
}
