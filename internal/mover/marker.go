package mover

import (
	"context"
	"log/slog"
	"strings"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/zfs"
)

// MarkerKind says what the runs do with a pending marker. The record in
// the state directory (night.Away) is what counts; the zfs-tierd:pending
// property is only the visible hint, which anyone allowed to set user
// properties can write.
type MarkerKind int

const (
	// MarkerPending: recorded, a member of an enabled configured tree;
	// corrected once the member is back, then record and property go.
	MarkerPending MarkerKind = iota
	// MarkerForeign: a property without a record, received (zfs send
	// -p/-R) or of another pool (other GUID): its txg means nothing
	// here. The runs remove it inside the configured trees.
	MarkerForeign
	// MarkerInvalid: a property without a record that is no marker
	// value (or cannot be read); left alone.
	MarkerInvalid
	// MarkerUnrecorded: a valid property of this pool without a record:
	// zfs-tierd did not write it, so it is not trusted; left alone.
	MarkerUnrecorded
	// MarkerOrphan: recorded, but the filesystem is outside every
	// enabled configured tree; nothing corrects it. The record goes
	// when its property is removed.
	MarkerOrphan
	// MarkerGone: recorded, but no filesystem of the pool has its GUID
	// (destroyed, or the pool was recreated); the record goes.
	MarkerGone
)

// MarkerState is a pending marker (record, property or both) and what it
// means now.
type MarkerState struct {
	// Dataset is the filesystem now (MarkerGone: its name when it was
	// recorded).
	Dataset string
	// Prop is the property, nil if there is none.
	Prop *zfs.Marked
	// Away is the record, nil if there is none.
	Away *night.Away
	Kind MarkerKind
	// Tree is the enabled configured dataset whose tree holds Dataset
	// ("" if none).
	Tree string
	// Value is the night the marker covers (record; property for
	// MarkerUnrecorded).
	Value zfs.Pending
	// Back: the member is mounted and usable now (MarkerPending).
	Back bool
	// Reguid: the record names another pool GUID than the pool has now
	// (zpool reguid), the dataset GUID matched.
	Reguid bool
}

// Messages about pending markers (check, dry-run and the runs).
const (
	MarkerPendingMsg    = "tree member was away during a night: its files written during the windows are corrected when it is back"
	MarkerForeignMsg    = "pending correction marker of another pool (received with zfs send, or copied): the runs remove it"
	MarkerForeignOutMsg = "pending correction marker of another pool on a filesystem outside every configured tree: left alone"
	MarkerInvalidMsg    = "invalid pending correction marker: zfs-tierd leaves it alone"
	MarkerUnrecordedMsg = "pending correction marker that zfs-tierd did not record (set by hand or by someone allowed to set user properties): " +
		"not trusted, nothing is corrected"
	MarkerOrphanMsg   = "pending correction marker on a filesystem outside every configured tree: nothing corrects it; removing the property drops it"
	MarkerDroppedMsg  = "pending correction record dropped: the filesystem is outside every configured tree and its marker property was removed"
	MarkerGoneMsg     = "pending correction record of a filesystem that no longer exists (destroyed, or the pool was recreated): dropped"
	MarkerPropGoneMsg = "pending correction marker property removed, but the state directory records the member: it is still corrected"
	MarkerReguidMsg   = "pool GUID changed since a tree member was marked (zpool reguid?): the dataset GUID matches, the member is still corrected"
	MarkerDoneMsg     = "files a tree member got during the windows while it was away are corrected, marker removed"
)

// PoolMarkers lists the pending markers of pool: the properties (one
// value read at a time, so one odd value cannot hide the others) and the
// records recs (all of the state directory) that belong to the pool,
// found by dataset GUID. The trees of the enabled configured datasets
// involved are read; mountinfo (the mount table, "" none) tells where
// mountpoint=legacy members are mounted.
func PoolMarkers(ctx context.Context, c *zfs.Client, datasets []config.Dataset, mountinfo, pool string, recs []night.Away) ([]MarkerState, error) {
	ms, err := c.Markers(ctx, pool)
	if err != nil {
		return nil, err
	}
	var guids map[uint64]string
	if len(recs) > 0 {
		if guids, err = c.DatasetGUIDs(ctx, pool); err != nil {
			return nil, err
		}
	}
	var mine []night.Away
	for _, r := range recs {
		if guids[r.GUID] != "" || r.Pool == pool {
			mine = append(mine, r)
		}
	}
	if len(ms) == 0 && len(mine) == 0 {
		return nil, nil
	}
	guid, err := c.PoolGUID(ctx, pool)
	if err != nil {
		return nil, err
	}
	return ClassifyMarkers(ctx, c, datasets, mountinfo, guid, ms, mine, guids)
}

// ClassifyMarkers sorts the properties ms and records recs of a pool
// (GUID guid; guids maps its dataset GUIDs to names) by what the runs do
// with them.
func ClassifyMarkers(ctx context.Context, c *zfs.Client, datasets []config.Dataset, mountinfo string, guid uint64,
	ms []zfs.Marked, recs []night.Away, guids map[uint64]string) ([]MarkerState, error) {
	type node struct {
		tree string
		back bool
	}
	members := map[string]node{}
	read := map[string]bool{}
	names := make([]string, 0, len(ms)+len(recs))
	for _, m := range ms {
		names = append(names, m.Dataset)
	}
	for _, r := range recs {
		if n := guids[r.GUID]; n != "" {
			names = append(names, n)
		}
	}
	for _, name := range names {
		for _, d := range datasets {
			if !d.IsEnabled() || read[d.Name] || (name != d.Name && !strings.HasPrefix(name, d.Name+"/")) {
				continue
			}
			read[d.Name] = true
			t, err := c.DatasetTree(ctx, d.Name)
			if err != nil {
				return nil, err
			}
			if err := ResolveLegacy(mountinfo, t); err != nil {
				return nil, err
			}
			for _, n := range t.Filesystems {
				members[n.Name] = node{tree: d.Name, back: MemberSkip(n, nil) == nil}
			}
		}
	}
	props := map[string]*zfs.Marked{}
	for i := range ms {
		props[ms[i].Dataset] = &ms[i]
	}
	var out []MarkerState
	for i := range recs {
		r := &recs[i]
		name := guids[r.GUID]
		if name == "" {
			out = append(out, MarkerState{Dataset: r.Dataset, Away: r, Kind: MarkerGone})
			continue
		}
		s := MarkerState{Dataset: name, Away: r, Prop: props[name], Value: zfs.NewPending(r.PoolGUID, r.Txg, r.Started),
			Reguid: r.PoolGUID != guid}
		delete(props, name)
		if n, ok := members[name]; ok {
			s.Kind, s.Tree, s.Back = MarkerPending, n.tree, n.back
		} else {
			s.Kind = MarkerOrphan
		}
		out = append(out, s)
	}
	for i := range ms {
		m := &ms[i]
		if props[m.Dataset] == nil {
			continue // recorded
		}
		s := MarkerState{Dataset: m.Dataset, Prop: m, Tree: members[m.Dataset].tree}
		v, err := zfs.ParsePending(m.Raw)
		switch {
		case m.Source != "local":
			s.Kind = MarkerForeign
		case m.Err != nil || err != nil:
			s.Kind = MarkerInvalid
		case v.GUID != guid:
			s.Kind = MarkerForeign
		default:
			s.Kind, s.Value = MarkerUnrecorded, v
		}
		out = append(out, s)
	}
	return out, nil
}

// Reports returns the log lines about s for check and dry-run (and the
// runs, for markers they do not correct now).
func (s MarkerState) Reports() []PatternMsg {
	var out []PatternMsg
	switch s.Kind {
	case MarkerPending:
		out = append(out, PatternMsg{Level: slog.LevelInfo, Msg: MarkerPendingMsg,
			Attrs: []any{"dataset", s.Tree, "member", s.Dataset, "since", s.Value.Start.Local().Format(logx.Second), "back", s.Back}})
		if s.Prop == nil {
			out = append(out, PatternMsg{Level: slog.LevelInfo, Msg: MarkerPropGoneMsg, Attrs: []any{"dataset", s.Tree, "member", s.Dataset}})
		}
	case MarkerForeign:
		attrs := []any{"dataset", s.Dataset, "marker", zfs.ShortValue(s.Prop.Raw), "source", s.Prop.Source}
		if s.Tree == "" {
			return []PatternMsg{{Level: slog.LevelInfo, Msg: MarkerForeignOutMsg, Attrs: attrs, Fix: zfs.PendingFix(s.Dataset)}}
		}
		return []PatternMsg{{Level: slog.LevelInfo, Msg: MarkerForeignMsg, Attrs: attrs}}
	case MarkerInvalid:
		attrs := []any{"dataset", s.Dataset, "marker", zfs.ShortValue(s.Prop.Raw)}
		if s.Prop.Err != nil {
			attrs = append(attrs, "err", s.Prop.Err)
		}
		return []PatternMsg{{Level: slog.LevelWarn, Msg: MarkerInvalidMsg, Attrs: attrs, Fix: zfs.PendingFix(s.Dataset)}}
	case MarkerUnrecorded:
		return []PatternMsg{{Level: slog.LevelWarn, Msg: MarkerUnrecordedMsg,
			Attrs: []any{"dataset", s.Dataset, "marker", zfs.ShortValue(s.Prop.Raw)}, Fix: zfs.PendingFix(s.Dataset)}}
	case MarkerOrphan:
		if s.Prop == nil {
			return []PatternMsg{{Level: slog.LevelInfo, Msg: MarkerDroppedMsg, Attrs: []any{"dataset", s.Dataset}}}
		}
		out = append(out, PatternMsg{Level: slog.LevelInfo, Msg: MarkerOrphanMsg,
			Attrs: []any{"dataset", s.Dataset, "since", s.Value.Start.Local().Format(logx.Second)}, Fix: zfs.PendingFix(s.Dataset)})
	case MarkerGone:
		return []PatternMsg{{Level: slog.LevelInfo, Msg: MarkerGoneMsg, Attrs: []any{"dataset", s.Dataset, "pool", s.Away.Pool}}}
	}
	if s.Reguid {
		out = append(out, PatternMsg{Level: slog.LevelWarn, Msg: MarkerReguidMsg,
			Attrs: []any{"member", s.Dataset, "recorded_pool_guid", s.Away.PoolGUID}})
	}
	return out
}

// Drop reports whether the runs drop the record of s.
func (s MarkerState) Drop() bool {
	return s.Kind == MarkerGone || s.Kind == MarkerOrphan && s.Prop == nil
}

// AwayUnreadableMsg: the record of the away members cannot be parsed.
const AwayUnreadableMsg = "pending correction record unreadable: members away during earlier nights are not corrected; the next run removes it"

// MarkerKeptMsg: a recorded member that is back was left out of its
// marker correction by the plan; the record stays.
const MarkerKeptMsg = "pending marker correction of a tree member waits: the member is skipped"
