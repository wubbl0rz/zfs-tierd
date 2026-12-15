package zfs

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/shell"
)

// PropPending marks a tree member that was away (not mounted, key not
// loaded) when a night's correction run finished: it flipped with the
// windows, and what was written into it then is corrected once it is
// back.
const PropPending = "zfs-tierd:pending"

// Pending is the value of PropPending: the pool it was set on and the
// night it covers (the night start txg and wall clock). A marker covers
// every night from its start on.
type Pending struct {
	GUID  uint64
	Txg   uint64
	Start time.Time // whole seconds
}

// NewPending is the marker of a night; the start is rounded down, so the
// ctime filter never misses a file of the night.
func NewPending(guid, txg uint64, start time.Time) Pending {
	return Pending{GUID: guid, Txg: txg, Start: time.Unix(start.Unix(), 0)}
}

func (p Pending) String() string {
	return strconv.FormatUint(p.GUID, 10) + "," + strconv.FormatUint(p.Txg, 10) + "," + strconv.FormatInt(p.Start.Unix(), 10)
}

// ParsePending parses "<pool guid>,<txg>,<unix seconds>" strictly:
// decimals without sign or leading zeros, nothing else. Anyone allowed to
// set user properties can write it.
func ParsePending(s string) (Pending, error) {
	f := strings.Split(s, ",")
	if len(f) != 3 {
		return Pending{}, fmt.Errorf("invalid correction marker %q", s)
	}
	var n [3]uint64
	for i, v := range f {
		if v == "" || len(v) > 20 || (len(v) > 1 && v[0] == '0') || strings.Trim(v, "0123456789") != "" {
			return Pending{}, fmt.Errorf("invalid correction marker %q", s)
		}
		var err error
		if n[i], err = strconv.ParseUint(v, 10, 64); err != nil {
			return Pending{}, fmt.Errorf("invalid correction marker %q: %w", s, err)
		}
	}
	if n[0] == 0 || n[1] == 0 || n[2] == 0 || n[2] > 1<<40 {
		return Pending{}, fmt.Errorf("invalid correction marker %q: value out of range", s)
	}
	return Pending{GUID: n[0], Txg: n[1], Start: time.Unix(int64(n[2]), 0)}, nil
}

// Covers reports whether p (same pool, not later) already covers o.
func (p Pending) Covers(o Pending) bool {
	return p.GUID == o.GUID && p.Txg <= o.Txg && !p.Start.After(o.Start)
}

// Merge returns a marker covering p and o (same pool): the older start
// and txg.
func (p Pending) Merge(o Pending) Pending {
	if o.Txg < p.Txg {
		p.Txg = o.Txg
	}
	if o.Start.Before(p.Start) {
		p.Start = o.Start
	}
	return p
}

// Marked is a filesystem with a pending marker of its own (source local
// or received; children only inherit it).
type Marked struct {
	Dataset string
	Raw     string
	Source  string // "local" or "received"
	// Err: the value could not be read (Raw is empty).
	Err error
}

// MarkersCmd lists the filesystems of a pool (appended) with a marker
// of their own: children only inherit it. Only names and sources: a
// value may hold anything, even bytes zfs get -j cannot print.
const MarkersCmd = "zfs get -H -p -o name,source -r -s local,received -t filesystem " + PropPending + " "

// Markers lists the filesystems of pool with a pending marker of their
// own, each value read on its own (GetProp): whatever one marker holds
// cannot hide the others. A filesystem gone since the listing is left
// out.
func (c *Client) Markers(ctx context.Context, pool string) ([]Marked, error) {
	out, err := c.R.Run(ctx, "zfs", strings.Fields(MarkersCmd + pool)[1:]...)
	if err != nil {
		return nil, err
	}
	var res []Marked
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		name, src, ok := strings.Cut(line, "\t")
		if !ok || PoolOf(name) != pool || (src != "local" && src != "received") {
			return nil, fmt.Errorf("zfs get %s: unexpected line %q", PropPending, line)
		}
		v, vsrc, err := c.GetProp(ctx, name, PropPending)
		switch {
		case IsNotExist(err):
			continue
		case err != nil:
			res = append(res, Marked{Dataset: name, Source: src, Err: err})
		case vsrc == "local" || vsrc == "received":
			res = append(res, Marked{Dataset: name, Raw: v, Source: vsrc})
		}
	}
	return res, nil
}

// GUIDsCmd lists the dataset GUIDs of the filesystems of a pool
// (appended).
const GUIDsCmd = "zfs get -H -p -o name,value -r -t filesystem guid "

// DatasetGUIDs maps the dataset GUIDs of pool's filesystems to their
// names.
func (c *Client) DatasetGUIDs(ctx context.Context, pool string) (map[uint64]string, error) {
	out, err := c.R.Run(ctx, "zfs", strings.Fields(GUIDsCmd + pool)[1:]...)
	if err != nil {
		return nil, err
	}
	return parseGUIDs(out)
}

// GUIDs returns the dataset GUIDs of datasets, by name.
func (c *Client) GUIDs(ctx context.Context, datasets []string) (map[string]uint64, error) {
	out, err := c.R.Run(ctx, "zfs", append([]string{"get", "-H", "-p", "-o", "name,value", "guid"}, datasets...)...)
	if err != nil {
		return nil, err
	}
	m, err := parseGUIDs(out)
	if err != nil {
		return nil, err
	}
	res := map[string]uint64{}
	for g, n := range m {
		res[n] = g
	}
	for _, d := range datasets {
		if res[d] == 0 {
			return nil, fmt.Errorf("zfs get guid: no GUID for %s", d)
		}
	}
	return res, nil
}

// parseGUIDs reads "<name>\t<guid>" lines.
func parseGUIDs(out []byte) (map[uint64]string, error) {
	m := map[uint64]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		name, v, _ := strings.Cut(line, "\t")
		g, err := strconv.ParseUint(v, 10, 64)
		if err != nil || g == 0 || name == "" {
			return nil, fmt.Errorf("zfs get guid: unexpected line %q", line)
		}
		m[g] = name
	}
	return m, nil
}

// ShortValue is a property value for a log line: at most 64 bytes,
// quoted, with the full length if it was cut.
func ShortValue(s string) string {
	if len(s) <= 64 {
		return strconv.Quote(s)
	}
	return strconv.Quote(s[:64]) + fmt.Sprintf("... (%d bytes)", len(s))
}

// SetPending sets marker p on datasets in one `zfs set`.
func (c *Client) SetPending(ctx context.Context, p Pending, datasets []string) error {
	if len(datasets) == 0 {
		return nil
	}
	_, err := c.R.Run(ctx, "zfs", append([]string{"set", PropPending + "=" + p.String()}, datasets...)...)
	return err
}

// ClearPending removes the markers of datasets in one `zfs inherit`
// (also hides a received one).
func (c *Client) ClearPending(ctx context.Context, datasets []string) error {
	if len(datasets) == 0 {
		return nil
	}
	_, err := c.R.Run(ctx, "zfs", append([]string{"inherit", PropPending}, datasets...)...)
	return err
}

// PendingFix removes the marker of dataset.
func PendingFix(dataset string) string {
	return "zfs inherit " + PropPending + " " + shell.Quote(dataset)
}
