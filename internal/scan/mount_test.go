package scan

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// The mountpoint must show the dataset: the topmost mount on the path is
// zfs with the dataset as source and root "/", and its device is the
// directory's.
func TestCheckMount(t *testing.T) {
	dir := t.TempDir()
	mp := filepath.Join(dir, "my data") // escaped as \040 in mountinfo
	if err := os.Mkdir(mp, 0o755); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(mp, &st); err != nil {
		t.Fatal(err)
	}
	dev := fmt.Sprintf("%d:%d", unix.Major(st.Dev), unix.Minor(st.Dev))
	other := fmt.Sprintf("%d:%d", unix.Major(st.Dev)+1, unix.Minor(st.Dev))
	esc := strings.ReplaceAll(mp, " ", `\040`)
	parent := strings.ReplaceAll(dir, " ", `\040`)
	line := func(id, par int, dev, root, point, fstype, src string) string {
		return fmt.Sprintf("%d %d %s %s %s rw,relatime shared:1 - %s %s rw\n", id, par, dev, root, point, fstype, src)
	}
	base := line(1, 0, "0:1", "/", "/", "ext4", "/dev/sda1")
	for _, tc := range []struct {
		name, info, want string
	}{
		{"ok", base + line(2, 1, dev, "/", esc, "zfs", "tank/data"), ""},
		{"tmpfs on top", base + line(2, 1, other, "/", esc, "zfs", "tank/data") + line(3, 2, dev, "/", esc, "tmpfs", "tmpfs"),
			"mountpoint " + mp + " shows tmpfs (tmpfs)"},
		{"replica on top, listed first", base + line(3, 2, dev, "/", esc, "zfs", "backup/data") + line(2, 1, other, "/", esc, "zfs", "tank/data"),
			"mountpoint " + mp + " shows backup/data (zfs)"},
		{"bind of a subdirectory", base + line(2, 1, dev, "/sub", esc, "zfs", "tank/data"),
			"mountpoint " + mp + " shows tank/data mounted from its directory /sub"},
		{"mounted over the parent", base + line(2, 1, other, "/", esc, "zfs", "tank/data") + line(3, 1, dev, "/", parent, "tmpfs", "none"),
			"mountpoint " + mp + " shows none (tmpfs) mounted on " + dir},
		{"nested, parent mounted first", base + line(2, 1, other, "/", parent, "zfs", "tank") + line(3, 2, dev, "/", esc, "zfs", "tank/data"), ""},
		{"unknown device", base + line(2, 1, other, "/", esc, "zfs", "tank/data"),
			"mountpoint " + mp + " shows an unknown filesystem (device " + dev + ")"},
	} {
		info := filepath.Join(t.TempDir(), "mountinfo")
		if err := os.WriteFile(info, []byte(tc.info), 0o644); err != nil {
			t.Fatal(err)
		}
		err := CheckMount(info, mp, "tank/data")
		var me *MountError
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want != "" && (!errors.As(err, &me) || err.Error() != tc.want):
			t.Errorf("%s: got %v, want %s", tc.name, err, tc.want)
		}
	}
	// A mount over the mountpoint or a parent directory is found in the
	// table alone: the path is never stat()ed (a hard NFS mount whose
	// server is gone). The path does not exist, a stat would fail.
	gone := "/nonexistent/a/b"
	nfsBase := base + line(2, 1, "0:50", "/", gone, "zfs", "tank/data")
	for _, tc := range []struct {
		name, info, want string
	}{
		{"NFS over the mountpoint", nfsBase + line(3, 2, "0:60", "/", gone, "nfs4", "srv:/x"),
			"mountpoint " + gone + " shows srv:/x (nfs4)"},
		{"NFS over a parent directory", nfsBase + line(3, 1, "0:60", "/", "/nonexistent/a", "nfs4", "srv:/x"),
			"mountpoint " + gone + " shows srv:/x (nfs4) mounted on /nonexistent/a"},
		{"NFS over / stacked", nfsBase + line(3, 1, "0:60", "/", "/", "nfs", "srv:/"),
			"mountpoint " + gone + " shows srv:/ (nfs) mounted on /"},
	} {
		info := filepath.Join(t.TempDir(), "mountinfo")
		if err := os.WriteFile(info, []byte(tc.info), 0o644); err != nil {
			t.Fatal(err)
		}
		err := CheckMount(info, gone, "tank/data")
		var me *MountError
		if !errors.As(err, &me) || err.Error() != tc.want {
			t.Errorf("%s: got %v, want %s", tc.name, err, tc.want)
		}
	}
	if err := CheckMount("/nonexistent", mp, "tank/data"); err == nil {
		t.Error("missing mountinfo accepted")
	}
}

// MountedZFS lists the ZFS filesystems mounted whole (not bind mounts of
// a subdirectory, not other types).
func TestMountedZFS(t *testing.T) {
	info := filepath.Join(t.TempDir(), "mountinfo")
	c := "1 0 0:1 / / rw - ext4 /dev/sda1 rw\n" +
		"2 1 0:50 / /tank/my\\040data rw - zfs tank/my\\040data rw\n" +
		"3 1 0:50 /sub /bind rw - zfs tank/other rw\n" +
		"4 1 0:51 / /t rw - tmpfs tank/fake rw\n"
	if err := os.WriteFile(info, []byte(c), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := MountedZFS(info)
	if err != nil || len(got) != 1 || !got["tank/my data"] {
		t.Errorf("%v %v", got, err)
	}
	if _, err := MountedZFS(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("missing file: no error")
	}
}
