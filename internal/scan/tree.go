package scan

import (
	"iter"
	"math"
	"path"
	"slices"
	"strings"
	"time"
)

// Tree is the result of a walk: the regular files of one filesystem,
// keyed by inode (= ZFS object number).
//
// It is stored compactly (about 100 bytes per file with its name instead
// of some 260): every name once in one byte arena, a directory as its
// parent and name, a file as a fixed-size record sorted by inode. Paths
// are built when a file is looked up or listed (File).
type Tree struct {
	Root string
	Dev  uint64
	// Unreadable are the paths the walk could not read: nothing at or
	// below them is in the tree.
	Unreadable []Unreadable

	names []byte
	dirs  []dirRec  // dirs[0] is the root
	recs  []fileRec // sorted by inode once done
	// links holds the further paths of files with more than one hard
	// link, in walk order (the first one is in the record).
	links map[uint64][]pathRef
	// seen: inodes with more than one link already added, with their
	// link count (while building).
	seen map[uint64]uint32
	// unseenLinks: files with a link the walk did not see, below an
	// unreadable path (LinkUnread).
	unseenLinks map[uint64]bool
	sorted      bool
}

// nameRef locates a name in Tree.names: offset << 16 | length.
type nameRef uint64

type dirRec struct {
	parent int32
	name   nameRef
	// ino and btime (seconds, noBtime: unknown) identify the directory
	// (SetDirIdent): the keep list and the targets of move match
	// directories by them (DirIdent).
	ino   uint64
	btime int64
}

type pathRef struct {
	dir  int32
	name nameRef
}

// fileRec is one file of a Tree (72 bytes). Times are kept as seconds
// and nanoseconds (an mtime can be set to any date, beyond what int64
// nanoseconds hold); bit 31 of the nanoseconds, never used by them,
// holds the inode flags.
type fileRec struct {
	ino          uint64
	name         nameRef
	size         int64
	mtime, ctime int64  // seconds
	btime        int64  // seconds (all the inventory compares); noBtime: unknown
	mns, cns     uint32 // nanoseconds | flagAppendOnly, flagImmutable
	uid, gid     uint32
	dir          int32
	blksize      uint32
}

const (
	nsMask        = 1<<31 - 1
	flagImmutable = 1 << 31 // in cns
	flagAppend    = 1 << 31 // in mns
	noBtime       = math.MinInt64
)

// NewTree returns an empty tree of the filesystem mounted on root (device
// dev). Directories and files are added with AddDir and AddFile (the walk
// does), then Done.
func NewTree(root string, dev uint64) *Tree {
	t := &Tree{Root: root, Dev: dev}
	t.dirs = []dirRec{{parent: -1, btime: noBtime}}
	return t
}

// RootDir is the directory index of the root (AddDir, AddFile).
const RootDir int32 = 0

func (t *Tree) addName(name string) nameRef {
	off := len(t.names)
	t.names = append(t.names, name...)
	return nameRef(uint64(off)<<16 | uint64(len(name)&0xffff))
}

func (t *Tree) name(r nameRef) string {
	off, n := uint64(r)>>16, uint64(r)&0xffff
	return string(t.names[off : off+n])
}

// AddDir adds the directory name in directory parent and returns its
// index.
func (t *Tree) AddDir(parent int32, name string) int32 {
	t.dirs = append(t.dirs, dirRec{parent: parent, name: t.addName(name), btime: noBtime})
	return int32(len(t.dirs) - 1)
}

// SetDirIdent sets the inode and creation time (zero: unknown) of
// directory d.
func (t *Tree) SetDirIdent(d int32, ino uint64, btime time.Time) {
	t.dirs[d].ino = ino
	t.dirs[d].btime = noBtime
	if !btime.IsZero() {
		t.dirs[d].btime = btime.Unix()
	}
}

// Dirs returns the number of directories (the root is 0). A directory's
// parent always has a lower index.
func (t *Tree) Dirs() int {
	if t == nil {
		return 0
	}
	return len(t.dirs)
}

// DirIdent returns the parent (-1 for the root), inode and creation time
// in whole seconds (ok false: unknown) of directory d.
func (t *Tree) DirIdent(d int32) (parent int32, ino uint64, btime int64, ok bool) {
	r := &t.dirs[d]
	return r.parent, r.ino, r.btime, r.btime != noBtime
}

// FileIdent returns the directory of the first path, the inode and the
// creation time in whole seconds (ok false: unknown) of the file at
// position i.
func (t *Tree) FileIdent(i int) (dir int32, ino uint64, btime int64, ok bool) {
	r := &t.recs[i]
	return r.dir, r.ino, r.btime, r.btime != noBtime
}

// AddFile adds the regular file name in directory dir with the
// attributes of f (Ino, Size, times, owner, flags, Blksize; f.Paths is
// ignored). nlink is the file's link count: a file with more than one
// link that was added before only gets the path (hard link).
func (t *Tree) AddFile(dir int32, name string, f *File, nlink uint32) {
	if nlink > 1 {
		if _, ok := t.seen[f.Ino]; ok {
			if t.links == nil {
				t.links = map[uint64][]pathRef{}
			}
			t.links[f.Ino] = append(t.links[f.Ino], pathRef{dir, t.addName(name)})
			return
		}
		if t.seen == nil {
			t.seen = map[uint64]uint32{}
		}
		t.seen[f.Ino] = nlink
	}
	r := fileRec{ino: f.Ino, name: t.addName(name), size: f.Size,
		mtime: f.Mtime.Unix(), mns: uint32(f.Mtime.Nanosecond()), ctime: f.Ctime.Unix(), cns: uint32(f.Ctime.Nanosecond()),
		btime: noBtime, uid: f.Uid, gid: f.Gid, dir: dir, blksize: f.Blksize}
	if f.Immutable {
		r.cns |= flagImmutable
	}
	if f.AppendOnly {
		r.mns |= flagAppend
	}
	if !f.Btime.IsZero() {
		r.btime = f.Btime.Unix()
	}
	t.recs = append(t.recs, r)
	t.sorted = false
}

// Done sorts the files by inode and drops what only building needed.
// Lookups call it if needed; call it before a tree is shared between
// goroutines.
func (t *Tree) Done() {
	if t.sorted {
		t.seen = nil
		return
	}
	if !slices.IsSortedFunc(t.recs, cmpRec) {
		slices.SortStableFunc(t.recs, cmpRec)
	}
	// The same inode twice (a file renamed while the walk ran, seen in
	// both places): one file, the later path as a further link.
	out := t.recs[:0]
	for _, r := range t.recs {
		if n := len(out); n > 0 && out[n-1].ino == r.ino {
			if t.links == nil {
				t.links = map[uint64][]pathRef{}
			}
			t.links[r.ino] = append(t.links[r.ino], pathRef{r.dir, r.name})
			continue
		}
		out = append(out, r)
	}
	clear(t.recs[len(out):])
	t.recs = slices.Clip(out)
	if len(t.Unreadable) > 0 {
		for ino, n := range t.seen {
			if uint32(1+len(t.links[ino])) < n {
				if t.unseenLinks == nil {
					t.unseenLinks = map[uint64]bool{}
				}
				t.unseenLinks[ino] = true
			}
		}
	}
	t.seen = nil
	t.dirs = slices.Clip(t.dirs)
	t.names = slices.Clip(t.names)
	t.sorted = true
}

func cmpRec(a, b fileRec) int {
	switch {
	case a.ino < b.ino:
		return -1
	case a.ino > b.ino:
		return 1
	}
	return 0
}

// TreeOf builds a tree from files with their Paths (tests, benchmarks).
func TreeOf(root string, dev uint64, files ...File) *Tree {
	t := NewTree(root, dev)
	dirs := map[string]int32{"": RootDir}
	var dirOf func(d string) int32
	dirOf = func(d string) int32 {
		if i, ok := dirs[d]; ok {
			return i
		}
		parent, name := path.Split(d)
		i := t.AddDir(dirOf(strings.TrimSuffix(parent, "/")), name)
		dirs[d] = i
		return i
	}
	for i := range files {
		f := &files[i]
		paths := f.Paths
		if len(paths) == 0 {
			paths = []string{""}
		}
		for _, p := range paths {
			d, name := path.Split(p)
			t.AddFile(dirOf(strings.TrimSuffix(d, "/")), name, f, uint32(len(paths)))
		}
	}
	t.Done()
	return t
}

// LinkUnread reports whether the file with inode ino has a hard link
// the walk did not see because it lies below an unreadable path
// (Unreadable): the rules may name that path (pinned, keep list).
func (t *Tree) LinkUnread(ino uint64) bool {
	if t == nil {
		return false
	}
	if !t.sorted {
		t.Done()
	}
	return t.unseenLinks[ino]
}

// Len returns the number of files.
func (t *Tree) Len() int {
	if t == nil {
		return 0
	}
	return len(t.recs)
}

// Index returns the position of inode ino in the tree (0 … Len()-1).
func (t *Tree) Index(ino uint64) (int, bool) {
	if t == nil {
		return 0, false
	}
	if !t.sorted {
		t.Done()
	}
	i, ok := slices.BinarySearchFunc(t.recs, ino, func(r fileRec, ino uint64) int {
		switch {
		case r.ino < ino:
			return -1
		case r.ino > ino:
			return 1
		}
		return 0
	})
	return i, ok
}

// Lookup returns the file with inode ino.
func (t *Tree) Lookup(ino uint64) (*File, bool) {
	i, ok := t.Index(ino)
	if !ok {
		return nil, false
	}
	f := &File{}
	var c dirCache
	t.fill(f, i, &c)
	return f, true
}

// Info returns what the inventory needs of inode ino (size, creation
// time, block size) without building its paths.
func (t *Tree) Info(ino uint64) (size int64, btime time.Time, blksize uint32, ok bool) {
	i, ok := t.Index(ino)
	if !ok {
		return 0, time.Time{}, 0, false
	}
	r := &t.recs[i]
	return r.size, r.btimeOf(), r.blksize, true
}

// Ino returns the inode of the file at position i.
func (t *Tree) Ino(i int) uint64 { return t.recs[i].ino }

// All lists the files in inode order with their position. The *File is
// reused for the next file: keep copies of what you need (its Paths
// strings may be kept).
func (t *Tree) All() iter.Seq2[int, *File] {
	return func(yield func(int, *File) bool) {
		if t == nil {
			return
		}
		if !t.sorted {
			t.Done()
		}
		var f File
		var c dirCache
		for i := range t.recs {
			t.fill(&f, i, &c)
			if !yield(i, &f) {
				return
			}
		}
	}
}

// Path returns the first path of the file at position i.
func (t *Tree) Path(i int) string {
	var c dirCache
	r := &t.recs[i]
	return t.join(t.dirPath(r.dir, &c), r.name)
}

// DirPath returns the path of directory d relative to the root ("" for
// the root).
func (t *Tree) DirPath(d int32) string {
	var c dirCache
	return t.dirPath(d, &c)
}

// dirCache remembers the path of the last directory built.
type dirCache struct {
	dir  int32
	path string
	ok   bool
}

// dirPath returns the path of directory d relative to the root ("" for
// the root).
func (t *Tree) dirPath(d int32, c *dirCache) string {
	if d == RootDir {
		return ""
	}
	if c.ok && c.dir == d {
		return c.path
	}
	var parts []string
	for i := d; i != RootDir; i = t.dirs[i].parent {
		parts = append(parts, t.name(t.dirs[i].name))
	}
	slices.Reverse(parts)
	p := strings.Join(parts, "/")
	*c = dirCache{dir: d, path: p, ok: true}
	return p
}

func (t *Tree) join(dir string, name nameRef) string {
	if dir == "" {
		return t.name(name)
	}
	off, n := uint64(name)>>16, uint64(name)&0xffff
	var b strings.Builder
	b.Grow(len(dir) + 1 + int(n))
	b.WriteString(dir)
	b.WriteByte('/')
	b.Write(t.names[off : off+n])
	return b.String()
}

// fill sets f to the file at position i.
func (t *Tree) fill(f *File, i int, c *dirCache) {
	r := &t.recs[i]
	paths := []string{t.join(t.dirPath(r.dir, c), r.name)}
	for _, l := range t.links[r.ino] {
		var lc dirCache
		paths = append(paths, t.join(t.dirPath(l.dir, &lc), l.name))
	}
	*f = File{Ino: r.ino, Paths: paths, Size: r.size, Mtime: time.Unix(r.mtime, int64(r.mns&nsMask)),
		Ctime: time.Unix(r.ctime, int64(r.cns&nsMask)), Uid: r.uid, Gid: r.gid, Immutable: r.cns&flagImmutable != 0,
		AppendOnly: r.mns&flagAppend != 0, Btime: r.btimeOf(), Blksize: r.blksize}
}

// btimeOf is the creation time in whole seconds (zero: unknown).
func (r *fileRec) btimeOf() time.Time {
	if r.btime == noBtime {
		return time.Time{}
	}
	return time.Unix(r.btime, 0)
}

// Files returns every file by inode, each a copy (tests and small
// trees: a map of every file is what the compact tree avoids).
func (t *Tree) Files() map[uint64]*File {
	out := make(map[uint64]*File, t.Len())
	for _, f := range t.All() {
		c := *f
		out[f.Ino] = &c
	}
	return out
}

// DirIndex returns the index of the directory at rel ("" for the root),
// ok false if the tree has none there (tests, SetDirIdent).
func (t *Tree) DirIndex(rel string) (int32, bool) {
	var c dirCache
	for d := range t.dirs {
		if t.dirPath(int32(d), &c) == rel {
			return int32(d), true
		}
	}
	return 0, false
}
