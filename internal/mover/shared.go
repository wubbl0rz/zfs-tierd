package mover

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/zfs"
)

// Skip reasons of blocks shared with other datasets or snapshots:
// rewriting them frees nothing on the SSD and stores them a second
// time on the HDDs.
const (
	// SkipSharedClone: born at or before the origin snapshot of a clone
	// member, or before a snapshot of the member that has clones. Such a
	// snapshot cannot be destroyed while its clones exist, so the double
	// copy would be permanent. Always applied.
	SkipSharedClone Reason = "shared_with_clone_origin"
	// SkipSharedSnapshot: born at or before the newest snapshot of the
	// member, with rules.snapshot_shared: skip.
	SkipSharedSnapshot Reason = "shared_with_snapshot"
)

// Shared is what the snapshots and clones of one tree member mean for
// its blocks.
type Shared struct {
	// Origin is the snapshot the member was cloned from ("" if none),
	// OriginTxg its createtxg.
	Origin    string
	OriginTxg uint64
	// CloneSnaps are the snapshots of the member that have clones.
	CloneSnaps []zfs.Snapshot
	// CloneTxg: blocks born at or before it are shared with a clone
	// origin or a snapshot with clones (max of OriginTxg and the
	// createtxg of CloneSnaps). 0: none.
	CloneTxg uint64
	// SnapTxg is the createtxg of the newest snapshot if snapshot_shared
	// is skip, else 0.
	SnapTxg uint64
	// Snapshots, Newest, Oldest and UsedBySnapshots describe the
	// member's own snapshots (for the notes).
	Snapshots       int
	Newest, Oldest  zfs.Snapshot
	UsedBySnapshots uint64
	// Mode is rules.snapshot_shared.
	Mode string
	// Received is a snapshot of the member that came with the stream
	// that created it: created (creation) before the member but not in
	// an earlier txg (createtxg) – impossible for a snapshot taken
	// locally; "" if none (ReplicationTarget).
	Received string
}

// why returns the reason a block born in txg birth must not be
// rewritten, "" if it may be.
func (s *Shared) why(birth uint64) Reason {
	switch {
	case s == nil:
		return ""
	case s.CloneTxg > 0 && birth <= s.CloneTxg:
		return SkipSharedClone
	case s.SnapTxg > 0 && birth <= s.SnapTxg:
		return SkipSharedSnapshot
	}
	return ""
}

// cuts are the txgs the inventory must not merge blocks across: the
// clone and snapshot limits, and the newest snapshot (the space guard
// counts the blocks born at or before it).
func (s *Shared) cuts() []uint64 {
	var c []uint64
	if s == nil {
		return nil
	}
	for _, t := range []uint64{s.CloneTxg, s.SnapTxg, s.newestTxg()} {
		if t > 0 && !slices.Contains(c, t) {
			c = append(c, t)
		}
	}
	slices.Sort(c)
	return c
}

// newestTxg is the createtxg of the member's newest snapshot, 0 if it
// has none: blocks born at or before it are in that snapshot and stay
// allocated when they are moved.
func (s *Shared) newestTxg() uint64 {
	if s == nil || s.Snapshots == 0 {
		return 0
	}
	return s.Newest.CreateTxg
}

// SharedOf computes the Shared of every filesystem of t (by name) from
// the snapshots below t's root (zfs.Client.Snapshots) and the createtxg
// of origins outside of them (originTxg; called only for those).
func SharedOf(t *zfs.Tree, snaps []zfs.Snapshot, rules config.Rules, originTxg func(string) (uint64, error)) (map[string]*Shared, error) {
	byName := map[string]zfs.Snapshot{}
	own := map[string][]zfs.Snapshot{}
	for _, s := range snaps {
		byName[s.Name] = s
		own[s.Dataset()] = append(own[s.Dataset()], s)
	}
	out := map[string]*Shared{}
	for _, n := range t.Filesystems {
		sh := &Shared{Mode: rules.SnapshotShared}
		if o := n.Props["origin"].Value; o != "" && o != "-" {
			sh.Origin = o
			if s, ok := byName[o]; ok {
				sh.OriginTxg = s.CreateTxg
			} else {
				txg, err := originTxg(o)
				if err != nil {
					return nil, fmt.Errorf("createtxg of the origin %s of %s: %w", o, n.Name, err)
				}
				sh.OriginTxg = txg
			}
			sh.CloneTxg = sh.OriginTxg
		}
		ctxg, err1 := strconv.ParseUint(n.Props["createtxg"].Value, 10, 64)
		cr, err2 := strconv.ParseInt(n.Props["creation"].Value, 10, 64)
		for _, s := range own[n.Name] {
			if err1 == nil && err2 == nil && sh.Received == "" && s.CreateTxg >= ctxg && s.Creation.Unix() < cr {
				sh.Received = s.Name
			}
			sh.Snapshots++
			if sh.Newest.Name == "" || s.CreateTxg > sh.Newest.CreateTxg {
				sh.Newest = s
			}
			if sh.Oldest.Name == "" || s.CreateTxg < sh.Oldest.CreateTxg {
				sh.Oldest = s
			}
			if len(s.Clones) > 0 {
				sh.CloneSnaps = append(sh.CloneSnaps, s)
				sh.CloneTxg = max(sh.CloneTxg, s.CreateTxg)
			}
		}
		if rules.SnapshotShared == config.SnapshotSkip && sh.Snapshots > 0 {
			sh.SnapTxg = sh.Newest.CreateTxg
		}
		sh.UsedBySnapshots, _ = strconv.ParseUint(n.Props["usedbysnapshots"].Value, 10, 64)
		out[n.Name] = sh
	}
	return out, nil
}

// LoadShared reads the snapshots of t's tree and computes SharedOf.
func LoadShared(ctx context.Context, c *zfs.Client, t *zfs.Tree, rules config.Rules) (map[string]*Shared, error) {
	snaps, err := c.Snapshots(ctx, t.Root)
	if err != nil {
		return nil, fmt.Errorf("cannot list snapshots: %w", err)
	}
	return SharedOf(t, snaps, rules, func(o string) (uint64, error) { return c.CreateTxg(ctx, o) })
}

// Messages of the shared-block notes (check and the nightly log).
const (
	CloneOriginMsg = "tree member is a clone: blocks it still shares with its origin snapshot are never moved " +
		"(they would be stored twice for as long as the clone exists)"
	CloneSnapsMsg = "snapshots of a tree member have clones: blocks shared with them are never moved " +
		"(they would be stored twice for as long as the clones exist)"
	SnapshotsMsg = "snapshots hold space: blocks moved after a snapshot stay on the SSD as well until the last snapshot holding them is destroyed"
	SnapSkipMsg  = "snapshot_shared is skip: blocks born before the newest snapshot of a tree member stay on the SSD"
)

// Note is an informational finding about a tree member, the same in
// check and in the nightly log.
type Note struct {
	Msg   string
	Attrs []any // slog attributes, member first
}

// Text is the note for check's human output.
func (n Note) Text() string {
	var b strings.Builder
	b.WriteString(n.Msg)
	for i := 0; i+1 < len(n.Attrs); i += 2 {
		fmt.Fprintf(&b, "; %v: %v", n.Attrs[i], n.Attrs[i+1])
	}
	return b.String()
}

// Notes returns the notes about member's snapshots and clones.
func (s *Shared) Notes(member string, now time.Time) []Note {
	var out []Note
	if s == nil {
		return nil
	}
	if s.Origin != "" {
		out = append(out, Note{CloneOriginMsg, []any{"member", member, "origin", s.Origin}})
	}
	if len(s.CloneSnaps) > 0 {
		var snaps, clones []string
		for _, c := range s.CloneSnaps {
			snaps = append(snaps, c.Name)
			clones = append(clones, c.Clones...)
		}
		out = append(out, Note{CloneSnapsMsg, []any{"member", member, "snapshots", strings.Join(snaps, ","), "clones", strings.Join(clones, ",")}})
	}
	if s.Snapshots > 0 {
		out = append(out, Note{SnapshotsMsg, []any{"member", member, "snapshots", s.Snapshots,
			"used_by_snapshots", HumanBytes(s.UsedBySnapshots),
			"newest", age(now, s.Newest.Creation), "oldest", age(now, s.Oldest.Creation),
			"snapshot_shared", s.Mode}})
		if s.SnapTxg > 0 {
			out = append(out, Note{SnapSkipMsg, []any{"member", member, "newest", s.Newest.Name}})
		}
	}
	return out
}

// age formats how long ago t was ("3h ago", "12d ago").
func age(now, t time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// logNotes writes the notes of every member of p at info level.
func (e *Env) logNotes(ctx context.Context, p *Plan) {
	for _, m := range p.Members {
		for _, n := range m.Shared.Notes(m.Name, e.Now()) {
			e.Log.Log(ctx, slog.LevelInfo, n.Msg, append([]any{"dataset", p.Dataset.Name}, n.Attrs...)...)
		}
	}
}
