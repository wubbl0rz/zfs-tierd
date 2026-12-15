package scan

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// One records the file and the directories above it with their inodes,
// like Walk, and its link count; it never follows a symlink.
func TestOne(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(root, "a", "b", "f.bin")
	if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(f, filepath.Join(root, "g.bin")); err != nil {
		t.Fatal(err)
	}
	tr, nlink, err := One(root, "a/b/f.bin")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Len() != 1 || nlink != 2 || tr.Path(0) != "a/b/f.bin" {
		t.Fatalf("len %d nlink %d path %q", tr.Len(), nlink, tr.Path(0))
	}
	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join(root, "a", "b"), &st); err != nil {
		t.Fatal(err)
	}
	dir, _, _, _ := tr.FileIdent(0)
	if _, ino, _, _ := tr.DirIdent(dir); ino != st.Ino {
		t.Errorf("directory inode %d, want %d", ino, st.Ino)
	}
	walked, err := Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := walked.Lookup(tr.Ino(0)); got == nil || got.Size != 4 {
		t.Errorf("walk: %+v", got)
	}

	if err := os.Symlink(filepath.Join(root, "a"), filepath.Join(root, "s")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := One(root, "s/b/f.bin"); err == nil {
		t.Error("followed a symlink")
	}
}
