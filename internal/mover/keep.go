package mover

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"zfs-tierd/internal/fsx"
)

// The keep list: `zfs-tierd move --to ssd` keeps its
// targets on the SSD for the dataset's min_age without touching the
// files (no xattr, no ctime change: backup tools see nothing). One entry
// per target, not per file: a directory with two million files is one
// entry and covers everything below it (matched through the directory
// chain of the walk, cover). The plans of every night skip covered files
// with reason kept_on_ssd until the entry expires.

// KeepFile is the keep list in the state directory.
const KeepFile = "keep.json"

// KeepEntry is one target kept on the SSD.
type KeepEntry struct {
	// Dataset is the configured dataset, Member the filesystem of its
	// tree that holds the target, GUID the dataset GUID of Member: the
	// entry follows a zfs rename of the member. Entries without a GUID
	// (0) match by name.
	Dataset string `json:"dataset"`
	Member  string `json:"member"`
	GUID    uint64 `json:"guid,omitempty"`
	// Path is the target as shown at the move (logs only), Rel the path
	// below the member's mountpoint ("" for a whole member, or unknown).
	Path string `json:"path"`
	Rel  string `json:"rel,omitempty"`
	// Inode and Btime (creation time, unix seconds like the directory
	// scan; 0: unknown, matches by inode alone) identify the file or
	// directory: an inode survives mv and rename.
	Inode uint64 `json:"inode"`
	Btime int64  `json:"btime"`
	IsDir bool   `json:"is_dir"`
	// Whole: the member and every member of the tree below it (move
	// --dataset); Inode and Btime are those of its root directory.
	Whole bool `json:"whole,omitempty"`
	// Until is when the entry expires: the move plus min_age.
	Until time.Time `json:"until"`
}

// same reports whether e and o name the same target: the same member
// by GUID if both know it, else by name.
func (e KeepEntry) same(o KeepEntry) bool {
	member := e.Dataset == o.Dataset && e.Member == o.Member
	if e.GUID != 0 && o.GUID != 0 {
		member = e.GUID == o.GUID
	}
	return member && e.Whole == o.Whole &&
		(e.Whole || e.Inode == o.Inode && e.Btime == o.Btime && e.IsDir == o.IsDir)
}

// KeepPlace is where a filesystem is now: its name and mountpoint.
type KeepPlace struct {
	Name, Mountpoint string
}

// At returns e for its member now at pl (after a zfs rename): Member
// and Path name the member's current name and mountpoint.
func (e KeepEntry) At(pl KeepPlace) KeepEntry {
	if pl.Name == e.Member {
		return e
	}
	e.Member = pl.Name
	switch {
	case e.Whole:
		e.Path = pl.Name
	case e.Rel != "" && filepath.IsAbs(pl.Mountpoint):
		e.Path = filepath.Join(pl.Mountpoint, e.Rel)
	}
	return e
}

// keepIn returns keep as it applies to the tree of dataset, whose
// filesystems are at (by GUID): an entry with a GUID names its member
// as it is now, or applies to nothing here (Dataset "") when the member
// is not in the tree. Same length and order as keep.
func keepIn(keep []KeepEntry, dataset string, at map[uint64]KeepPlace) []KeepEntry {
	out := slices.Clone(keep)
	for i, e := range out {
		if e.GUID == 0 {
			continue
		}
		pl, ok := at[e.GUID]
		if !ok {
			out[i].Dataset = ""
			continue
		}
		out[i] = e.At(pl)
		out[i].Dataset = dataset
	}
	return out
}

// covers reports whether the entry applies to member of dataset (the
// marks are matched later).
func (e KeepEntry) covers(dataset, member string) bool {
	if e.Dataset != dataset {
		return false
	}
	return e.Member == member || e.Whole && strings.HasPrefix(member, e.Member+"/")
}

type keepFile struct {
	Entries []KeepEntry `json:"entries"`
}

// ErrKeepCorrupt marks a keep list that was read but does not parse:
// UpdateKeep replaces it. Any other error of LoadKeep (EIO, EACCES, ...)
// leaves the file alone.
var ErrKeepCorrupt = errors.New("keep list corrupt")

// readKeep reads the keep list file; a variable for tests.
var readKeep = os.ReadFile

// LoadKeep reads the keep list in dir (missing: empty). A corrupt file
// (wraps ErrKeepCorrupt) or a read error is an error; the plans warn and
// go on without it (it never blocks a run).
func LoadKeep(dir string) ([]KeepEntry, error) {
	if dir == "" {
		return nil, nil
	}
	b, err := readKeep(filepath.Join(dir, KeepFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f keepFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w: %w", filepath.Join(dir, KeepFile), ErrKeepCorrupt, err)
	}
	return f.Entries, nil
}

// UpdateKeep rewrites the keep list in dir: entries of remove and
// entries for the same targets as add go, expired entries (Until before
// now) are dropped, add is appended. A corrupt list is replaced
// (corrupt reports it, the caller warns); a list that cannot be read
// (EIO, EACCES, ...) is left alone and is the error: replacing it would
// drop every other entry. Nothing to write: the
// file is left as it is (or removed when it would be empty).
func UpdateKeep(dir string, add, remove []KeepEntry, now time.Time) (corrupt error, err error) {
	old, lerr := LoadKeep(dir)
	if lerr != nil {
		if !errors.Is(lerr, ErrKeepCorrupt) {
			return nil, lerr
		}
		corrupt = lerr
	}
	var out []KeepEntry
	for _, e := range old {
		gone := e.Until.Before(now) ||
			slices.ContainsFunc(add, e.same) || slices.ContainsFunc(remove, e.same)
		if !gone {
			out = append(out, e)
		}
	}
	out = append(out, add...)
	path := filepath.Join(dir, KeepFile)
	if len(out) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return corrupt, err
		}
		return corrupt, nil
	}
	b, err := json.MarshalIndent(keepFile{Entries: out}, "", "  ")
	if err != nil {
		return corrupt, err
	}
	if err := fsx.MkdirState(dir); err != nil {
		return corrupt, err
	}
	return corrupt, fsx.WriteAtomic(path, append(b, '\n'), 0o600)
}

// KeptMsg is the INFO of every plan per keep entry that holds files on
// the SSD tonight.
const KeptMsg = "kept on the SSD by move --to ssd"

// KeepUnreadableMsg warns about a corrupt keep list.
const KeepUnreadableMsg = "keep list unreadable: ignored"

// keepMarks returns the marks of the entries of keep that apply to
// member of dataset at now, and the index of an entry covering the
// whole member (-1 if none).
func keepMarks(keep []KeepEntry, dataset, member string, now time.Time) (marks, int) {
	ms := marks{}
	whole := -1
	for i, e := range keep {
		if e.Until.Before(now) || !e.covers(dataset, member) {
			continue
		}
		if e.Whole {
			whole = i
			continue
		}
		ms.add(e.Inode, e.Btime, e.Btime != 0, e.IsDir, i)
	}
	return ms, whole
}
