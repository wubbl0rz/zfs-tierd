package scan

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// MountInfo is the mount table of the own mount namespace.
const MountInfo = "/proc/self/mountinfo"

// mount is one line of mountinfo (proc(5)).
type mount struct {
	id, parent   int
	dev          uint64 // as st_dev
	root, point  string
	fstype, from string
	super        string // super options (proc: hidepid=, subset=)
}

// unescapeMount undoes the octal escapes of mountinfo (\040 for a
// space, \011, \012, \134).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// readMounts parses a mountinfo file.
func readMounts(path string) ([]mount, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var ms []mount
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		// 36 35 98:0 /mnt1 /mnt2 rw,noatime master:1 - ext3 /dev/root rw
		pre, post, ok := strings.Cut(sc.Text(), " - ")
		f, g := strings.Fields(pre), strings.Fields(post)
		if !ok || len(f) < 5 || len(g) < 2 {
			return nil, fmt.Errorf("%s: unexpected line %q", path, sc.Text())
		}
		id, err1 := strconv.Atoi(f[0])
		parent, err2 := strconv.Atoi(f[1])
		maj, min, found := strings.Cut(f[2], ":")
		ma, err3 := strconv.ParseUint(maj, 10, 32)
		mi, err4 := strconv.ParseUint(min, 10, 32)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || !found {
			return nil, fmt.Errorf("%s: unexpected line %q", path, sc.Text())
		}
		ms = append(ms, mount{id: id, parent: parent, dev: unix.Mkdev(uint32(ma), uint32(mi)),
			root: unescapeMount(f[3]), point: unescapeMount(f[4]), fstype: g[0], from: unescapeMount(g[1])})
		if len(g) > 2 {
			ms[len(ms)-1].super = g[2]
		}
	}
	return ms, sc.Err()
}

// MountError says that a member's mountpoint does not show the member.
type MountError struct {
	Mountpoint string
	Shows      string // what is mounted there instead
}

func (e *MountError) Error() string {
	return fmt.Sprintf("mountpoint %s shows %s", e.Mountpoint, e.Shows)
}

// CheckMount verifies that the directory mountpoint shows the ZFS
// filesystem dataset: the mount the path resolves to in mountinfo must be
// of type zfs with source dataset and root "/", mounted on that path, and
// its device must be the st_dev of the directory. Something mounted over
// it (a tmpfs, a bind mount, a received replica with the same mountpoint,
// a mount over a parent directory) would otherwise be scanned and
// rewritten in its place. It returns a *MountError if the mountpoint
// shows something else, another error if it cannot tell.
//
// The path is resolved in the mount table first and only stat()ed if it
// leads to the dataset's own mount: a hard NFS mount over the mountpoint
// or a parent directory whose server is gone would block the stat for
// good.
func CheckMount(mountinfo, mountpoint, dataset string) error {
	ms, err := readMounts(mountinfo)
	if err != nil {
		return err
	}
	mp := filepath.Clean(mountpoint)
	vis := resolveMount(ms, mp)
	if vis == nil {
		return fmt.Errorf("%s: no mount of / found", mountinfo)
	}
	if vis.point != mp || vis.fstype != "zfs" || vis.from != dataset || vis.root != "/" {
		switch {
		case vis.point != mp:
			return &MountError{mp, fmt.Sprintf("%s (%s) mounted on %s", vis.from, vis.fstype, vis.point)}
		case vis.fstype == "zfs" && vis.from == dataset:
			return &MountError{mp, fmt.Sprintf("%s mounted from its directory %s", dataset, vis.root)}
		}
		return &MountError{mp, fmt.Sprintf("%s (%s)", vis.from, vis.fstype)}
	}
	// The path leads to the dataset's mount: the stat reaches ZFS only.
	// DONT_SYNC all the same, should the table be stale.
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, mp, unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_DONT_SYNC, unix.STATX_TYPE, &st); err != nil {
		return fmt.Errorf("stat %s: %w", mp, err)
	}
	dev := unix.Mkdev(st.Dev_major, st.Dev_minor)
	if vis.dev == dev {
		return nil
	}
	for i := range ms {
		if ms[i].dev == dev {
			return &MountError{mp, fmt.Sprintf("%s (%s)", ms[i].from, ms[i].fstype)}
		}
	}
	return &MountError{mp, fmt.Sprintf("an unknown filesystem (device %d:%d)", unix.Major(dev), unix.Minor(dev))}
}

// resolveMount walks the clean absolute path p through the mount table
// like the kernel's path lookup, without touching any filesystem: from
// the topmost mount on /, at each directory of p into the topmost mount
// stacked on the current one there. It returns the mount p lies on (its
// point is p if p is the root of a mount), nil if the table has no
// mount of /.
func resolveMount(ms []mount, p string) *mount {
	// on returns the topmost mount stacked on mount parent at point.
	on := func(parent int, point string) *mount {
		var top *mount
		for {
			var next *mount
			for i := range ms {
				if ms[i].point == point && ms[i].parent == parent && ms[i].id != parent {
					next = &ms[i] // several (a race in the table): the last listed
				}
			}
			if next == nil {
				return top
			}
			top, parent = next, next.id
		}
	}
	// The bottom mount of /: not stacked on another mount of /.
	var cur *mount
	ids := map[int]bool{}
	for i := range ms {
		if ms[i].point == "/" {
			ids[ms[i].id] = true
		}
	}
	for i := range ms {
		if ms[i].point == "/" && (!ids[ms[i].parent] || ms[i].parent == ms[i].id) {
			cur = &ms[i]
			break
		}
	}
	if cur == nil {
		return nil
	}
	if top := on(cur.id, "/"); top != nil {
		cur = top
	}
	for i := 1; i <= len(p); i++ {
		if i < len(p) && p[i] != '/' {
			continue
		}
		if top := on(cur.id, p[:i]); top != nil {
			cur = top
		}
	}
	return cur
}

// MountOf returns where the ZFS filesystem dataset is mounted: the first
// mount in mountinfo of type zfs with source dataset and root "/" (a
// `mountpoint=legacy` filesystem mounted by fstab, Docker's zfs driver or
// by hand). ok is false if it is mounted nowhere.
func MountOf(mountinfo, dataset string) (path string, ok bool, err error) {
	ms, err := readMounts(mountinfo)
	if err != nil {
		return "", false, err
	}
	for _, m := range ms {
		if m.fstype == "zfs" && m.from == dataset && m.root == "/" {
			return m.point, true, nil
		}
	}
	return "", false, nil
}

// MountUnder returns the mount the path abs (clean, absolute) lies on:
// the last listed mount whose mountpoint is abs or a directory above it,
// the deepest one. ok is false if the table lists none (not even /).
func MountUnder(mountinfo, abs string) (point, source, fstype string, ok bool, err error) {
	ms, err := readMounts(mountinfo)
	if err != nil {
		return "", "", "", false, err
	}
	best := -1
	for i, m := range ms {
		in := m.point == "/" || abs == m.point || strings.HasPrefix(abs, m.point+"/")
		if in && (best < 0 || len(m.point) >= len(ms[best].point)) {
			best = i
		}
	}
	if best < 0 {
		return "", "", "", false, nil
	}
	return ms[best].point, ms[best].from, ms[best].fstype, true, nil
}

// MountedZFS returns the ZFS filesystems mounted somewhere in the mount
// table (from its source, whole filesystems only: root "/").
func MountedZFS(mountinfo string) (map[string]bool, error) {
	ms, err := readMounts(mountinfo)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, m := range ms {
		if m.fstype == "zfs" && m.root == "/" {
			out[m.from] = true
		}
	}
	return out, nil
}
