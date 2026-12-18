package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"syscall"
	"testing"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// The runs log what check reports beyond the special vdev advice once,
// at the level of check, with its fix: special_small_blocks 1M against
// ssd_value 16M.
func TestLogAdviceLogsCheckFindings(t *testing.T) {
	old := adviceEnv
	if old().StateWrite == nil {
		t.Error("the runs do not test the state directory")
	}
	t.Cleanup(func() { adviceEnv = old })
	adviceEnv = func() check.Env {
		e := testEnv
		e.StateWrite = func(string) (string, error) { return "/var/lib", syscall.EROFS }
		return e
	}
	f := zfstest.New(t)
	f.On("zfs version", testdata(t, "zfs-version.txt"))
	f.On("zpool status -j --json-int tiertest", testdata(t, "zpool-status-j.json"))
	f.On("zpool get -H -o value feature@physical_rewrite tiertest", "active\n")
	f.On("zfs get -j -p "+strings.Join(check.DatasetPropNames, ",")+" tiertest/data",
		zfstest.DatasetJSON("tiertest/data", "type\tfilesystem\t-\nmounted\tyes\t-\nkeystatus\t-\t-\nkeyformat\tnone\t-\n"+
			"encryptionroot\t-\t-\nrecordsize\t1048576\tlocal\nspecial_small_blocks\t1048576\tlocal\n"+
			"zfs-tierd:window\t-\t-\nchecksum\ton\tdefault\ncompression\tlz4\tlocal\ndedup\toff\tdefault\nreadonly\toff\tdefault\n"))
	f.On(treeCmd+"tiertest/data", zfstest.GetJSON(treeProps("tiertest/data", "filesystem", "local")))
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tiertest/data\n    ssd_value: 16M\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = "/var/lib/zfs-tierd"
	var buf bytes.Buffer
	logAdvice(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), &zfs.Client{R: f}, cfg)
	want := `level=WARN msg="special_small_blocks is 1M, config says 16M" dataset=tiertest/data special_small_blocks=1M ssd_value=16M fix="zfs set special_small_blocks=16M tiertest/data"`
	if strings.Count(buf.String(), want) != 1 {
		t.Errorf("want once:\n%s\ngot:\n%s", want, buf.String())
	}
	want = `level=ERROR msg="state directory not writable: nothing can be moved" state_dir=/var/lib/zfs-tierd err="read-only file system" fix="df -h /var/lib; lsattr -d /var/lib   # full or immutable?"`
	if strings.Count(buf.String(), want) != 1 {
		t.Errorf("want once:\n%s\ngot:\n%s", want, buf.String())
	}
}
