package main

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"

	"zfs-tierd/internal/zfs"
)

// zfsRetry is how often a daemon waiting for ZFS looks again: one stat
// and one `zfs version`.
const zfsRetry = 2 * time.Minute

// waitZFS holds the daemon at its start until the precheck
// (daemon.zfsCheck) passes: no recover and no runs without a usable ZFS.
// A problem is logged once per message and shown as the STATUS; the
// daemon reports ready while it waits, so systemd does not fail the
// start. stop is true if a signal ended the wait; code is the exit code then.
func (d *daemon) waitZFS(sigs <-chan os.Signal) (code int, stop bool) {
	if d.zfsCheck == nil {
		return 0, false
	}
	var logged string
	for {
		ctx, cancel := context.WithTimeout(context.Background(), zfs.SlowCommand)
		vs, err := d.zfsCheck(ctx)
		cancel()
		if err == nil {
			if logged != "" {
				attrs := []any{}
				if vs.Kmod.String() != vs.Userland.String() {
					attrs = append(attrs, "kmod", vs.Kmod.String())
				}
				d.log.Info("ZFS "+vs.Userland.String()+" found", attrs...)
			}
			return 0, false
		}
		var u *zfs.Unusable
		if !errors.As(err, &u) {
			// `zfs version` hung (the timeout above).
			u = &zfs.Unusable{Msg: "cannot determine the ZFS version", Err: err}
		}
		if u.Msg != logged {
			logUnusable(d.log, u)
			d.notify.Status("waiting: " + u.Msg)
			if logged == "" {
				d.notify.Ready()
			}
			logged = u.Msg
		}
		select {
		case <-d.clock.After(zfsRetry):
		case s := <-sigs:
			if s == syscall.SIGHUP {
				continue // the config is read once ZFS is there
			}
			return d.stop(s, false, false, nil, nil, nil), true
		}
	}
}
