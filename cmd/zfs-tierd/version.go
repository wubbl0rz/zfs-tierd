package main

import (
	"context"
	"runtime/debug"
	"strings"
	"time"

	"zfs-tierd/internal/zfs"
)

// readBuildSettings returns the build settings of the binary (VCS
// revision of a dev build), nil if there are none.
func readBuildSettings() []debug.BuildSetting {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return nil
	}
	return bi.Settings
}

// zfsVersions runs `zfs version`; a variable for the tests.
var zfsVersions = func() (zfs.Versions, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return zfs.New().Versions(ctx)
}

// versionText is the output of --version: "zfs-tierd VERSION" and, if
// `zfs version` works, the OpenZFS userland and kernel module versions.
// A dev build names its VCS revision: "dev (abc1234, modified)".
func versionText(v string, settings []debug.BuildSetting, zv func() (zfs.Versions, error)) string {
	if v == "dev" {
		var rev string
		var modified bool
		for _, s := range settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
		if rev != "" {
			if len(rev) > 7 {
				rev = rev[:7]
			}
			if modified {
				rev += ", modified"
			}
			v += " (" + rev + ")"
		}
	}
	var b strings.Builder
	b.WriteString("zfs-tierd " + v + "\n")
	if vs, err := zv(); err == nil {
		b.WriteString("OpenZFS userland " + strings.TrimPrefix(vs.Userland.Raw, "zfs-") +
			", kmod " + strings.TrimPrefix(vs.Kmod.Raw, "zfs-kmod-") + "\n")
	}
	return b.String()
}
