package mover

import "zfs-tierd/internal/scan"

// Marks of files and directories of one member, matched by inode and
// creation time (the targets of `zfs-tierd move` and the keep list): an
// inode survives mv and rename, the creation time tells a
// reused inode number apart.

// mark is one file or directory to match: inode, creation time in whole
// seconds (like scan.Tree; known false: matches any), and the index it
// stands for (a target, a keep entry).
type mark struct {
	ino   uint64
	btime int64
	known bool
	dir   bool
	idx   int
}

// marks indexes marks by inode.
type marks map[uint64][]mark

func (ms marks) add(ino uint64, btime int64, known, dir bool, idx int) {
	ms[ino] = append(ms[ino], mark{ino: ino, btime: btime, known: known, dir: dir, idx: idx})
}

// find returns the index of the first mark of ino whose creation time
// matches, -1 if none. A mark or an object without a known creation
// time matches by inode alone.
func (ms marks) find(ino uint64, btime int64, known, dir bool) int {
	for _, m := range ms[ino] {
		if m.dir == dir && (!m.known || !known || m.btime == btime) {
			return m.idx
		}
	}
	return -1
}

// cover returns, per file position of t, the index of the nearest mark
// covering it: the file itself, else its directory or the closest one
// above it (the directory chain of the file's first path, as the walk
// saw it). -1: not covered. A hard link in another directory does not
// count; a file moved out of a marked directory is no longer covered,
// one moved into it is. whole (>= 0) covers every file with that
// index (a whole filesystem).
func cover(t *scan.Tree, ms marks, whole int) []int32 {
	n := t.Len()
	out := make([]int32, n)
	if whole >= 0 {
		for i := range out {
			out[i] = int32(whole)
		}
		return out
	}
	dirs := make([]int32, t.Dirs())
	for d := range dirs {
		parent, ino, btime, known := t.DirIdent(int32(d))
		dirs[d] = -1
		if ino != 0 {
			dirs[d] = int32(ms.find(ino, btime, known, true))
		}
		if dirs[d] < 0 && parent >= 0 {
			dirs[d] = dirs[parent]
		}
	}
	for i := range out {
		dir, ino, btime, known := t.FileIdent(i)
		out[i] = int32(ms.find(ino, btime, known, false))
		if out[i] < 0 && int(dir) < len(dirs) {
			out[i] = dirs[dir]
		}
	}
	return out
}
