package zfs

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Objset is a filesystem, volume or snapshot with the ID zdb prints as
// "objset N" (the objsetid property; measured 2026-12-05, ZFS 2.4.4:
// equal for heads, snapshots and clones, also of locked encrypted
// datasets).
type Objset struct {
	Name      string
	ID        uint64
	CreateTxg uint64
	Creation  time.Time
	// Origin is the snapshot a clone was created from, "" otherwise.
	Origin string
}

// Snapshot reports whether o is a snapshot.
func (o Objset) Snapshot() bool { return strings.Contains(o.Name, "@") }

// Objsets lists every filesystem, volume and snapshot of pool (one zfs
// list; volumes only so their blocks are known to be of no interest).
func (c *Client) Objsets(ctx context.Context, pool string) ([]Objset, error) {
	out, err := c.R.Run(ctx, "zfs", "list", "-H", "-p", "-t", "filesystem,volume,snapshot", "-r",
		"-o", "name,objsetid,createtxg,creation,origin", pool)
	if err != nil {
		return nil, err
	}
	return ParseObjsets(string(out))
}

// ParseObjsets parses `zfs list -H -p -o name,objsetid,createtxg,creation,origin`.
func ParseObjsets(out string) ([]Objset, error) {
	var sets []Objset
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 5 {
			return nil, fmt.Errorf("zfs list objsetid: unexpected line %q", line)
		}
		var n [3]uint64
		for i, s := range f[1:4] {
			v, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("zfs list objsetid: %q of %s: %w", s, f[0], err)
			}
			n[i] = v
		}
		o := Objset{Name: f[0], ID: n[0], CreateTxg: n[1], Creation: time.Unix(int64(n[2]), 0)}
		if f[4] != "" && f[4] != "-" {
			o.Origin = f[4]
		}
		sets = append(sets, o)
	}
	return sets, nil
}

// Link is one objset of a filesystem's chain (chainOf).
type Link struct {
	ID        uint64
	Name      string
	CreateTxg uint64
	// Creation is when a snapshot was taken; a file created later
	// cannot be in it. Zero for the head.
	Creation time.Time
}

// Head reports whether l is the filesystem itself.
func (l Link) Head() bool { return l.Creation.IsZero() }

// level is one dataset of a chain: the filesystem itself (Limit = max)
// or an origin dataset, of which only the snapshots up to the origin
// snapshot (createtxg Limit) belong to the chain.
type level struct {
	ID    uint64 // the dataset's objset ID
	Limit uint64
	Snaps []Link // createtxg descending
}

// chain is the objsets whose blocks make up the files of a filesystem.
type chain []level

// objsetIndex indexes a pool's Objsets by name, with the snapshots of
// every dataset.
type objsetIndex struct {
	byName map[string]Objset
	snaps  map[string][]Objset // dataset → snapshots
}

func newObjsetIndex(sets []Objset) *objsetIndex {
	x := &objsetIndex{byName: map[string]Objset{}, snaps: map[string][]Objset{}}
	for _, o := range sets {
		x.byName[o.Name] = o
		if ds, _, ok := strings.Cut(o.Name, "@"); ok {
			x.snaps[ds] = append(x.snaps[ds], o)
		}
	}
	return x
}

// chainOf returns the chain of filesystem fs. zdb -bbbbb reports every
// block pointer once, under the oldest objset that holds it: the head
// lists only blocks born after its newest snapshot, a snapshot those
// born after the one before it, a clone those born after its origin
// (dmu_traverse.c traverse_pool walks each dataset from
// ds_prev_snap_txg). The chain is therefore the head, its snapshots
// newest first, then the origin snapshot of a clone and the older
// snapshots of the origin dataset, and so on.
func (x *objsetIndex) chainOf(fs string) (chain, error) {
	cur, ok := x.byName[fs]
	if !ok || cur.Snapshot() {
		return nil, fmt.Errorf("filesystem %s not found", fs)
	}
	limit := uint64(math.MaxUint64)
	var c chain
	for {
		lv := level{ID: cur.ID, Limit: limit}
		for _, s := range x.snaps[cur.Name] {
			if s.CreateTxg <= limit {
				lv.Snaps = append(lv.Snaps, Link{ID: s.ID, Name: s.Name, CreateTxg: s.CreateTxg, Creation: s.Creation})
			}
		}
		sortSnaps(lv.Snaps)
		c = append(c, lv)
		if cur.Origin == "" {
			return c, nil
		}
		if len(c) > 1000 {
			return nil, fmt.Errorf("origin chain of %s does not end", fs)
		}
		origin := cur.Origin
		o, ok := x.byName[origin]
		ds, _, _ := strings.Cut(origin, "@")
		if cur, ok = x.byName[ds]; !ok || !o.Snapshot() {
			return nil, fmt.Errorf("origin %s of %s not found", origin, fs)
		}
		limit = o.CreateTxg
	}
}

func sortSnaps(s []Link) {
	slices.SortFunc(s, func(a, b Link) int {
		switch {
		case a.CreateTxg > b.CreateTxg:
			return -1
		case a.CreateTxg < b.CreateTxg:
			return 1
		}
		return 0
	})
}

// links returns the objsets of c in merge order: the head first, then
// every snapshot, newest first.
func (c chain) links(head string) []Link {
	out := []Link{{ID: c[0].ID, Name: head}}
	for _, lv := range c {
		out = append(out, lv.Snaps...)
	}
	return out
}

// ids returns every objset ID of c.
func (c chain) ids() []uint64 {
	out := []uint64{c[0].ID}
	for _, lv := range c {
		for _, s := range lv.Snaps {
			out = append(out, s.ID)
		}
	}
	return out
}

// union merges the chain read after the zdb run into c, read before
// it: a snapshot created or destroyed meanwhile is in one of them, and
// zdb's view (taken at some point between the two lists) may hold its
// blocks. Both lists must agree on the datasets and origins of the
// chain, and an objset ID must have the same createtxg in both (the MOS
// can reuse the object number of a destroyed snapshot; a rename is
// fine); otherwise the chain changed in a way the merge cannot follow.
func (c chain) union(after chain) (chain, error) {
	if len(c) != len(after) {
		return nil, fmt.Errorf("origin changed during the inventory")
	}
	out := make(chain, len(c))
	for i := range c {
		a, b := c[i], after[i]
		if a.ID != b.ID || a.Limit != b.Limit {
			return nil, fmt.Errorf("dataset or origin changed during the inventory")
		}
		lv := level{ID: a.ID, Limit: a.Limit}
		seen := map[uint64]Link{}
		for _, s := range append(slices.Clone(a.Snaps), b.Snaps...) {
			if o, dup := seen[s.ID]; dup {
				if o.CreateTxg != s.CreateTxg {
					return nil, fmt.Errorf("snapshot %s replaced by %s during the inventory", o.Name, s.Name)
				}
				continue
			}
			seen[s.ID] = s
			lv.Snaps = append(lv.Snaps, s)
		}
		sortSnaps(lv.Snaps)
		out[i] = lv
	}
	return out, nil
}
