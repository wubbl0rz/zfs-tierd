package main

import (
	"errors"
	"runtime/debug"
	"testing"

	"zfs-tierd/internal/zfs"
)

func TestVersionText(t *testing.T) {
	vs, err := zfs.ParseVersions("zfs-2.4.5-1~bpo13+1\nzfs-kmod-2.4.5-1~bpo13+2\n")
	if err != nil {
		t.Fatal(err)
	}
	have := func() (zfs.Versions, error) { return vs, nil }
	none := func() (zfs.Versions, error) { return zfs.Versions{}, errors.New("no zfs") }
	rev := []debug.BuildSetting{{Key: "vcs.revision", Value: "abc1234def5678"}, {Key: "vcs.modified", Value: "true"}}
	for _, tc := range []struct {
		v        string
		settings []debug.BuildSetting
		zv       func() (zfs.Versions, error)
		want     string
	}{
		{"0.3.0", rev, have, "zfs-tierd 0.3.0\nOpenZFS userland 2.4.5-1~bpo13+1, kmod 2.4.5-1~bpo13+2\n"},
		{"0.3.0", nil, none, "zfs-tierd 0.3.0\n"},
		{"dev", rev, none, "zfs-tierd dev (abc1234, modified)\n"},
		{"dev", rev[:1], none, "zfs-tierd dev (abc1234)\n"},
		{"dev", nil, none, "zfs-tierd dev\n"},
	} {
		if got := versionText(tc.v, tc.settings, tc.zv); got != tc.want {
			t.Errorf("%s %v: got %q, want %q", tc.v, tc.settings, got, tc.want)
		}
	}
}

// --version prints the version and exits 0, before or after a command;
// --help wins.
func TestVersionFlag(t *testing.T) {
	old := zfsVersions
	defer func() { zfsVersions = old }()
	zfsVersions = func() (zfs.Versions, error) { return zfs.Versions{}, errors.New("no zfs") }
	want := versionText(version, readBuildSettings(), zfsVersions)
	for _, args := range [][]string{{"--version"}, {"check", "--version"}, {"--debug", "--version"}} {
		_, code, done, out, errs := parse(args...)
		if !done || code != 0 || out != want || errs != "" {
			t.Errorf("%v: done %v code %d stdout %q stderr %q", args, done, code, out, errs)
		}
	}
	if _, code, done, out, _ := parse("--version", "--help"); !done || code != 0 || out != usageText() {
		t.Errorf("--version --help: code %d stdout %q", code, out)
	}
}
