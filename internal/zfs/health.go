package zfs

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// PoolHealth is what `zpool status -j --json-int <pool>` tells about the
// health of a pool.
type PoolHealth struct {
	Name  string
	GUID  uint64
	State string // ONLINE, DEGRADED, SUSPENDED, FAULTED, ...
	// Scan is the running scan: "scrub", "resilver" or "" (none, or a
	// paused scrub, which does no I/O). Measured 2026-12-04, ZFS 2.4.4:
	// scan_stats.state is SCANNING while a scrub or resilver runs and
	// also while a scrub is paused (scrub_pause is then the pause time);
	// FINISHED and CANCELED when done.
	Scan string
	// ScrubPaused: a scrub is paused (not counted as running).
	ScrubPaused bool
	// Removing: a `zpool remove` evacuation runs (removal_stats.state
	// SCANNING); Expanding: a RAIDZ expansion runs
	// (raidz_expand_stats.state SCANNING). Both copy data around: the
	// mover pauses like for a scrub (measured 2026-12-05, ZFS 2.4.4, held
	// with zfs_removal_suspend_progress / raidz_expand_max_reflow_bytes;
	// both say FINISHED when done).
	Removing, Expanding bool
	// Checkpoint: the pool has a checkpoint (checkpoint_stats.state
	// EXISTS): every block the mover frees on the SSD stays allocated
	// until it is discarded, moving only grows the pool.
	Checkpoint bool
	// DataErrors is error_count: the number of entries in the pool's
	// persistent error log (`zpool status -v` lists the files).
	DataErrors uint64
	// Vdevs are the error counters of every vdev (top-level and leaves,
	// all classes) by GUID.
	Vdevs map[uint64]VdevErrors
}

// VdevErrors are the READ/WRITE/CKSUM counters of one vdev.
type VdevErrors struct {
	Name     string `json:"name"`
	Read     uint64 `json:"read"`
	Write    uint64 `json:"write"`
	Checksum uint64 `json:"checksum"`
}

// Total is the sum of the three counters.
func (v VdevErrors) Total() uint64 { return v.Read + v.Write + v.Checksum }

// Errors is the sum of all vdev error counters plus the data errors.
func (h *PoolHealth) Errors() uint64 {
	n := h.DataErrors
	for _, v := range h.Vdevs {
		n += v.Total()
	}
	return n
}

// Reasons of Problem besides "pool <STATE>" and "<scan> running".
const (
	RemovalRunning   = "device removal running"
	ExpansionRunning = "raidz expansion running"
	CheckpointExists = "pool checkpoint exists"
)

// Problem returns a short reason why the mover must leave the pool alone
// right now, "" if it may work on it: the pool is not ONLINE, a scrub or
// resilver, a device removal or a RAIDZ expansion runs, or the pool has
// a checkpoint. Error counters are compared separately (NewErrors).
func (h *PoolHealth) Problem() string {
	switch {
	case h.State != "ONLINE":
		return "pool " + h.State
	case h.Scan != "":
		return h.Scan + " running"
	case h.Removing:
		return RemovalRunning
	case h.Expanding:
		return ExpansionRunning
	case h.Checkpoint:
		return CheckpointExists
	}
	return ""
}

// NewErrors lists the counters of h that are higher than in base, e.g.
// "mirror-0/hdd2.img checksum 0→1280" or "data errors 0→2". base nil
// means no baseline: nothing is new. A vdev missing from base counts
// from zero. A pool with another GUID (recreated under the same name)
// has no baseline either.
func (h *PoolHealth) NewErrors(base *PoolHealth) []string {
	if base == nil || base.GUID != h.GUID {
		return nil
	}
	var out []string
	change := func(was, now uint64) string {
		if was == 0 && base.Vdevs == nil {
			return strconv.FormatUint(now, 10) // ErrorList
		}
		return fmt.Sprintf("%d→%d", was, now)
	}
	if h.DataErrors > base.DataErrors {
		out = append(out, "data errors "+change(base.DataErrors, h.DataErrors))
	}
	guids := make([]uint64, 0, len(h.Vdevs))
	for g := range h.Vdevs {
		guids = append(guids, g)
	}
	sort.Slice(guids, func(i, j int) bool { return h.Vdevs[guids[i]].Name < h.Vdevs[guids[j]].Name })
	for _, g := range guids {
		v, b := h.Vdevs[g], base.Vdevs[g]
		for _, c := range []struct {
			what     string
			now, was uint64
		}{{"read", v.Read, b.Read}, {"write", v.Write, b.Write}, {"checksum", v.Checksum, b.Checksum}} {
			if c.now > c.was {
				out = append(out, fmt.Sprintf("%s %s %s", v.Name, c.what, change(c.was, c.now)))
			}
		}
	}
	return out
}

// zpool status -j --json-int, the health fields.
type healthJSON struct {
	Pools map[string]struct {
		Name      string `json:"name"`
		State     string `json:"state"`
		GUID      uint64 `json:"pool_guid"`
		ScanStats *struct {
			Function   string `json:"function"`
			State      string `json:"state"`
			ScrubPause uint64 `json:"scrub_pause"`
		} `json:"scan_stats"`
		RemovalStats *struct {
			State string `json:"state"`
		} `json:"removal_stats"`
		ExpandStats *struct {
			State string `json:"state"`
		} `json:"raidz_expand_stats"`
		CheckpointStats *struct {
			State string `json:"state"`
		} `json:"checkpoint_stats"`
		ErrorCount uint64                    `json:"error_count"`
		Vdevs      map[string]healthVdevJSON `json:"vdevs"`
		Special    map[string]healthVdevJSON `json:"special"`
		Dedup      map[string]healthVdevJSON `json:"dedup"`
		Logs       map[string]healthVdevJSON `json:"logs"`
	} `json:"pools"`
}

type healthVdevJSON struct {
	Name     string                    `json:"name"`
	GUID     uint64                    `json:"guid"`
	Read     uint64                    `json:"read_errors"`
	Write    uint64                    `json:"write_errors"`
	Checksum uint64                    `json:"checksum_errors"`
	Vdevs    map[string]healthVdevJSON `json:"vdevs"`
}

// ParsePoolHealth reads the health of pool from `zpool status -j
// --json-int <pool>`.
func ParsePoolHealth(data []byte, pool string) (*PoolHealth, error) {
	var st healthJSON
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("zpool status -j: %w", err)
	}
	p, ok := st.Pools[pool]
	if !ok {
		return nil, fmt.Errorf("zpool status -j: pool %q missing", pool)
	}
	if p.State == "" {
		return nil, fmt.Errorf("zpool status -j: pool %q without state", pool)
	}
	h := &PoolHealth{Name: pool, GUID: p.GUID, State: p.State, DataErrors: p.ErrorCount, Vdevs: map[uint64]VdevErrors{}}
	if s := p.ScanStats; s != nil && s.State == "SCANNING" {
		switch {
		case s.Function == "SCRUB" && s.ScrubPause != 0:
			h.ScrubPaused = true
		default:
			h.Scan = strings.ToLower(s.Function) // scrub, resilver
		}
	}
	h.Removing = p.RemovalStats != nil && p.RemovalStats.State == "SCANNING"
	h.Expanding = p.ExpandStats != nil && p.ExpandStats.State == "SCANNING"
	// DISCARDING: zpool checkpoint -d is freeing it; nothing to wait for.
	h.Checkpoint = p.CheckpointStats != nil && p.CheckpointStats.State == "EXISTS"
	var walk func(parent string, m map[string]healthVdevJSON)
	walk = func(parent string, m map[string]healthVdevJSON) {
		for _, v := range m {
			name := shortVdev(v.Name)
			if parent != "" {
				name = parent + "/" + name
			}
			if v.GUID != 0 {
				h.Vdevs[v.GUID] = VdevErrors{Name: name, Read: v.Read, Write: v.Write, Checksum: v.Checksum}
			}
			walk(name, v.Vdevs)
		}
	}
	// The root vdev carries the pool name; its children are the data
	// vdevs.
	for _, root := range p.Vdevs {
		if root.GUID != 0 {
			h.Vdevs[root.GUID] = VdevErrors{Name: pool, Read: root.Read, Write: root.Write, Checksum: root.Checksum}
		}
		walk("", root.Vdevs)
	}
	walk("", p.Special)
	walk("", p.Dedup)
	walk("", p.Logs)
	return h, nil
}

// shortVdev drops the directory of a file or device path.
func shortVdev(name string) string {
	if i := strings.LastIndexByte(name, '/'); i >= 0 && i < len(name)-1 {
		return name[i+1:]
	}
	return name
}

// PoolHealth runs `zpool status -j --json-int <pool>`.
func (c *Client) PoolHealth(ctx context.Context, pool string) (*PoolHealth, error) {
	js, err := c.R.Run(ctx, "zpool", "status", "-j", "--json-int", pool)
	if err != nil {
		return nil, err
	}
	return ParsePoolHealth(js, pool)
}

// HealthCounters is the persistent form of the error counters of a
// pool (the baseline for NewErrors).
type HealthCounters struct {
	GUID       string                `json:"guid"`
	DataErrors uint64                `json:"data_errors"`
	Vdevs      map[string]VdevErrors `json:"vdevs"` // by GUID
}

// Counters returns the counters of h for the state file.
func (h *PoolHealth) Counters() HealthCounters {
	c := HealthCounters{GUID: strconv.FormatUint(h.GUID, 10), DataErrors: h.DataErrors, Vdevs: map[string]VdevErrors{}}
	for g, v := range h.Vdevs {
		c.Vdevs[strconv.FormatUint(g, 10)] = v
	}
	return c
}

// Baseline turns stored counters back into a PoolHealth for NewErrors.
func (c HealthCounters) Baseline() *PoolHealth {
	g, _ := strconv.ParseUint(c.GUID, 10, 64)
	h := &PoolHealth{GUID: g, DataErrors: c.DataErrors, Vdevs: map[uint64]VdevErrors{}}
	for k, v := range c.Vdevs {
		if n, err := strconv.ParseUint(k, 10, 64); err == nil {
			h.Vdevs[n] = v
		}
	}
	return h
}

// ErrorList lists the counters of h above zero, e.g. "mirror-0/hdd2.img
// checksum 1280", "data errors 2".
func (h *PoolHealth) ErrorList() []string {
	return h.NewErrors(&PoolHealth{GUID: h.GUID})
}

// NotImported is the state UnreachablePools reports for a configured pool
// that is not imported.
const NotImported = "not imported"

// UnreachablePool is a pool whose open windows recover cannot see.
type UnreachablePool struct {
	Pool  string
	State string // SUSPENDED, FAULTED, UNAVAIL ... or NotImported
}

// UnreachablePools returns, sorted by name, the pools of pools (nil: all
// imported pools) whose datasets `zfs get` cannot list: not imported, or in
// a state other than ONLINE and DEGRADED. `zfs get` without a dataset
// silently leaves a SUSPENDED pool out (exit 0; measured 2026-12-05, ZFS
// 2.4.4; with a dataset name it fails with "pool I/O is currently
// suspended"), so recover would report "no open windows" for it. One `zpool
// status -j --json-int` call, which answers at once also for a suspended
// pool.
func (c *Client) UnreachablePools(ctx context.Context, pools map[string]bool) ([]UnreachablePool, error) {
	js, err := c.R.Run(ctx, "zpool", "status", "-j", "--json-int")
	if err != nil {
		return nil, err
	}
	return ParseUnreachable(js, pools)
}

// ParseUnreachable is UnreachablePools on the output of `zpool status -j
// --json-int` (all pools).
func ParseUnreachable(data []byte, pools map[string]bool) ([]UnreachablePool, error) {
	var st healthJSON
	if t := strings.TrimSpace(string(data)); t == "" || t == "no pools available" {
		data = []byte("{}")
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("zpool status -j: %w", err)
	}
	var out []UnreachablePool
	for name, p := range st.Pools {
		if pools != nil && !pools[name] {
			continue
		}
		switch p.State {
		case "ONLINE", "DEGRADED":
		case "":
			return nil, fmt.Errorf("zpool status -j: pool %q without state", name)
		default:
			out = append(out, UnreachablePool{Pool: name, State: p.State})
		}
	}
	for name := range pools {
		if _, ok := st.Pools[name]; !ok {
			out = append(out, UnreachablePool{Pool: name, State: NotImported})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Pool < out[j].Pool })
	return out, nil
}

// Msg is the warning recover logs for the pool.
func (u UnreachablePool) Msg() string {
	what := "is " + u.State
	if u.State == NotImported {
		what = "is not imported"
	}
	return fmt.Sprintf("pool %s %s: can't check it for open windows; recover runs again after the pool is back", u.Pool, what)
}
