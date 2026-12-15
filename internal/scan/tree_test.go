package scan

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
	"unsafe"
)

// The compact tree gives back what was put in: paths built from
// directories, hard links in order, times beyond what int64 nanoseconds
// hold, inode flags, creation time in whole seconds.
func TestTreeOf(t *testing.T) {
	far := time.Date(3000, 1, 2, 3, 4, 5, 6, time.UTC) // touch -d can set that
	bt := time.Unix(1700000000, 999)
	tr := TreeOf("/r", 7,
		File{Ino: 30, Paths: []string{"a/b/c.bin", "x/link"}, Size: 5, Mtime: far, Ctime: time.Unix(10, 20), Btime: bt, Blksize: 4096},
		File{Ino: 10, Paths: []string{"top"}, Size: 1, Immutable: true, Uid: 4, Gid: 5},
		File{Ino: 20, Paths: []string{"a/b/d"}, AppendOnly: true},
	)
	if tr.Len() != 3 || tr.Root != "/r" || tr.Dev != 7 {
		t.Fatalf("len %d", tr.Len())
	}
	var inos []uint64
	for i, f := range tr.All() {
		inos = append(inos, f.Ino)
		if tr.Ino(i) != f.Ino || tr.Path(i) != f.Paths[0] {
			t.Errorf("%d: %d %q", i, tr.Ino(i), tr.Path(i))
		}
	}
	if !reflect.DeepEqual(inos, []uint64{10, 20, 30}) {
		t.Errorf("order %v", inos)
	}
	f, ok := tr.Lookup(30)
	if !ok || !reflect.DeepEqual(f.Paths, []string{"a/b/c.bin", "x/link"}) || !f.Mtime.Equal(far) || !f.Ctime.Equal(time.Unix(10, 20)) ||
		!f.Btime.Equal(time.Unix(1700000000, 0)) || f.Blksize != 4096 || f.Size != 5 || f.Immutable || f.AppendOnly {
		t.Errorf("30: %+v", f)
	}
	if f, _ := tr.Lookup(10); !f.Immutable || f.AppendOnly || f.Uid != 4 || f.Gid != 5 || !f.Btime.IsZero() || f.Paths[0] != "top" {
		t.Errorf("10: %+v", f)
	}
	if f, _ := tr.Lookup(20); f.Immutable || !f.AppendOnly {
		t.Errorf("20: %+v", f)
	}
	if _, ok := tr.Lookup(11); ok {
		t.Error("11 found")
	}
	if size, btime, blk, ok := tr.Info(30); !ok || size != 5 || btime.Unix() != 1700000000 || blk != 4096 {
		t.Errorf("info %d %v %d %v", size, btime, blk, ok)
	}
	if n := len(tr.Files()); n != 3 {
		t.Errorf("Files: %d", n)
	}
	if s := unsafe.Sizeof(fileRec{}); s != 72 {
		t.Errorf("fileRec is %d bytes", s)
	}
}

// The same inode seen twice with one link (renamed while the walk ran)
// is one file; the first path stays first.
func TestTreeDuplicate(t *testing.T) {
	tr := NewTree("/r", 1)
	d := tr.AddDir(RootDir, "d")
	tr.AddFile(RootDir, "old", &File{Ino: 5, Size: 1}, 1)
	tr.AddFile(d, "new", &File{Ino: 5, Size: 1}, 1)
	tr.Done()
	if f, ok := tr.Lookup(5); tr.Len() != 1 || !ok || !reflect.DeepEqual(f.Paths, []string{"old", "d/new"}) {
		t.Errorf("%d %+v", tr.Len(), f)
	}
}

// WalkChanged keeps only files changed since a time (the correction run).
func TestWalkChanged(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"a", "sub/b"} {
		p := filepath.Join(root, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	all, err := WalkChanged(root, time.Time{})
	if err != nil || all.Len() != 2 {
		t.Fatalf("all: %v %d", err, all.Len())
	}
	b, _ := all.Lookup(func() uint64 {
		for _, f := range all.All() {
			if f.Paths[0] == "sub/b" {
				return f.Ino
			}
		}
		return 0
	}())
	since, err := WalkChanged(root, b.Ctime)
	if err != nil || since.Len() == 0 {
		t.Fatalf("since b: %v %d", err, since.Len())
	}
	for _, f := range since.All() {
		if f.Ctime.Before(b.Ctime) {
			t.Errorf("older file kept: %+v", f)
		}
	}
	if none, err := WalkChanged(root, time.Now().Add(time.Hour)); err != nil || none.Len() != 0 {
		t.Errorf("future: %v %d", err, none.Len())
	}
}
