package mover

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strconv"

	"zfs-tierd/internal/zfs"
)

// A run that holds the mover lock tidies the keep list after each plan
// (Env.PruneKeep): an entry whose file or directory its scan no longer
// finds (inode and creation time) is removed, so is one whose
// filesystem is gone from the pool; the others get the path they have
// now and where their files are (KeepEntry.Placed, shown by
// zfs-tierd pins).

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
	}
	return out
}

// RefreshKeep removes the entries of the keep list whose target p's scan
// found gone (logged at INFO: deleting a kept file is normal) and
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
	var gone []int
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
