// Package caps limits zfs-tierd and the programs it runs to the Linux
// capabilities they need.
package caps

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Cap is a Linux capability.
type Cap struct {
	Bit  int
	Name string // as in capabilities(7) and systemd's CapabilityBoundingSet=
}

// Needed are the capabilities of zfs-tierd and its children (zfs, zpool,
// zdb, smartctl, nvme, the rewrite child). The shipped unit's
// CapabilityBoundingSet= lists the same.
var Needed = []Cap{
	// The ZFS ioctls (zfs set and inherit, quotas) and nvme-cli.
	{unix.CAP_SYS_ADMIN, "CAP_SYS_ADMIN"},
	// Scan, probe and rewrite files and directories of other users,
	// also unreadable or read-only ones.
	{unix.CAP_DAC_OVERRIDE, "CAP_DAC_OVERRIDE"},
	// O_NOATIME on files of other users: a move keeps their atime.
	{unix.CAP_FOWNER, "CAP_FOWNER"},
	// The open-file probe's read lease on files of other users.
	{unix.CAP_LEASE, "CAP_LEASE"},
	// /proc/<pid>/exe of a root process with more capabilities than ours:
	// a running zfs send, PID 1 for the container check.
	{unix.CAP_SYS_PTRACE, "CAP_SYS_PTRACE"},
	// smartctl's ATA pass-through (SSD wear).
	{unix.CAP_SYS_RAWIO, "CAP_SYS_RAWIO"},
}

// Mask is the bit mask of Needed.
func Mask() uint64 {
	var m uint64
	for _, c := range Needed {
		m |= 1 << c.Bit
	}
	return m
}

// Limit drops every capability but Needed from the bounding set (what a
// program run later can get) and from the own permitted, effective and
// inheritable sets, on all threads. Dropping from the bounding set needs
// CAP_SETPCAP (under the shipped unit there is nothing left to drop
// there); without it the own sets are limited all the same. Builds with
// cgo cannot change all threads (ENOTSUP).
func Limit() error {
	keep := Mask()
	var bsetErr error
	for bit := 0; bit < 64 && bsetErr == nil; bit++ {
		in, err := unix.PrctlRetInt(unix.PR_CAPBSET_READ, uintptr(bit), 0, 0, 0)
		if err != nil {
			break // EINVAL: past the last capability of the kernel
		}
		if in == 1 && keep&(1<<bit) == 0 {
			if _, _, e := syscall.AllThreadsSyscall(unix.SYS_PRCTL, unix.PR_CAPBSET_DROP, uintptr(bit), 0); e != 0 {
				// The own sets below can still be limited.
				bsetErr = fmt.Errorf("drop capability %d from the bounding set: %w", bit, e)
			}
		}
	}
	hdr := []unix.CapUserHeader{{Version: unix.LINUX_CAPABILITY_VERSION_3}}
	data := make([]unix.CapUserData, 2)
	if err := unix.Capget(&hdr[0], &data[0]); err != nil {
		return errors.Join(bsetErr, fmt.Errorf("capget: %w", err))
	}
	for i := range data {
		k := uint32(keep >> (32 * i))
		data[i].Effective &= k
		data[i].Permitted &= k
		data[i].Inheritable &= k
	}
	if _, _, e := syscall.AllThreadsSyscall(unix.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr[0])), uintptr(unsafe.Pointer(&data[0])), 0); e != 0 {
		return errors.Join(bsetErr, fmt.Errorf("capset: %w", e))
	}
	return bsetErr
}
