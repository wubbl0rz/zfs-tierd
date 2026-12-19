package scan

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Any name is fine now (the inventory reads no names): files with
// newlines are listed like others, symlinks are not; creation time and
// block size come with the walk. Paths longer than PATH_MAX are walked
// like any other and Stat, Info and StatState read them.
func TestWalk(t *testing.T) {
	root := t.TempDir()
	write := func(rel string) uint64 {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		st, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return st.Sys().(*syscall.Stat_t).Ino
	}
	ok := write("ok.bin")
	nl := write("a\nIndirect blocks:\nxx")
	link := write("link-target.bin")
	if err := os.Link(filepath.Join(root, "link-target.bin"), filepath.Join(root, "l\nink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ok.bin", filepath.Join(root, "sym")); err != nil {
		t.Fatal(err)
	}
	// A directory chain of 20 × 251 bytes: the kernel refuses the path
	// of the 17th directory (relative mkdir via chdir).
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		n := strings.Repeat("d", 250) + string(rune('a'+i))
		if err := os.Mkdir(n, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(n); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile("deep", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	defer func() {
		// t.TempDir's cleanup cannot remove paths that long.
		os.Chdir(root)
		os.RemoveAll(strings.Repeat("d", 250) + "a")
		os.Chdir(cwd)
	}()

	tr, err := Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Len() != 4 {
		t.Errorf("%d files", tr.Len())
	}
	if f, _ := tr.Lookup(nl); f == nil || f.Paths[0] != "a\nIndirect blocks:\nxx" {
		t.Errorf("newline name: %+v", f)
	}
	// Walk order: lexical, so the hard link's first path is "l\nink".
	if f, _ := tr.Lookup(link); f == nil || !reflect.DeepEqual(f.Paths, []string{"l\nink", "link-target.bin"}) {
		t.Errorf("hard link: %+v", f)
	}
	if f, _ := tr.Lookup(ok); f == nil || f.Blksize == 0 || f.Btime.IsZero() {
		t.Errorf("ok.bin: %+v", f)
	}
	var deep *File
	for _, f := range tr.All() {
		if strings.HasSuffix(f.Paths[0], "/deep") {
			c := *f
			deep = &c
		}
	}
	if deep == nil || len(tr.Abs(deep.Paths[0])) <= 4096 {
		t.Fatalf("deep file not listed: %d files", tr.Len())
	}
	rel := deep.Paths[0]
	if _, size, ok := Stat(root, tr.Dev, rel, deep.Ino); !ok || size != 1 {
		t.Errorf("Stat of the deep file: %v %d", ok, size)
	}
	if size, _, blksize, ok := Info(root, tr.Dev, rel, deep.Ino); !ok || size != 1 || blksize == 0 {
		t.Errorf("Info of the deep file: %v %d", ok, size)
	}
	if st, ok := StatState(root, tr.Dev, rel, deep.Ino); !ok || st.Size != 1 {
		t.Errorf("StatState of the deep file: %v %+v", ok, st)
	}
	if _, _, ok := Stat(root, tr.Dev, rel, deep.Ino+1); ok {
		t.Error("Stat: other inode accepted")
	}
	if _, _, ok := Stat(root, tr.Dev+1, rel, deep.Ino); ok {
		t.Error("Stat: other device accepted")
	}
}

// Mountpoints below the root come from the mount table and are skipped by
// path, never stat()ed or entered (a dead NFS server would block the
// walk). Here the "mounts" are plain directories and a file the fake
// table lists.
func TestWalkSkipsMountsByPath(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"keep/a", "nfs mnt/b", "nfs mnt/deeper/c", "bound", "sub/x/d"} {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	esc := strings.ReplaceAll(root, " ", `\040`)
	mi := filepath.Join(t.TempDir(), "mountinfo")
	tbl := "1 0 0:1 / / rw - ext4 /dev/sda1 rw\n" +
		"30 1 0:52 / " + esc + `/nfs\040mnt rw - nfs4 srv:/x rw` + "\n" +
		"31 1 0:53 /f " + esc + "/bound rw - ext4 /dev/sdb rw\n" +
		"32 1 0:54 / " + esc + "/sub/x rw - zfs tank/data/x rw\n" +
		"33 1 0:55 / " + esc + "other rw - tmpfs tmpfs rw\n" // a sibling, not below
	if err := os.WriteFile(mi, []byte(tbl), 0o644); err != nil {
		t.Fatal(err)
	}
	tr, err := walk(root, mi, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range tr.All() {
		got = append(got, f.Paths...)
	}
	if !reflect.DeepEqual(got, []string{"keep/a"}) {
		t.Errorf("files = %v, want only keep/a", got)
	}
}

// The walk records every directory's inode and creation time (the keep
// list and the targets of move match directories by them).
func TestWalkDirIdent(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "a/b"), 0o755)
	os.WriteFile(filepath.Join(dir, "a/b/f"), []byte("x"), 0o644)
	tr, err := Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"", "a", "a/b"} {
		var st syscall.Stat_t
		if err := syscall.Lstat(filepath.Join(dir, rel), &st); err != nil {
			t.Fatal(err)
		}
		d, ok := tr.DirIndex(rel)
		if !ok {
			t.Fatalf("no directory %q", rel)
		}
		parent, ino, _, _ := tr.DirIdent(d)
		if ino != st.Ino || (rel == "") != (parent < 0) {
			t.Errorf("%q: ino %d (want %d) parent %d", rel, ino, st.Ino, parent)
		}
	}
	dir0, ino, _, _ := tr.FileIdent(0)
	if b, _ := tr.DirIndex("a/b"); dir0 != b || ino == 0 {
		t.Errorf("file: dir %d ino %d", dir0, ino)
	}
}

// A member mounted at "/": the mounts below it are found by their
// absolute path ("/proc", not "//proc"), so a hung NFS mount is never
// stat()ed.
func TestMountedAtRoot(t *testing.T) {
	for _, root := range []string{"/", "/tank/data"} {
		w := &walker{t: NewTree(root, 0), mounts: map[string]bool{"/proc": true, "/tank/data/child": true, "/mnt/nfs": true}}
		want := map[string]bool{"proc": root == "/", "mnt/nfs": root == "/", "child": root != "/", "etc": false}
		for r, m := range want {
			if got := w.mounted(r); got != m {
				t.Errorf("root %s: mounted(%q) = %v", root, r, got)
			}
		}
	}
}

// A directory that cannot be read (EIO) is skipped with everything below
// it and recorded; the rest of the tree is walked. An unreadable root
// fails the walk.
func TestWalkUnreadableDir(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"a/keep.bin", "bad/lost.bin", "bad/sub/lost2.bin", "z.bin"} {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Hard links: one below the unreadable directory, two seen.
	ino := func(rel string) uint64 {
		st, err := os.Lstat(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		return st.Sys().(*syscall.Stat_t).Ino
	}
	for _, l := range [][2]string{{"z.bin", "bad/z-link.bin"}, {"a/keep.bin", "a/keep-link.bin"}} {
		if err := os.Link(filepath.Join(root, l[0]), filepath.Join(root, l[1])); err != nil {
			t.Fatal(err)
		}
	}
	bad := filepath.Join(root, "bad")
	readDirFault = func(abs string) error {
		if abs == bad {
			return syscall.EIO
		}
		return nil
	}
	t.Cleanup(func() { readDirFault = nil })
	tr, err := Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range tr.All() {
		got = append(got, f.Paths...)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"a/keep-link.bin", "a/keep.bin", "z.bin"}) {
		t.Errorf("files %q", got)
	}
	if !tr.LinkUnread(ino("z.bin")) || tr.LinkUnread(ino("a/keep.bin")) {
		t.Errorf("link unread: z.bin %v, a/keep.bin %v", tr.LinkUnread(ino("z.bin")), tr.LinkUnread(ino("a/keep.bin")))
	}
	if len(tr.Unreadable) != 1 || tr.Unreadable[0].Rel != "bad" || !errors.Is(tr.Unreadable[0].Err, syscall.EIO) {
		t.Errorf("unreadable %+v", tr.Unreadable)
	}

	bad = root
	if _, err := Walk(root); !errors.Is(err, syscall.EIO) {
		t.Errorf("unreadable root: err %v", err)
	}
}

// A directory chain deeper than the fd limit is walked whole: the walk
// holds a bounded number of fds and reopens the ancestors it closed
// beneath the root.
func TestWalkDeepChain(t *testing.T) {
	root := t.TempDir()
	const depth = 300
	dir := root
	var want []string
	rel := ""
	for i := range depth {
		dir = filepath.Join(dir, "d")
		rel = path.Join(rel, "d")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if i%50 == 0 {
			// Listed after "d": the walk comes back up for it.
			if err := os.WriteFile(filepath.Join(filepath.Dir(dir), "z.bin"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			want = append(want, path.Join(path.Dir(rel), "z.bin"))
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "deep.bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	want = append(want, path.Join(rel, "deep.bin"))
	slices.Sort(want)

	old := maxOpenDirs
	maxOpenDirs = 8
	t.Cleanup(func() { maxOpenDirs = old })
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	low := lim
	low.Cur = 64
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &low); err != nil {
		t.Fatal(err)
	}
	tr, err := Walk(root)
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range tr.All() {
		got = append(got, f.Paths...)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) || len(tr.Unreadable) > 0 {
		t.Errorf("files %d of %d, unreadable %v", len(got), len(want), tr.Unreadable)
	}
}

// A directory the walk closed and must reopen is reopened beneath the
// root without following symlinks: one swapped for a symlink meanwhile
// is not followed (its remaining entries are skipped).
func TestWalkReopenNoSymlink(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	deep := filepath.Join(root, "a", "d", "d", "d", "d")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(root, "a", "z.bin"), filepath.Join(outside, "z.bin"), filepath.Join(deep, "x.bin")} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := maxOpenDirs
	maxOpenDirs = 1
	t.Cleanup(func() { maxOpenDirs = old; readDirFault = nil })
	readDirFault = func(abs string) error {
		if abs == deep {
			// "a" is closed by now: swap it for a symlink out of the tree.
			if err := os.Rename(filepath.Join(root, "a"), filepath.Join(root, "a.old")); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(outside, filepath.Join(root, "a")); err != nil {
				t.Error(err)
			}
		}
		return nil
	}
	tr, err := Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range tr.All() {
		got = append(got, f.Paths...)
	}
	if !slices.Equal(got, []string{"a/d/d/d/d/x.bin"}) {
		t.Errorf("files %q", got)
	}
}

// Stat, Info and StatState resolve beneath the root without following
// symlinks: a parent directory swapped for a symlink to the same file
// elsewhere is not followed.
func TestStatNoSymlink(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dir", "f.bin"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	tr, err := Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := tr.Lookup(tr.Ino(0))
	if _, _, ok := Stat(root, tr.Dev, "dir/f.bin", f.Ino); !ok {
		t.Fatal("Stat of the planned file failed")
	}
	// The same inode behind a symlinked parent: a hard link outside the
	// tree, reached through root/dir -> outside.
	if err := os.Link(filepath.Join(root, "dir", "f.bin"), filepath.Join(outside, "f.bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "dir"), filepath.Join(root, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "dir")); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := Stat(root, tr.Dev, "dir/f.bin", f.Ino); ok {
		t.Error("Stat followed the symlinked parent")
	}
	if _, _, _, ok := Info(root, tr.Dev, "dir/f.bin", f.Ino); ok {
		t.Error("Info followed the symlinked parent")
	}
	if _, ok := StatState(root, tr.Dev, "dir/f.bin", f.Ino); ok {
		t.Error("StatState followed the symlinked parent")
	}
}

// The age is the newer of creation and modification time: mv, chmod and
// chown (a new ctime) leave it, a copy (cp -a: new btime, old mtime) and
// a write (new mtime) renew it; without a btime it is the ctime.
func TestAge(t *testing.T) {
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 12, 19, 10, 0, 0, 500, time.UTC)
	for _, tc := range []struct {
		name string
		f    File
		want time.Time
		from AgeFrom
	}{
		{"mv, chmod", File{Btime: old, Mtime: old.Add(time.Hour), Ctime: recent}, old.Add(time.Hour), AgeModified},
		{"cp -a", File{Btime: recent, Mtime: old, Ctime: recent}, recent, AgeCreated},
		{"written", File{Btime: old, Mtime: recent, Ctime: recent}, recent, AgeModified},
		{"same second", File{Btime: recent.Truncate(time.Second), Mtime: recent, Ctime: recent}, recent.Truncate(time.Second), AgeCreated},
		{"no btime", File{Mtime: old, Ctime: recent}, recent, AgeChanged},
	} {
		if got, from := tc.f.Age(); !got.Equal(tc.want) || from != tc.from {
			t.Errorf("%s: %v %s, want %v %s", tc.name, got, from, tc.want, tc.from)
		}
	}
}
