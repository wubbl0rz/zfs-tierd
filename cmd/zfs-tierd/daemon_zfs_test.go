package main

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/sdnotify"
	"zfs-tierd/internal/zfs"
)

// zfsSwitch is a daemon precheck whose answer the test changes.
type zfsSwitch struct {
	mu    sync.Mutex
	err   error
	calls int
}

func (z *zfsSwitch) check(context.Context) (zfs.Versions, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.calls++
	if z.err != nil {
		return zfs.Versions{}, z.err
	}
	v := zfs.Version{Major: 2, Minor: 4, Patch: 5}
	return zfs.Versions{Userland: v, Kmod: v}, nil
}

func (z *zfsSwitch) set(err error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.err = err
}

func notifyConn(t *testing.T) (*sdnotify.Notifier, func() []string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	n, err := sdnotify.Dial(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	return n, func() []string {
		var got []string
		buf := make([]byte, 4096)
		for {
			conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			k, err := conn.Read(buf)
			if err != nil {
				return got
			}
			got = append(got, string(buf[:k]))
		}
	}
}

// Without a kernel module the daemon logs the error once, reports ready
// with a waiting status, recovers nothing, looks again every zfsRetry and
// starts normally once the module is there.
func TestDaemonWaitsForZFS(t *testing.T) {
	n, notes := notifyConn(t)
	z := &zfsSwitch{err: &zfs.Unusable{Msg: zfs.ModuleMsg, Fix: zfs.ModuleFix}}
	h := newHarness(t, at(0, 1, 0), "02:00-06:00")
	h.zfsCheck = z.check
	h.start(n)
	h.advance(at(0, 1, 2))
	h.advance(at(0, 1, 4))
	if got := h.recovers(); got != 0 {
		t.Fatalf("%d recover passes while ZFS is missing", got)
	}
	if c := strings.Count(h.logs.String(), `level=ERROR msg="ZFS kernel module not loaded" fix="modprobe zfs"`); c != 1 {
		t.Fatalf("%d errors, want 1; log:\n%s", c, h.logs)
	}
	z.set(nil)
	h.advance(at(0, 1, 6))
	if z.calls != 4 {
		t.Errorf("%d checks, want 4", z.calls)
	}
	if got := h.recovers(); got != 1 {
		t.Fatalf("%d recover passes after ZFS came, want 1; log:\n%s", got, h.logs)
	}
	if !strings.Contains(h.logs.String(), `level=INFO msg="ZFS 2.4.5 found"`) ||
		!strings.Contains(h.logs.String(), `msg="daemon started"`) {
		t.Errorf("log:\n%s", h.logs)
	}
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
	want := []string{"STATUS=waiting: ZFS kernel module not loaded", "READY=1", "STATUS=recovering open windows", "READY=1"}
	if got := notes(); len(got) < len(want) || strings.Join(got[:len(want)], "|") != strings.Join(want, "|") {
		t.Errorf("notifications:\n%s\nwant first:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// SIGTERM while waiting for ZFS stops the daemon (exit 0); SIGHUP does not.
func TestDaemonWaitStops(t *testing.T) {
	z := &zfsSwitch{err: &zfs.Unusable{Msg: zfs.TooOldMsg("", zfs.Version{Major: 2, Minor: 3, Patch: 9}), Fix: zfs.InstallFix}}
	h := newHarness(t, at(0, 1, 0), "02:00-06:00")
	h.zfsCheck = z.check
	h.start(nil)
	h.signal(syscall.SIGHUP)
	h.idle()
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
	if h.recovers() != 0 || strings.Count(h.logs.String(), "level=ERROR") != 1 ||
		!strings.Contains(h.logs.String(), `msg="OpenZFS 2.3.9 is too old: zfs-tierd needs 2.4.1 or newer" fix="zfs-tierd help --guide install"`) {
		t.Errorf("log:\n%s", h.logs)
	}
}
