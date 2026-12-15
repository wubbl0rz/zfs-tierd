// Package rewrite rewrites files with the ZFS_IOC_REWRITE ioctl, the call
// behind `zfs rewrite`, on file descriptors opened beneath the mountpoint
// of a tree member.
//
// The ioctls run in a child process (a re-exec of our own binary, Child)
// so the watchdog can kill a rewrite that takes too long (Runner); the
// parent hands over the files as JSON on stdin and reads one result per
// file from stdout.
package rewrite

import (
	"unsafe"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/zfs"
)

// Args is zfs_rewrite_args_t (include/sys/fs/zfs.h):
//
//	typedef struct zfs_rewrite_args {
//		uint64_t	off;
//		uint64_t	len;
//		uint64_t	flags;
//		uint64_t	arg;
//	} zfs_rewrite_args_t;
//	#define	ZFS_IOC_REWRITE		_IOW(0x83, 3, zfs_rewrite_args_t)
//
// Identical in the tags zfs-2.4.1, zfs-2.4.4, zfs-2.4.5 and in master
// (checked 2026-12-05). The Linux handler is zpl_ioctl_rewrite
// (module/os/linux/zfs/zpl_file.c): it needs a file opened for writing
// (else EBADF) and calls zfs_rewrite(zp, off, len, flags, arg)
// (module/zfs/zfs_vnops.c), which returns EINVAL for a flag it does not
// know or arg != 0, ENOTSUP for PHYSICAL while the pool feature
// physical_rewrite is disabled, EROFS on a read-only filesystem, EDQUOT
// for an owner at its quota, and EINTR when a signal is pending (checked
// after every chunk of at most 32 MiB). len 0 means "to the end of the
// file"; holes are skipped.
type Args struct {
	Off, Len, Flags, Arg uint64
}

// Flags of zfs_rewrite_args_t.
const (
	// FlagPhysical keeps the logical birth time (zfs rewrite -P; 2.4.0+,
	// needs the pool feature physical_rewrite).
	FlagPhysical uint64 = 0x1
	// FlagSkipSnapshot skips blocks shared with the newest snapshot (zfs
	// rewrite -S; 2.4.5+). Never used.
	FlagSkipSnapshot uint64 = 0x2
	// FlagSkipBRT skips block-cloned blocks (zfs rewrite -C; 2.4.5+).
	FlagSkipBRT uint64 = 0x4
)

// ioc encodes a Linux ioctl number (include/uapi/asm-generic/ioctl.h:
// dir << 30 | size << 16 | type << 8 | nr; _IOW has dir 1, "write" from
// the caller to the kernel).
func ioc(dir, typ, nr, size uintptr) uintptr { return dir<<30 | size<<16 | typ<<8 | nr }

// IocRewrite is ZFS_IOC_REWRITE: _IOW(0x83, 3, zfs_rewrite_args_t) =
// 0x40208303 on Linux (32-byte argument).
var IocRewrite = ioc(1, 0x83, 3, unsafe.Sizeof(Args{}))

// maxEINTR bounds the retries of an ioctl that returned EINTR: a signal
// other than SIGKILL (the watchdog) must not cut a rewrite short; a
// retry rewrites the range from its start (the chunks already done are
// rewritten again, which changes nothing).
const maxEINTR = 5

// ioctl calls ZFS_IOC_REWRITE on fd once; a variable for tests (no
// ZFS).
var ioctl = func(fd int, a *Args) error {
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), IocRewrite, uintptr(unsafe.Pointer(a)))
	if e != 0 {
		return e
	}
	return nil
}

// rewriteRetry calls ZFS_IOC_REWRITE and retries it after EINTR (at
// most maxEINTR calls).
func rewriteRetry(fd int, a *Args) error {
	var err error
	for range maxEINTR {
		if err = ioctl(fd, a); err != unix.EINTR {
			break
		}
	}
	return err
}

// Capabilities are the flags the loaded kernel module accepts: zfs_rewrite
// returns EINVAL for flags it does not know (2.4.4 accepts only PHYSICAL,
// 2.4.5 also SKIP_SNAPSHOT and SKIP_BRT). Detected from the kernel module
// version (/sys/module/zfs/version, the kmod line of `zfs version`), never
// from the userland: after a package update both differ until the reboot,
// and only the module counts.
type Capabilities struct {
	Physical     bool // FlagPhysical
	SkipCloned   bool // FlagSkipBRT
	SkipSnapshot bool // FlagSkipSnapshot
}

// CapabilitiesFor returns the capabilities of kernel module kmod.
func CapabilitiesFor(kmod zfs.Version) Capabilities {
	skip := kmod.AtLeastPatch(zfs.SkipFlagsRelease)
	return Capabilities{Physical: kmod.AtLeast(2, 4), SkipCloned: skip, SkipSnapshot: skip}
}

// Flags are the optional behaviors of one rewrite. Skipping
// snapshot-shared blocks is never asked for: the block selection leaves
// them out itself (birth txg vs createtxg), on every version.
type Flags struct {
	Physical   bool // FlagPhysical (-P)
	SkipCloned bool // FlagSkipBRT (-C)
}

// Bits returns the ioctl flags of fl.
func (fl Flags) Bits() uint64 {
	var b uint64
	if fl.Physical {
		b |= FlagPhysical
	}
	if fl.SkipCloned {
		b |= FlagSkipBRT
	}
	return b
}

// String is fl in the `zfs rewrite` notation ("-C -P", "" for none), for
// logs.
func (fl Flags) String() string {
	switch {
	case fl.SkipCloned && fl.Physical:
		return "-C -P"
	case fl.SkipCloned:
		return "-C"
	case fl.Physical:
		return "-P"
	}
	return ""
}

// Check returns an error if caps lack a flag of fl.
func (caps Capabilities) Check(fl Flags) error {
	if fl.Physical && !caps.Physical {
		return errUnsupported("physical (-P)")
	}
	if fl.SkipCloned && !caps.SkipCloned {
		return errUnsupported("skip cloned (-C)")
	}
	return nil
}

type errUnsupported string

func (e errUnsupported) Error() string {
	return "rewrite flag " + string(e) + " is not supported by the loaded ZFS kernel module"
}
