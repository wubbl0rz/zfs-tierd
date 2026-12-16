package zfs_test

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"

	. "zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// probe finds every tool but missing and has /dev/zfs unless noDev.
func probe(missing string, noDev bool) Probe {
	return Probe{
		Find: func(tool string) bool { return tool != missing },
		Stat: func(path string) error {
			if path == Device && noDev {
				return fs.ErrNotExist
			}
			return nil
		},
	}
}

// staleDev has /dev/zfs but no loaded module (rmmod leaves the node).
var staleDev = Probe{
	Find: func(string) bool { return true },
	Stat: func(path string) error {
		if path == Module {
			return fs.ErrNotExist
		}
		return nil
	},
}

const moduleOut = "The ZFS modules cannot be auto-loaded.\nTry running 'modprobe zfs' as root to manually load them."

// Every way ZFS can be unusable gives one message and its fix.
func TestCheck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		p       Probe
		setup   func(f *zfstest.Fake)
		msg     string
		fix     string
		noCalls bool // `zfs version` must not run
	}{
		{name: "no zfs", p: probe("zfs", false), noCalls: true,
			msg: "zfs not found: zfs-tierd needs OpenZFS 2.4.1 or newer", fix: InstallFix},
		{name: "no zpool", p: probe("zpool", false), noCalls: true,
			msg: "zpool not found: zfs-tierd needs OpenZFS 2.4.1 or newer", fix: InstallFix},
		{name: "no zdb", p: probe("zdb", false), noCalls: true,
			msg: "zdb not found: zfs-tierd needs OpenZFS 2.4.1 or newer", fix: InstallFix},
		{name: "no /dev/zfs", p: probe("", true), noCalls: true, msg: ModuleMsg, fix: ModuleFix},
		{name: "stale /dev/zfs", p: staleDev, noCalls: true, msg: ModuleMsg, fix: ModuleFix},
		{name: "cannot be auto-loaded", p: probe("", false), msg: ModuleMsg, fix: ModuleFix,
			setup: func(f *zfstest.Fake) { f.Fail("zfs version", moduleOut) }},
		{name: "cannot be auto-loaded on stdout", p: probe("", false), msg: ModuleMsg, fix: ModuleFix,
			setup: func(f *zfstest.Fake) { f.FailOut("zfs version", moduleOut) }},
		{name: "kmod unknown", p: probe("", false), msg: ModuleMsg, fix: ModuleFix,
			setup: func(f *zfstest.Fake) { f.On("zfs version", "zfs-2.4.5-1\nzfs-kmod-unknown\n") }},
		{name: "both old", p: probe("", false), fix: InstallFix,
			msg:   "OpenZFS 2.3.9 is too old: zfs-tierd needs 2.4.1 or newer",
			setup: func(f *zfstest.Fake) { f.On("zfs version", "zfs-2.3.9-1\nzfs-kmod-2.3.9-1\n") }},
		{name: "kmod old", p: probe("", false), fix: InstallFix,
			msg:   "OpenZFS kernel module 2.3.9 is too old: zfs-tierd needs 2.4.1 or newer",
			setup: func(f *zfstest.Fake) { f.On("zfs version", "zfs-2.4.5-1\nzfs-kmod-2.3.9-1\n") }},
		{name: "userland old", p: probe("", false), fix: InstallFix,
			msg:   "OpenZFS userland 2.4.0 is too old: zfs-tierd needs 2.4.1 or newer",
			setup: func(f *zfstest.Fake) { f.On("zfs version", "zfs-2.4.0-1\nzfs-kmod-2.4.5-1\n") }},
		{name: "other failure", p: probe("", false), msg: "cannot determine the ZFS version",
			setup: func(f *zfstest.Fake) { f.Fail("zfs version", "line one\nline two") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := zfstest.New(t)
			if tc.setup != nil {
				tc.setup(f)
			}
			_, err := (&Client{R: f}).Check(context.Background(), tc.p)
			var u *Unusable
			if !errors.As(err, &u) {
				t.Fatalf("err %v, want *Unusable", err)
			}
			if u.Msg != tc.msg || u.Fix != tc.fix {
				t.Errorf("got %q fix %q, want %q fix %q", u.Msg, u.Fix, tc.msg, tc.fix)
			}
			if u.Err != nil && strings.Contains(u.Err.Error(), "\n") {
				t.Errorf("err has a newline: %q", u.Err)
			}
			if tc.noCalls && len(f.Calls) != 0 {
				t.Errorf("calls %v", f.Calls)
			}
		})
	}
}

// A usable ZFS: the versions, and Known saves the second `zfs version`.
func TestCheckOK(t *testing.T) {
	f := zfstest.New(t)
	f.On("zfs version", "zfs-2.4.1-1ubuntu5.1\nzfs-kmod-2.4.1-1ubuntu5.1\n")
	c := &Client{R: f}
	vs, err := c.Check(context.Background(), probe("", false))
	if err != nil || vs.Kmod.String() != "2.4.1" {
		t.Fatalf("%v %v", vs, err)
	}
	c.Known = &vs
	if _, err := c.Versions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Usable(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.Calls) != 1 {
		t.Errorf("calls %v", f.Calls)
	}
}
