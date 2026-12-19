package mover

import (
	"context"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

// A run that holds the mover lock tidies the keep list after each plan
// (Env.PruneKeep): an entry whose file or directory its scan no longer
// finds (inode and creation time) is removed, so is one whose
// filesystem is gone from the pool; the others get the path they have
// now and where their files are (KeepEntry.Placed, shown by
// zfs-tierd pins). A pinned file whose path holds another regular file
// now (an editor saving by rename, rsync without --inplace) moves its
// pin to that file: the user pinned what is at the path. The plan pins
// the new file already (rebindReplaced), so it is not moved to the HDDs
// in between; dry runs and explain plan the same without writing. A
// directory pin follows its inode only, a timed entry too: it ends soon
// anyway.

// keepFound is what the scan of a plan found of one keep entry.
type keepFound struct {
	// gone: no file or directory of the entry in its scanned member.
	gone bool
	// away: its member is not in the dataset's tree; gone if no
	// filesystem of the pool is it (RefreshKeep).
	away bool
	// rel is the path below the member's mountpoint now ("" for a
	// whole member), mountpoint the member's.
	rel, mountpoint string
	// replaced: a pinned file is gone, but its path holds a new file,
	// whose inode and creation time (0: unknown) are ino and btime.
	replaced bool
	ino      uint64
	btime    int64
}

// keptPin reports whether entry i of the plan's keep list is a pin.
func (p *Plan) keptPin(i int) bool { return i >= 0 && i < len(p.keep) && p.keep[i].Pinned }

// findKept looks for the entries of the keep list of p's dataset in the
// scanned trees of its members (at: the tree's filesystems by GUID). An
// entry in a member that was not scanned (skipped) or whose scan missed
// paths (unreadable) is left out: nothing can be told.
func (e *Env) findKept(p *Plan, at map[uint64]KeepPlace) map[int]keepFound {
	now := e.Now()
	members := map[string]*Member{}
	for _, m := range p.Members {
		members[m.Name] = m
	}
	skipped := map[string]bool{}
	for _, sk := range p.SkippedMembers {
		skipped[sk.Name] = true
	}
	out := map[int]keepFound{}
	byMember := map[string]marks{}
	// pinned files by member, the candidates for replaced.
	pinnedFiles := map[string][]int{}
	for i, k := range p.keep {
		if i >= len(e.keep) || e.keep[i].Expired(now) {
			continue
		}
		switch {
		case k.Dataset == p.Dataset.Name:
		case k.Dataset == "" && e.keep[i].Dataset == p.Dataset.Name:
			// Its GUID is in no filesystem of the tree.
			out[i] = keepFound{away: true}
			continue
		default:
			continue
		}
		m := members[k.Member]
		switch {
		case m == nil && skipped[k.Member]:
			continue
		case m == nil && k.GUID != 0 && at[k.GUID].Name != "":
			continue
		case m == nil:
			out[i] = keepFound{away: true}
			continue
		case k.Whole:
			out[i] = keepFound{mountpoint: m.Mountpoint}
			continue
		case m.Tree == nil || len(m.Tree.Unreadable) > 0:
			continue
		}
		ms := byMember[k.Member]
		if ms == nil {
			ms = marks{}
			byMember[k.Member] = ms
		}
		ms.add(k.Inode, k.Btime, k.Btime != 0, k.IsDir, i)
		out[i] = keepFound{gone: true, mountpoint: m.Mountpoint}
		if k.Pinned && !k.IsDir && k.Rel != "" {
			pinnedFiles[k.Member] = append(pinnedFiles[k.Member], i)
		}
	}
	for name, ms := range byMember {
		t := members[name].Tree
		found := func(idx int, rel string) {
			if f, ok := out[idx]; ok && f.gone {
				out[idx] = keepFound{rel: rel, mountpoint: f.mountpoint}
			}
		}
		for d := range t.Dirs() {
			if _, ino, btime, known := t.DirIdent(int32(d)); ino != 0 {
				if idx := ms.find(ino, btime, known, true); idx >= 0 {
					found(idx, t.DirPath(int32(d)))
				}
			}
		}
		for i := range t.Len() {
			_, ino, btime, known := t.FileIdent(i)
			if idx := ms.find(ino, btime, known, false); idx >= 0 {
				found(idx, t.Path(i))
			}
		}
		replacedFiles(p, t, ms, pinnedFiles[name], out)
	}
	return out
}

// replacedFiles marks the pinned files of idx (entries of one member,
// whose scanned tree is t and marks ms) that out has gone, but whose
// recorded path holds a regular file now (its first path): their pin
// moves to it. Not to a file another pin already has, and one file
// takes one pin.
func replacedFiles(p *Plan, t *scan.Tree, ms marks, idx []int, out map[int]keepFound) {
	byDir := map[int32][]int{}
	for _, i := range idx {
		if !out[i].gone {
			continue
		}
		dir := path.Dir(p.keep[i].Rel)
		if dir == "." {
			dir = ""
		}
		if d, ok := t.DirIndex(dir); ok {
			byDir[d] = append(byDir[d], i)
		}
	}
	if len(byDir) == 0 {
		return
	}
	for fi := range t.Len() {
		dir, ino, btime, known := t.FileIdent(fi)
		is := byDir[dir]
		if len(is) == 0 {
			continue
		}
		rel := t.Path(fi)
		j := slices.IndexFunc(is, func(i int) bool { return p.keep[i].Rel == rel })
		if j < 0 {
			continue
		}
		i := is[j]
		byDir[dir] = slices.Delete(is, j, j+1)
		if o := ms.find(ino, btime, known, false); o >= 0 && p.keep[o].Pinned {
			continue
		}
		if !known {
			btime = 0
		}
		out[i] = keepFound{rel: rel, mountpoint: out[i].mountpoint, replaced: true, ino: ino, btime: btime}
	}
}

// rebindReplaced points the pins of p.keep whose file found reports
// replaced to the new file, in memory only: the plan pins the new file
// the night the pin moves. A timed entry of the new file yields to the
// pin, as RefreshKeep removes it.
func rebindReplaced(p *Plan, found map[int]keepFound) {
	for i, f := range found {
		if !f.replaced {
			continue
		}
		p.keep[i].Inode, p.keep[i].Btime = f.ino, f.btime
		for j, k := range p.keep {
			if j != i && !k.Pinned && k.same(p.keep[i]) {
				p.keep[j].Until = time.Time{}
			}
		}
	}
}

// RefreshKeep removes the entries of the keep list whose target p's scan
// found gone (logged at INFO: deleting a kept file is normal), moves
// the pin of a replaced file to the new file (INFO, PinReplacedMsg) and
// records for the others their path now and where their files are
// (Env.PruneKeep only). A list that cannot be written is a warning: the
// entries stay as they were.
func (e *Env) RefreshKeep(ctx context.Context, p *Plan) {
	if !e.PruneKeep || len(p.keepFound) == 0 || e.StateDir == "" {
		return
	}
	now := e.Now()
	var places map[uint64]KeepPlace
	placesRead := false
	var gone, replaced []int
	update := map[int]KeepEntry{}
	for _, i := range slices.Sorted(maps.Keys(p.keepFound)) {
		f, orig, k := p.keepFound[i], e.keep[i], p.keep[i]
		if f.away {
			if !placesRead {
				placesRead = true
				var err error
				if places, err = e.placesOf(ctx, p.Pool); err != nil {
					e.Log.Debug("cannot read the filesystems of the keep list", "pool", p.Pool, "err", err)
				}
			}
			if places == nil || inPool(places, orig) {
				continue
			}
			gone = append(gone, i)
			continue
		}
		if f.gone {
			gone = append(gone, i)
			continue
		}
		u := orig
		u.Member = k.Member
		u.Path = k.Path
		if !k.Whole && f.rel != "" {
			u.Rel, u.Path = f.rel, filepath.Join(f.mountpoint, filepath.FromSlash(f.rel))
		}
		if f.replaced {
			u.Inode, u.Btime = f.ino, f.btime
			replaced = append(replaced, i)
		}
		pl := KeepPlaced{}
		if x := p.Selection.KeptPlaced[i]; x != nil {
			pl = *x
		}
		pl.At = now
		u.Placed = &pl
		update[i] = u
	}
	corrupt, err := EditKeep(e.StateDir, now, func(old []KeepEntry) []KeepEntry {
		var out []KeepEntry
		for _, o := range old {
			if slices.ContainsFunc(gone, func(i int) bool { return e.keep[i].same(o) }) {
				continue
			}
			// A timed entry of the new file: the pin moved there replaces it.
			if !o.Pinned && slices.ContainsFunc(replaced, func(i int) bool { return update[i].same(o) }) {
				continue
			}
			for i, u := range update {
				if e.keep[i].same(o) {
					u.Until, u.Pinned = o.Until, o.Pinned
					o = u
					break
				}
			}
			out = append(out, o)
		}
		return out
	})
	if corrupt != nil {
		e.Log.Warn("keep list unreadable: replaced", "err", corrupt)
	}
	if err != nil {
		e.Log.Warn("cannot save the keep list", "err", err)
		return
	}
	for _, i := range gone {
		msg := KeepGoneMsg
		if e.keep[i].Pinned {
			msg = PinGoneMsg
		}
		e.Log.Info(msg, "dataset", p.Dataset.Name, "path", p.keep[i].Path)
	}
	for _, i := range replaced {
		e.Log.Info(PinReplacedMsg, "dataset", p.Dataset.Name, "path", update[i].Path)
	}
}

// inPool reports whether the member of k is a filesystem of places: by
// GUID if k has one, else by name.
func inPool(places map[uint64]KeepPlace, k KeepEntry) bool {
	if k.GUID != 0 {
		_, ok := places[k.GUID]
		return ok
	}
	for _, pl := range places {
		if pl.Name == k.Member {
			return true
		}
	}
	return false
}

// placesOf maps the dataset GUIDs of pool's filesystems to where they
// are.
func (e *Env) placesOf(ctx context.Context, pool string) (map[uint64]KeepPlace, error) {
	if e.keepPlaces != nil {
		return e.keepPlaces(ctx, pool)
	}
	return KeepPlaces(ctx, e.ZFS, pool)
}

// KeepPlaces maps the dataset GUIDs of pool's filesystems to their
// names and mountpoints.
func KeepPlaces(ctx context.Context, c *zfs.Client, pool string) (map[uint64]KeepPlace, error) {
	names, props, err := c.FilesystemProps(ctx, pool, "guid", "mountpoint")
	if err != nil {
		return nil, err
	}
	m := map[uint64]KeepPlace{}
	for _, n := range names {
		if g, err := strconv.ParseUint(props[n]["guid"].Value, 10, 64); err == nil {
			m[g] = KeepPlace{Name: n, Mountpoint: props[n]["mountpoint"].Value}
		}
	}
	return m, nil
}
