package mover

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// `zfs-tierd move` is a run with a target filter: the same
// plan and the same moves as a night, but only for the files given, to
// the HDDs or to the SSD, regardless of the schedule and min_age.

// Tier is where move puts its targets.
type Tier string

const (
	ToHDD Tier = "hdd"
	ToSSD Tier = "ssd"
)

// Target is the filter of a move run.
type Target struct {
	To    Tier
	Items []TargetItem
	// Until is when the keep entries of a move to the SSD expire
	// (--until); zero: the move plus the dataset's min_age.
	Until time.Time
	// Pin: zfs-tierd pin, a move to the SSD whose entries never expire.
	Pin bool
}

// TargetItem is one target: a file or directory of a tree member, or a
// whole member with the members below it (--dataset).
type TargetItem struct {
	// Arg is the target as given on the command line.
	Arg string
	// Dataset is the configured dataset whose tree holds the target,
	// Member the filesystem, GUID its dataset GUID (0 unknown).
	Dataset string
	Member  string
	GUID    uint64
	// Rel is the path relative to the member's mountpoint ("" for a
	// whole member).
	Rel string
	// Ino and Btime (creation time, unix seconds; 0 unknown) identify
	// the file or directory.
	Ino   uint64
	Btime int64
	IsDir bool
	// Whole: the member and every member of the tree below it.
	Whole bool
}

// Datasets returns the configured datasets with a target, in the order
// of the config.
func (t *Target) Datasets(cfg []config.Dataset) []config.Dataset {
	var out []config.Dataset
	for _, d := range cfg {
		if slices.ContainsFunc(t.Items, func(it TargetItem) bool { return it.Dataset == d.Name }) {
			out = append(out, d)
		}
	}
	return out
}

// covers reports whether item applies to member of dataset.
func (it TargetItem) covers(dataset, member string) bool {
	if it.Dataset != dataset {
		return false
	}
	return it.Member == member || it.Whole && strings.HasPrefix(member, it.Member+"/")
}

// Keep returns the keep entry of the item (move --to ssd).
func (it TargetItem) Keep(until time.Time) KeepEntry {
	return KeepEntry{Dataset: it.Dataset, Member: it.Member, GUID: it.GUID, Path: it.Arg, Rel: it.Rel, Inode: it.Ino,
		Btime: it.Btime, IsDir: it.IsDir, Whole: it.Whole, Until: until}
}

// Pin returns the pin of the item (zfs-tierd pin).
func (it TargetItem) Pin() KeepEntry {
	e := it.Keep(time.Time{})
	e.Pinned = true
	return e
}

// marks returns the marks of the items that apply to member of dataset
// and the index of an item covering the whole member (-1 if none).
func (t *Target) marks(dataset, member string) (marks, int) {
	ms := marks{}
	whole := -1
	for i, it := range t.Items {
		if !it.covers(dataset, member) {
			continue
		}
		if it.Whole {
			whole = i
			continue
		}
		ms.add(it.Ino, it.Btime, it.Btime != 0, it.IsDir, i)
	}
	return ms, whole
}

// TargetError is a target that cannot be moved (exit 2: a wrong
// argument).
type TargetError struct {
	Arg string
	Msg string
	Fix string // a command that fixes it, "" if none
	// Note says more where there is room (explain's answer for a path
	// outside the trees), "" if none.
	Note string
	// Outside: the path lies outside every usable tree (not in one, a
	// disabled dataset, a skipped member): explain's answer, not an error.
	Outside bool
}

func (e *TargetError) Error() string {
	return ui.Safe(e.Arg) + ": " + e.Msg
}

// NotInTreeMsg: a path in no filesystem of an enabled configured tree.
const NotInTreeMsg = "not inside a configured, enabled dataset tree"

// treeMember is a filesystem of a configured tree for the resolution.
type treeMember struct {
	dataset, name, mountpoint string
	guid                      uint64
	skip                      *SkippedMember // why the mover leaves it alone, nil if usable
}

// Resolver turns the arguments of move into targets.
type Resolver struct {
	ZFS *zfs.Client
	// MountInfo is the mount table (scan.MountInfo).
	MountInfo string
	// Datasets are the configured datasets (disabled ones only name the
	// error).
	Datasets []config.Dataset
	// Warn receives notes about a target (a directory holding the
	// mountpoint of another member, whose files it does not include).
	Warn func(msg string, attrs ...any)
	// Mountpoints: Path resolves a member's mountpoint as Dataset does
	// (explain); move asks for --dataset instead.
	Mountpoints bool
	// To is the direction of the move, for the hints; empty: either.
	To Tier

	members []treeMember
}

// load reads the trees of the enabled configured datasets.
func (r *Resolver) load(ctx context.Context) error {
	if r.members != nil {
		return nil
	}
	r.members = []treeMember{}
	for _, d := range r.Datasets {
		if !d.IsEnabled() {
			continue
		}
		t, err := r.ZFS.DatasetTree(ctx, d.Name)
		if err != nil {
			return fmt.Errorf("dataset %s: %w", d.Name, err)
		}
		if err := ResolveLegacy(r.MountInfo, t); err != nil {
			return fmt.Errorf("dataset %s: mountpoint=legacy members: %w", d.Name, err)
		}
		for _, n := range t.Filesystems {
			m := treeMember{dataset: d.Name, name: n.Name, mountpoint: filepath.Clean(n.Props["mountpoint"].Value), guid: NodeGUID(n),
				skip: MemberSkip(n, nil)}
			if m.skip == nil && r.MountInfo != "" {
				if err := MountCheck(r.MountInfo, n.Name, m.mountpoint); err != nil {
					m.skip = &SkippedMember{Name: n.Name, Status: "skipped", Reason: err.Error()}
				}
			}
			r.members = append(r.members, m)
		}
	}
	return nil
}

// configured lists the enabled configured datasets for error hints.
func (r *Resolver) configured() string {
	var n []string
	for _, d := range r.Datasets {
		if d.IsEnabled() {
			n = append(n, d.Name)
		}
	}
	if len(n) == 0 {
		return "no dataset is enabled in the config"
	}
	return "configured: " + strings.Join(n, ", ")
}

// Dataset resolves move --dataset ds: a configured dataset or a member
// of a configured tree, with the members below it.
func (r *Resolver) Dataset(ctx context.Context, ds string) (TargetItem, error) {
	if err := r.load(ctx); err != nil {
		return TargetItem{}, err
	}
	for _, m := range r.members {
		if m.name != ds {
			continue
		}
		if m.skip != nil {
			return TargetItem{}, &TargetError{Arg: ds, Msg: m.skip.Reason + ", skipped", Fix: m.skip.Fix}
		}
		it := TargetItem{Arg: ds, Dataset: m.dataset, Member: ds, GUID: m.guid, Whole: true, IsDir: true}
		var st unix.Statx_t
		if unix.Statx(unix.AT_FDCWD, m.mountpoint, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_BTIME, &st) == nil {
			it.Ino = st.Ino
			if st.Mask&unix.STATX_BTIME != 0 {
				it.Btime = st.Btime.Sec
			}
		}
		return it, nil
	}
	for _, d := range r.Datasets {
		if d.Name == ds && !d.IsEnabled() {
			return TargetItem{}, &TargetError{Arg: ds, Msg: "dataset is disabled in the config"}
		}
	}
	return TargetItem{}, &TargetError{Arg: ds, Msg: "not in a configured dataset tree", Fix: "zfs-tierd dataset", Note: r.configured()}
}

// Path resolves a file or directory argument: it must lie in
// a usable member of an enabled configured tree; no symlink anywhere on
// the path (an error naming it), no mount crossing between the member's
// mountpoint and the target (the rewrite's safe open, rewrite.Root.Stat);
// not the mountpoint itself (that is --dataset).
func (r *Resolver) Path(ctx context.Context, arg string) (TargetItem, error) {
	if err := r.load(ctx); err != nil {
		return TargetItem{}, err
	}
	abs, err := filepath.Abs(arg)
	if err != nil {
		return TargetItem{}, &TargetError{Arg: arg, Msg: err.Error()}
	}
	if link, target, err := symlinkOn(abs); errors.Is(err, os.ErrNotExist) {
		return TargetItem{}, &TargetError{Arg: arg, Msg: "no such file or directory"}
	} else if err != nil {
		return TargetItem{}, &TargetError{Arg: arg, Msg: err.Error()}
	} else if link == abs {
		// The target is anyone's bytes: quoted if it holds control characters.
		return TargetItem{}, &TargetError{Arg: arg, Msg: fmt.Sprintf("symlink to %s, give the real path", ui.Safe(target))}
	} else if link != "" {
		return TargetItem{}, &TargetError{Arg: arg, Msg: fmt.Sprintf("leads through the symlink %s -> %s, give the real path", ui.Safe(link), ui.Safe(target))}
	}
	var best *treeMember
	for i := range r.members {
		m := &r.members[i]
		if abs == m.mountpoint || strings.HasPrefix(abs, m.mountpoint+"/") || m.mountpoint == "/" {
			if best == nil || len(m.mountpoint) > len(best.mountpoint) {
				best = m
			}
		}
	}
	if best == nil {
		return TargetItem{}, &TargetError{Arg: arg, Msg: NotInTreeMsg, Fix: "zfs-tierd dataset",
			Note: r.configured(), Outside: true}
	}
	if best.skip != nil {
		return TargetItem{}, &TargetError{Arg: arg, Msg: fmt.Sprintf("lies on %s: %s, skipped", best.name, best.skip.Reason), Fix: best.skip.Fix,
			Outside: true}
	}
	if abs == best.mountpoint && r.Mountpoints {
		it, err := r.Dataset(ctx, best.name)
		it.Arg = arg
		return it, err
	}
	if abs == best.mountpoint {
		return TargetItem{}, &TargetError{Arg: arg, Msg: "mountpoint of " + best.name,
			Fix: r.moveDataset(best.name)}
	}
	rel := strings.TrimPrefix(abs, strings.TrimSuffix(best.mountpoint, "/")+"/")
	root, err := rewrite.OpenDir(best.mountpoint)
	if err != nil {
		return TargetItem{}, &TargetError{Arg: arg, Msg: fmt.Sprintf("cannot open the mountpoint %s of %s: %v", best.mountpoint, best.name, err)}
	}
	defer root.Close()
	st, err := root.Stat(rel)
	switch {
	case errors.Is(err, unix.ELOOP):
		return TargetItem{}, &TargetError{Arg: arg, Msg: "leads through a symlink, give the real path"}
	case errors.Is(err, unix.EXDEV):
		msg := "the path crosses into another filesystem"
		if point, src, fstype, ok, _ := scan.MountUnder(r.MountInfo, abs); ok && point != best.mountpoint {
			msg = fmt.Sprintf("lies on %s (%s) mounted at %s, not on %s", src, fstype, point, best.name)
		}
		return TargetItem{}, &TargetError{Arg: arg, Msg: msg}
	case err != nil:
		return TargetItem{}, &TargetError{Arg: arg, Msg: err.Error()}
	}
	it := TargetItem{Arg: arg, Dataset: best.dataset, Member: best.name, GUID: best.guid, Rel: rel, Ino: st.Ino}
	if st.Mask&unix.STATX_BTIME != 0 {
		it.Btime = st.Btime.Sec
	}
	switch uint32(st.Mode) & unix.S_IFMT {
	case unix.S_IFREG:
	case unix.S_IFDIR:
		it.IsDir = true
		// Members mounted inside the directory are other filesystems:
		// not part of this target.
		for _, m := range r.members {
			if m.dataset == best.dataset && strings.HasPrefix(m.mountpoint, abs+"/") && r.Warn != nil {
				r.Warn(m.name+" is mounted inside the target: not included",
					"target", arg, "member", m.name, "mountpoint", m.mountpoint,
					"fix", r.moveDataset(m.name))
			}
		}
	default:
		return TargetItem{}, &TargetError{Arg: arg, Msg: "not a regular file or directory"}
	}
	return it, nil
}

// moveDataset is the command that moves the whole dataset name.
func (r *Resolver) moveDataset(name string) string {
	to := string(r.To)
	if to == "" {
		to = "ssd|hdd"
	}
	return "zfs-tierd move --to " + to + " --dataset " + shell.Quote(name)
}

// symlinkOn returns the first symlink on the absolute path abs (every
// prefix, the last component included) and where it points, "" if none.
// An error if a component does not exist.
func symlinkOn(abs string) (link, target string, err error) {
	cur := "/"
	for c := range strings.SplitSeq(strings.TrimPrefix(abs, "/"), "/") {
		if c == "" {
			continue
		}
		cur = filepath.Join(cur, c)
		fi, err := os.Lstat(cur)
		if err != nil {
			return "", "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			t, _ := os.Readlink(cur)
			return cur, t, nil
		}
	}
	return "", "", nil
}

// Dedupe drops items that name the same target twice.
func Dedupe(items []TargetItem) []TargetItem {
	var out []TargetItem
	for _, it := range items {
		if !slices.ContainsFunc(out, func(o TargetItem) bool {
			return o.Dataset == it.Dataset && o.Member == it.Member && o.Whole == it.Whole && o.Ino == it.Ino && o.IsDir == it.IsDir
		}) {
			out = append(out, it)
		}
	}
	return out
}
