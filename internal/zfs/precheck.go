package zfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// Unusable says why zfs-tierd cannot work with the ZFS of this host: no
// tools, no kernel module, too old. Every command logs it the same way.
type Unusable struct {
	Msg string
	Fix string // "" : none
	Err error  // nil: none
}

func (u *Unusable) Error() string { return u.Msg }

// The fixes of Unusable.
const (
	InstallFix = "zfs-tierd help --guide install"
	ModuleFix  = "modprobe zfs"
)

// ModuleMsg: the module is not loaded (Device or Module missing) or zfs
// cannot load it.
const ModuleMsg = "ZFS kernel module not loaded"

// NotFoundMsg says that tool (zfs, zpool, zdb) is missing.
func NotFoundMsg(tool string) string {
	return fmt.Sprintf("%s not found: zfs-tierd needs OpenZFS %s or newer", tool, MinVersion)
}

// TooOldMsg says that the OpenZFS version what is too old; what is "" when
// userland and kernel module are the same version.
func TooOldMsg(what string, v Version) string {
	if what != "" {
		what += " "
	}
	return fmt.Sprintf("OpenZFS %s%s is too old: zfs-tierd needs %s or newer", what, v, MinVersion)
}

// Probe is how Check looks for the tools and the device.
type Probe struct {
	// Find reports whether a tool (zfs, zpool, zdb) is installed.
	Find func(tool string) bool
	// Stat stats a path (os.Stat).
	Stat func(path string) error
}

// SystemProbe looks where every command zfs-tierd runs is looked up
// (Resolve).
var SystemProbe = Probe{
	Find: func(tool string) bool { return Resolve(tool) != tool },
	Stat: func(path string) error { _, err := os.Stat(path); return err },
}

// Device is the ZFS control device; Module exists while the kernel
// module is loaded. Both are checked: an unloaded module can leave a
// stale /dev/zfs behind (zfs then fails "to initialize the libzfs
// library", measured 2026-12-16 with 2.3.9).
const (
	Device = "/dev/zfs"
	Module = "/sys/module/zfs"
)

// Check is the precheck of every command that reads ZFS: the tools are
// installed, the kernel module is loaded, and both userland and module
// are at least MinVersion. A problem is an *Unusable; a cancelled ctx is
// returned as its error. It runs `zfs version` once (Versions).
func (c *Client) Check(ctx context.Context, p Probe) (Versions, error) {
	for _, tool := range []string{"zfs", "zpool", "zdb"} {
		if !p.Find(tool) {
			return Versions{}, &Unusable{Msg: NotFoundMsg(tool), Fix: InstallFix}
		}
	}
	for _, path := range []string{Device, Module} {
		if err := p.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return Versions{}, &Unusable{Msg: ModuleMsg, Fix: ModuleFix}
		}
	}
	return c.Usable(ctx)
}

// Usable returns the versions (Versions) if they are supported, else an
// *Unusable; a cancelled ctx is returned as its error.
func (c *Client) Usable(ctx context.Context) (Versions, error) {
	if c.Known != nil {
		return *c.Known, nil
	}
	out, err := c.R.Run(ctx, "zfs", "version")
	if ctx.Err() != nil {
		return Versions{}, context.Cause(ctx)
	}
	return usable(out, err)
}

// moduleText is what zfs prints when it cannot load the module.
const moduleText = "cannot be auto-loaded"

func usable(out []byte, runErr error) (Versions, error) {
	text := string(out)
	var ce *CmdError
	if errors.As(runErr, &ce) {
		text += "\n" + ce.Stderr
	}
	if strings.Contains(text, moduleText) {
		return Versions{}, &Unusable{Msg: ModuleMsg, Fix: ModuleFix}
	}
	if runErr != nil {
		return Versions{}, &Unusable{Msg: "cannot determine the ZFS version", Err: errors.New(oneLine(runErr.Error()))}
	}
	vs, err := ParseVersions(string(out))
	if err != nil {
		if vs.Userland.Major != 0 && vs.Kmod.Major == 0 {
			// zfs-kmod-unknown: no module loaded.
			return Versions{}, &Unusable{Msg: ModuleMsg, Fix: ModuleFix}
		}
		return Versions{}, &Unusable{Msg: "cannot determine the ZFS version", Err: errors.New(oneLine(err.Error()))}
	}
	return vs, TooOld(vs)
}

// TooOld returns an *Unusable if userland or kernel module is older than
// MinVersion, else nil.
func TooOld(vs Versions) error {
	userOld, kmodOld := !vs.Userland.AtLeastPatch(MinVersion), !vs.Kmod.AtLeastPatch(MinVersion)
	switch {
	case !userOld && !kmodOld:
		return nil
	case vs.Userland.String() == vs.Kmod.String():
		return &Unusable{Msg: TooOldMsg("", vs.Userland), Fix: InstallFix}
	case userOld:
		return &Unusable{Msg: TooOldMsg("userland", vs.Userland), Fix: InstallFix}
	default:
		return &Unusable{Msg: TooOldMsg("kernel module", vs.Kmod), Fix: InstallFix}
	}
}

// oneLine joins the lines of s with "; ".
func oneLine(s string) string {
	var parts []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			parts = append(parts, l)
		}
	}
	return strings.Join(parts, "; ")
}
