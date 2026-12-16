package main

import (
	"context"
	"errors"
	"log/slog"

	"zfs-tierd/internal/zfs"
)

// zfsProbe is how the precheck looks for the ZFS tools and /dev/zfs; a
// variable for the tests.
var zfsProbe = zfs.SystemProbe

// needsZFS reports whether a command (fullName) reads ZFS and so runs
// the precheck first. The config commands only read and write the file.
func needsZFS(cmd string) bool {
	switch cmd {
	case "config", "config edit", "config set", "config get":
		return false
	}
	return true
}

// zfsReady runs the precheck (zfs.Client.Check) and logs a problem as
// one ERROR with its fix. On success c keeps the versions, so the
// command does not run `zfs version` again.
func zfsReady(ctx context.Context, log *slog.Logger, c *zfs.Client) bool {
	vs, err := c.Check(ctx, zfsProbe)
	if err != nil {
		logUnusable(log, err)
		return false
	}
	c.Known = &vs
	return true
}

// logUnusable logs an error of zfs.Client.Check or Usable: an
// *zfs.Unusable with its fix, a stop (signal, cancelled context) not at
// all: the caller reports it.
func logUnusable(log *slog.Logger, err error) {
	var u *zfs.Unusable
	var sig stopSignal
	switch {
	case errors.As(err, &u):
	case errors.Is(err, context.Canceled) || errors.As(err, &sig):
		return
	default: // a timeout
		u = &zfs.Unusable{Msg: "cannot determine the ZFS version", Err: err}
	}
	var attrs []any
	if u.Err != nil {
		attrs = append(attrs, "err", u.Err)
	}
	if u.Fix != "" {
		attrs = append(attrs, "fix", u.Fix)
	}
	log.Error(u.Msg, attrs...)
}
