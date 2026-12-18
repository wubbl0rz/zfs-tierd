package fsx

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// me is the uid CheckOwner trusts besides root in these tests.
var me = uint32(os.Getuid())

func mkdir(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(p, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil { // past the umask
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(p, []byte("x"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// safeDir returns a new directory only root and the test user can
// change (the temp dirs above it: /tmp has the sticky bit).
func safeDir(t *testing.T) string {
	t.Helper()
	d := filepath.Join(t.TempDir(), "safe")
	mkdir(t, d, 0o755)
	if err := os.Chmod(filepath.Dir(d), 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}

func unsafeErr(t *testing.T, err error, path, problem string) {
	t.Helper()
	u, ok := errors.AsType[*UnsafeError](err)
	if !ok || u.Path != path || !strings.HasPrefix(u.Problem, problem) {
		t.Errorf("want %s %s, got %v", path, problem, err)
	}
}

// The config, the state directory and the binary, and every directory
// above them, must be owned by root and writable by root only; a
// world-writable directory with the sticky bit above them is fine.
func TestCheckOwner(t *testing.T) {
	d := safeDir(t)
	cfg := filepath.Join(d, "config.yaml")
	writeFile(t, cfg, 0o644)
	if err := CheckOwner("config file", cfg, me); err != nil {
		t.Fatalf("safe: %v", err)
	}
	if err := CheckOwner("state directory", filepath.Join(d, "state", "sub"), me); err != nil {
		t.Errorf("not created yet: %v", err)
	}

	os.Chmod(cfg, 0o666)
	unsafeErr(t, CheckOwner("config file", cfg, me), cfg, "writable by others")
	os.Chmod(cfg, 0o644)
	os.Chmod(d, 0o777)
	unsafeErr(t, CheckOwner("config file", cfg, me), d, "writable by others")
	err := CheckOwner("config file", cfg, me)
	if want := "directory " + d + " of the config file is writable by others"; err == nil || err.Error() != want {
		t.Errorf("message %q", err)
	}
	// Sticky: fine above the target, not as the target itself.
	os.Chmod(d, os.ModeSticky|0o777)
	if err := CheckOwner("config file", cfg, me); err != nil {
		t.Errorf("sticky directory above: %v", err)
	}
	unsafeErr(t, CheckOwner("state directory", d, me), d, "writable by others")
	os.Chmod(d, 0o755)

	// Owned by another user.
	other := uint32(65534)
	if me != 0 {
		// Without root nothing can be chowned: trust nobody but root, so
		// the test user's files count as another user's.
		other, me = me, 0
		t.Cleanup(func() { me = other })
	} else if err := os.Chown(cfg, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	unsafeErr(t, CheckOwner("config file", cfg, me), cfg, "owned by uid")
}

// A symlinked config is checked where it points: a link from a safe
// directory into an unsafe one is refused.
func TestCheckOwnerSymlink(t *testing.T) {
	d := safeDir(t)
	bad := filepath.Join(d, "bad")
	mkdir(t, bad, 0o777)
	writeFile(t, filepath.Join(bad, "config.yaml"), 0o644)
	link := filepath.Join(d, "config.yaml")
	if err := os.Symlink(filepath.Join(bad, "config.yaml"), link); err != nil {
		t.Fatal(err)
	}
	unsafeErr(t, CheckOwner("config file", link, me), bad, "writable by others")
}

// The state files are appended to without following a symlink; a FIFO
// or a hard link planted there is refused.
func TestOpenAppend(t *testing.T) {
	d := t.TempDir()
	target := filepath.Join(d, "target")
	writeFile(t, target, 0o644)
	ok := filepath.Join(d, "ok.jsonl")
	f, err := OpenAppend(ok)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if st, _ := os.Stat(ok); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	sym := filepath.Join(d, "sym.jsonl")
	os.Symlink(target, sym)
	if _, err := OpenAppend(sym); !errors.Is(err, syscall.ELOOP) {
		t.Errorf("symlink: %v", err)
	}
	fifo := filepath.Join(d, "fifo.jsonl")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenAppend(fifo); err == nil {
		t.Error("FIFO opened")
	}
	hard := filepath.Join(d, "hard.jsonl")
	os.Link(target, hard)
	if _, err := OpenAppend(hard); err == nil {
		t.Error("hard link opened")
	}
	if b, _ := os.ReadFile(target); string(b) != "x" {
		t.Errorf("target changed: %q", b)
	}
}

// WriteAtomic syncs the file before the rename and the directory after
// it; a symlink at path is replaced, never written through.
func TestWriteAtomic(t *testing.T) {
	var synced []string
	fsync = func(f *os.File) error {
		synced = append(synced, f.Name())
		return f.Sync()
	}
	t.Cleanup(func() { fsync = (*os.File).Sync })
	d := t.TempDir()
	target := filepath.Join(d, "target")
	writeFile(t, target, 0o644)
	p := filepath.Join(d, "keep.json")
	os.Symlink(target, p)
	if err := WriteAtomic(p, []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "new\n" {
		t.Errorf("content %q", b)
	}
	if st, _ := os.Lstat(p); !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	if b, _ := os.ReadFile(target); string(b) != "x" {
		t.Errorf("written through the symlink: %q", b)
	}
	if len(synced) != 2 || !strings.HasPrefix(filepath.Base(synced[0]), ".keep.json.") || synced[1] != d {
		t.Errorf("synced %q", synced)
	}
	ents, _ := os.ReadDir(d)
	if len(ents) != 2 {
		t.Errorf("left behind: %v", ents)
	}
}

// Every write-temp-then-rename of the program goes through WriteAtomic:
// no os.Rename or os.CreateTemp elsewhere.
func TestAtomicWritesUseHelper(t *testing.T) {
	root := filepath.Join("..", "..")
	var bad []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "fsx" || d.Name() == "test" || d.Name() == "docs" || strings.HasPrefix(d.Name(), ".")) && p != root {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if x, ok := sel.X.(*ast.Ident); ok && x.Name == "os" && (sel.Sel.Name == "Rename" || sel.Sel.Name == "CreateTemp") {
					bad = append(bad, fset.Position(sel.Pos()).String())
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) > 0 {
		t.Errorf("use fsx.WriteAtomic:\n%s", strings.Join(bad, "\n"))
	}
}

// WriteTest writes into the state directory, or its nearest existing
// parent while it does not exist, and leaves nothing behind; a
// directory nobody may write to is an error.
func TestWriteTest(t *testing.T) {
	dir := t.TempDir()
	if got, err := WriteTest(dir); err != nil || got != dir {
		t.Errorf("writable: %q %v", got, err)
	}
	if got, err := WriteTest(filepath.Join(dir, "a", "b")); err != nil || got != dir {
		t.Errorf("missing: %q %v", got, err)
	}
	if ents, err := os.ReadDir(dir); err != nil || len(ents) != 0 {
		t.Errorf("left behind: %v %v", ents, err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes anyway")
	}
	ro := filepath.Join(dir, "ro")
	mkdir(t, ro, 0o500)
	t.Cleanup(func() { os.Chmod(ro, 0o700) })
	if got, err := WriteTest(ro); err == nil || got != ro {
		t.Errorf("read-only: %q %v", got, err)
	}
}
