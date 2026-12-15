package scan

import (
	"fmt"
	"path"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// One returns a tree of root with the one regular file at rel (slash
// separated) and the directories above it, each with its inode and
// creation time like Walk: what a walk would record for that file, so
// the rules see it the same way (keep entries of a directory above it
// included). Every path is resolved beneath root like the rewrite
// (statBeneath). nlink is the file's link count: Walk would list its
// other paths too.
func One(root, rel string) (t *Tree, nlink uint32, err error) {
	var rst syscall.Stat_t
	if err := syscall.Lstat(root, &rst); err != nil {
		return nil, 0, fmt.Errorf("stat %s: %w", root, err)
	}
	dev := uint64(rst.Dev)
	t = NewTree(root, dev)
	var st unix.Statx_t
	if err := statBeneath(root, dev, ".", &st); err != nil {
		return nil, 0, fmt.Errorf("stat %s: %w", root, err)
	}
	t.SetDirIdent(RootDir, st.Ino, btimeOf(&st))
	dir := RootDir
	parts := strings.Split(rel, "/")
	for i, name := range parts[:len(parts)-1] {
		if err := statBeneath(root, dev, path.Join(parts[:i+1]...), &st); err != nil {
			return nil, 0, fmt.Errorf("stat %s: %w", path.Join(parts[:i+1]...), err)
		}
		if uint32(st.Mode)&syscall.S_IFMT != syscall.S_IFDIR {
			return nil, 0, fmt.Errorf("%s: not a directory", path.Join(parts[:i+1]...))
		}
		dir = t.AddDir(dir, name)
		t.SetDirIdent(dir, st.Ino, btimeOf(&st))
	}
	if err := statBeneath(root, dev, rel, &st); err != nil {
		return nil, 0, fmt.Errorf("stat %s: %w", rel, err)
	}
	if uint32(st.Mode)&syscall.S_IFMT != syscall.S_IFREG {
		return nil, 0, fmt.Errorf("%s: not a regular file", rel)
	}
	f := fileOf(&st)
	// Added as the only link: the other paths are not known here.
	t.AddFile(dir, parts[len(parts)-1], &f, 1)
	t.Done()
	return t, st.Nlink, nil
}
