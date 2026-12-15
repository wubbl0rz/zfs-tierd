package zfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The leaves of an in-use hot spare (spare-N) and of a replacing vdev
// are found below the interior vdev; AVAIL spares are not passed. The
// replacing file is from a live pool (ZFS 2.4.4); the spare file is
// derived from it (spare-1 with the spare device as second child), as
// zpool replace with a hot spare failed on the test VM.
func TestZdbPoolSpareReplacing(t *testing.T) {
	for file, want := range map[string][]string{
		"zpool-status-replacing.json": {"/dev/loop0", "/var/tmp/tiertest-zl/h1", "/var/tmp/tiertest-zl/h1b",
			"/var/tmp/tiertest-zl/h2", "/var/tmp/tiertest-zl/s1"},
		"zpool-status-spare.json": {"/dev/loop0", "/dev/loop1", "/var/tmp/tiertest-zl/h1",
			"/var/tmp/tiertest-zl/h2", "/var/tmp/tiertest-zl/s1"},
	} {
		js, err := os.ReadFile("testdata/" + file)
		if err != nil {
			t.Fatal(err)
		}
		z, err := zdbPoolOf(js, "tiertest-zl")
		if err != nil {
			t.Fatal(err)
		}
		if z.GUID != 2864134573878159276 || !slices.Equal(z.Leaves, want) {
			t.Errorf("%s: %+v", file, z)
		}
	}
}

// seqRunner answers zpool status from a list (the last one repeats) and
// zdb through fn.
type seqRunner struct {
	status []string
	zdb    func(args []string) (string, error)
	calls  []string
}

func (s *seqRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	s.calls = append(s.calls, name+" "+strings.Join(args, " "))
	if name == "zpool" {
		out := s.status[0]
		if len(s.status) > 1 {
			s.status = s.status[1:]
		}
		return []byte(out), nil
	}
	out, err := s.zdb(args)
	return []byte(out), err
}

func (s *seqRunner) Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error {
	out, err := s.Run(ctx, name, args...)
	if ferr := fn(bytes.NewReader(out)); ferr != nil && err == nil {
		return ferr
	}
	return err
}

func statusWith(leaves ...string) string {
	var vs []string
	for i, l := range leaves {
		vs = append(vs, fmt.Sprintf(`%q:{"path":%q,"guid":%d}`, l, l, 100+i))
	}
	return `{"pools":{"p":{"pool_guid":7,"vdevs":{"p":{"vdevs":{` + strings.Join(vs, ",") + `}}}}}}`
}

// A leaf added while zdb ran (zdb -e opens the pool without it) is
// noticed: the call is repeated with the new leaves; if the layout
// changes again the call fails.
func TestZdbStaleLeaves(t *testing.T) {
	r := &seqRunner{status: []string{statusWith("/d/a"), statusWith("/d/a", "/d/b")},
		zdb: func(args []string) (string, error) { return strings.Join(args, " "), nil }}
	c := &Client{R: r}
	out, err := c.zdbRun(context.Background(), "p", []string{"-C"})
	if err != nil || string(out) != "-e -p /d/a -p /d/b -C 7" {
		t.Fatalf("out %q, err %v, calls %q", out, err, r.calls)
	}
	// A leaf gone (detach, replace finished) is no reason to read again.
	r = &seqRunner{status: []string{statusWith("/d/a", "/d/b"), statusWith("/d/a")},
		zdb: func(args []string) (string, error) { return "ok", nil }}
	c = &Client{R: r}
	if _, err := c.zdbRun(context.Background(), "p", []string{"-C"}); err != nil || len(r.calls) != 3 {
		t.Fatalf("err %v, calls %q", err, r.calls)
	}
	r = &seqRunner{status: []string{statusWith("/d/a"), statusWith("/d/a", "/d/b"), statusWith("/d/a", "/d/b"),
		statusWith("/d/a", "/d/b", "/d/c")}, zdb: func(args []string) (string, error) { return "", nil }}
	c = &Client{R: r}
	err = c.zdbStream(context.Background(), "p", func(r io.Reader) error { return nil }, "-bbbbb")
	if !errors.Is(err, ErrLayoutChanged) {
		t.Fatalf("err %v, calls %q", err, r.calls)
	}
}

// fakeUdev makes sysfs and udev's database of devs (name → "maj:min",
// udev record) in temp dirs.
func fakeUdev(t *testing.T, devs map[string][2]string) {
	t.Helper()
	oldS, oldU := sysBlockDir, udevDataDir
	t.Cleanup(func() { sysBlockDir, udevDataDir = oldS, oldU })
	sysBlockDir, udevDataDir = t.TempDir(), t.TempDir()
	for name, d := range devs {
		if err := os.MkdirAll(filepath.Join(sysBlockDir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sysBlockDir, name, "dev"), []byte(d[0]+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if d[1] != "" {
			if err := os.WriteFile(filepath.Join(udevDataDir, "b"+d[0]), []byte(d[1]), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// udevRec is a udev record of a ZFS leaf (pool and vdev GUID decimal,
// as measured on 2.4.4 / udev 257).
func udevRec(pool, vdev uint64) string {
	return fmt.Sprintf("S:disk/by-id/x\nE:ID_FS_VERSION=5000\nE:ID_FS_LABEL=p\nE:ID_FS_UUID=%d\nE:ID_FS_UUID_ENC=%d\n"+
		"E:ID_FS_UUID_SUB=%d\nE:ID_FS_UUID_SUB_ENC=%d\nE:ID_FS_TYPE=zfs_member\nE:ID_FS_USAGE=filesystem\n", pool, pool, vdev, vdev)
}

// udevMembers reads only sysfs and udev's records: the leaves of the pool
// by vdev GUID; other pools, other filesystems, devices without a record
// are left out; "!" in a sysfs name is a "/".
func TestUdevMembers(t *testing.T) {
	fakeUdev(t, map[string][2]string{
		"sdb1":       {"8:17", udevRec(7, 101)},
		"cciss!c0d0": {"104:0", udevRec(7, 102)},
		"sdc1":       {"8:33", udevRec(8, 103)},
		"sdd":        {"8:48", "E:ID_FS_TYPE=ext4\nE:ID_FS_UUID=7\nE:ID_FS_UUID_SUB=104\n"},
		"sde":        {"8:64", ""},
	})
	got := udevMembers(7)
	if len(got) != 2 || got[101] != "/dev/sdb1" || got[102] != "/dev/cciss/c0d0" {
		t.Errorf("%v", got)
	}
}

// A leaf path that is gone (device renamed after the import): zdb is
// repeated once with the device udev records for the leaf's vdev GUID,
// with a warning and the fix. Without a udev record nothing is searched:
// LeafMissingError at once. No second run once output was handed on, and
// none if every leaf is there.
func TestZdbLeafMissing(t *testing.T) {
	old := leafStat
	defer func() { leafStat = old }()
	leafWarned.Clear()
	leafStat = func(p string) (fs.FileInfo, error) {
		if p == "/d/gone" {
			return nil, fs.ErrNotExist
		}
		return nil, nil
	}
	fakeUdev(t, map[string][2]string{"sdb1": {"8:17", udevRec(7, 101)}, "sdc": {"8:32", udevRec(9, 101)}})
	enoent := errors.New("exit status 1: zdb: can't open '7': No such file or directory")
	narrow := "-e -p /d/a -p /d/gone -C 7"
	moved := "-e -p /d/a -p /dev/sdb1 -C 7"
	zdb := func(args []string) (string, error) {
		if strings.Join(args, " ") == moved {
			return "conf", nil
		}
		return "", enoent
	}
	var logs bytes.Buffer
	r := &seqRunner{status: []string{statusWith("/d/a", "/d/gone")}, zdb: zdb}
	c := &Client{R: r, Log: slog.New(slog.NewTextHandler(&logs, nil))}
	out, err := c.zdbRun(context.Background(), "p", []string{"-C"})
	if err != nil || string(out) != "conf" || !slices.Equal(r.calls[1:], []string{"zdb " + narrow, "zdb " + moved}) {
		t.Fatalf("out %q, err %v, calls %q", out, err, r.calls)
	}
	if s := logs.String(); !strings.Contains(s, "level=WARN") || !strings.Contains(s, LeafMissingMsg) ||
		!strings.Contains(s, "/d/gone:/dev/sdb1") || !strings.Contains(s, "zpool import -d /dev/disk/by-id") {
		t.Errorf("log:\n%s", s)
	}

	// The device udev names fails as well: the error names the leaf.
	r = &seqRunner{status: []string{statusWith("/d/a", "/d/gone")}, zdb: func([]string) (string, error) { return "", enoent }}
	c = &Client{R: r}
	_, err = c.zdbRun(context.Background(), "p", []string{"-C"})
	var lm *LeafMissingError
	if !errors.As(err, &lm) || !slices.Equal(lm.Missing, []string{"/d/gone"}) || !strings.Contains(err.Error(), "No such file") || len(r.calls) != 3 {
		t.Fatalf("err %v, calls %q", err, r.calls)
	}

	// udev knows no device of the leaf (only one of another pool with
	// the same vdev GUID): no search, no second run.
	fakeUdev(t, map[string][2]string{"sdc": {"8:32", udevRec(9, 101)}})
	r = &seqRunner{status: []string{statusWith("/d/a", "/d/gone")}, zdb: zdb}
	c = &Client{R: r}
	if _, err = c.zdbRun(context.Background(), "p", []string{"-C"}); !errors.As(err, &lm) || len(r.calls) != 2 {
		t.Fatalf("err %v, calls %q", err, r.calls)
	}

	// Output already handed on: no second run.
	r = &seqRunner{status: []string{statusWith("/d/a", "/d/gone")}, zdb: func([]string) (string, error) { return "line\n", enoent }}
	c = &Client{R: r}
	if err := c.zdbStream(context.Background(), "p", func(r io.Reader) error { _, err := io.ReadAll(r); return err }, "-C"); err == nil || len(r.calls) != 2 {
		t.Fatalf("err %v, calls %q", err, r.calls)
	}

	// All leaves there: zdb's error as it is.
	r = &seqRunner{status: []string{statusWith("/d/a")}, zdb: func([]string) (string, error) { return "", enoent }}
	c = &Client{R: r}
	if _, err := c.zdbRun(context.Background(), "p", []string{"-C"}); !errors.Is(err, enoent) || errors.As(err, &lm) || len(r.calls) != 2 {
		t.Fatalf("err %v, calls %q", err, r.calls)
	}
}
