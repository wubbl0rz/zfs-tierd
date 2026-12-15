package zfs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// TopVdev is a top-level vdev of a pool.
type TopVdev struct {
	ID    uint64 // index used in block pointers (DVA vdev field)
	GUID  uint64
	Name  string
	Type  string // mirror, file, disk, raidz, ...
	State string
	Class string // normal, special, dedup, log, ...
	Alloc uint64 // bytes allocated (raw: with raidz parity and padding)
	Size  uint64 // raw size (with raidz parity)
	// DefSize is the size deflated to what data can use (def_space:
	// without raidz parity; Size for mirrors and single disks; 0 if not
	// reported).
	DefSize uint64
	Ashift  uint64 // from the vdev config (TopVdevs only), 0 if unknown
	// Width is the number of children of a mirror or raidz vdev (0 for a
	// single disk or file).
	Width int
	// Leaves are the paths of the leaf vdevs (disks, partitions, files)
	// below it, or its own path for a single disk.
	Leaves []string
	// Bias is the allocation class a removed (indirect) vdev belonged to:
	// "special", "normal" (or "dedup", "log"), "" if unknown. zpool
	// remove copies the data into the same class (measured 2026-12-05),
	// so the blocks that still name it are there.
	Bias string
}

// zpool status -j --json-int, only the fields we use.
type statusJSON struct {
	Pools map[string]struct {
		PoolGUID uint64              `json:"pool_guid"`
		Vdevs    map[string]rootJSON `json:"vdevs"`
		Special  map[string]vdevJSON `json:"special"`
		Dedup    map[string]vdevJSON `json:"dedup"`
		Logs     map[string]vdevJSON `json:"logs"`
	} `json:"pools"`
}

type rootJSON struct {
	Vdevs map[string]vdevJSON `json:"vdevs"`
}

type vdevJSON struct {
	Name       string `json:"name"`
	VdevType   string `json:"vdev_type"`
	GUID       uint64 `json:"guid"`
	Class      string `json:"class"`
	State      string `json:"state"`
	AllocSpace uint64 `json:"alloc_space"`
	TotalSpace uint64 `json:"total_space"`
	DefSpace   uint64 `json:"def_space"`
	Path       string `json:"path"`
	// Vdevs are the children (of a mirror, raidz, replacing, spare).
	Vdevs map[string]vdevJSON `json:"vdevs"`
}

// leaves returns the paths of the leaf vdevs of v (its own path for a
// leaf), sorted.
func (v vdevJSON) leaves() []string {
	if len(v.Vdevs) == 0 {
		if v.Path == "" {
			return nil
		}
		return []string{v.Path}
	}
	var out []string
	for _, c := range v.Vdevs {
		out = append(out, c.leaves()...)
	}
	slices.Sort(out)
	return out
}

// leafGUIDs adds the vdev GUIDs of the leaves of v to m, by path.
func (v vdevJSON) leafGUIDs(m map[string]uint64) {
	if len(v.Vdevs) == 0 {
		if v.Path != "" {
			m[v.Path] = v.GUID
		}
		return
	}
	for _, c := range v.Vdevs {
		c.leafGUIDs(m)
	}
}

// ParseStatusJSON returns the top-level vdevs of pool from
// `zpool status -j --json-int <pool>`. IDs are not part of that output
// and are left zero; see ParseVdevConf.
func ParseStatusJSON(data []byte, pool string) ([]TopVdev, error) {
	var st statusJSON
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("zpool status -j: %w", err)
	}
	p, ok := st.Pools[pool]
	if !ok {
		return nil, fmt.Errorf("zpool status -j: pool %q missing", pool)
	}
	root, ok := p.Vdevs[pool]
	if !ok {
		return nil, fmt.Errorf("zpool status -j: root vdev of %q missing", pool)
	}
	var vs []TopVdev
	add := func(m map[string]vdevJSON, wantClass string) error {
		for _, v := range m {
			if v.GUID == 0 {
				return fmt.Errorf("zpool status -j: vdev %q without guid", v.Name)
			}
			if wantClass != "" && v.Class != wantClass {
				return fmt.Errorf("zpool status -j: vdev %q has class %q, expected %q", v.Name, v.Class, wantClass)
			}
			vs = append(vs, TopVdev{GUID: v.GUID, Name: v.Name, Type: v.VdevType, State: v.State,
				Class: v.Class, Alloc: v.AllocSpace, Size: v.TotalSpace, DefSize: v.DefSpace,
				Width: len(v.Vdevs), Leaves: v.leaves()})
		}
		return nil
	}
	if err := add(root.Vdevs, ""); err != nil {
		return nil, err
	}
	if err := add(p.Special, "special"); err != nil {
		return nil, err
	}
	if err := add(p.Dedup, "dedup"); err != nil {
		return nil, err
	}
	return vs, nil
}

// VdevConf is what zdb -C tells about a top-level vdev beyond
// `zpool status -j`.
type VdevConf struct {
	ID     uint64
	Ashift uint64 // 0 if not listed
	// Type is the vdev type ("indirect" for a removed vdev, whose blocks
	// were remapped elsewhere).
	Type string
	// TopZap is the MOS object of the vdev's top-level ZAP
	// (com.delphix:vdev_zap_top), 0 if not listed.
	TopZap uint64
}

// ParseVdevConf maps GUID to ID and ashift for the top-level vdevs in
// `zdb -C` (children of vdev_tree, read relative to its indentation). zdb -C does
// not mark special vdevs, hence the match via GUID with `zpool status -j`.
func ParseVdevConf(out []byte) (map[uint64]VdevConf, error) {
	ids := map[uint64]VdevConf{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	treeIndent := -1
	childIndent := -1
	var curID, curGUID, curAshift, curZap uint64
	var curType string
	var haveID, haveGUID, inChild bool
	flush := func() error {
		if !inChild {
			return nil
		}
		if !haveID || !haveGUID {
			return fmt.Errorf("zdb -C: top-level vdev without id or guid")
		}
		ids[curGUID] = VdevConf{ID: curID, Ashift: curAshift, Type: curType, TopZap: curZap}
		haveID, haveGUID, curAshift, curType, curZap = false, false, 0, "", 0
		return nil
	}
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmed)
		if trimmed == "" {
			continue
		}
		if treeIndent < 0 {
			if trimmed == "vdev_tree:" {
				treeIndent = indent
			}
			continue
		}
		if indent <= treeIndent {
			break // end of vdev_tree
		}
		if strings.HasPrefix(trimmed, "children[") && strings.HasSuffix(trimmed, "]:") {
			if childIndent < 0 {
				childIndent = indent
			}
			if indent == childIndent {
				if err := flush(); err != nil {
					return nil, err
				}
				inChild = true
				continue
			}
		}
		if childIndent < 0 || indent != childIndent+4 {
			continue
		}
		key, val, ok := strings.Cut(trimmed, ": ")
		if !ok {
			continue
		}
		switch key {
		case "id":
			v, err := strconv.ParseUint(val, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("zdb -C: bad id %q", val)
			}
			curID, haveID = v, true
		case "guid":
			v, err := strconv.ParseUint(val, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("zdb -C: bad guid %q", val)
			}
			curGUID, haveGUID = v, true
		case "type":
			curType = strings.Trim(val, "'")
		case "com.delphix:vdev_zap_top":
			if v, err := strconv.ParseUint(val, 10, 64); err == nil {
				curZap = v
			}
		case "ashift":
			v, err := strconv.ParseUint(val, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("zdb -C: bad ashift %q", val)
			}
			curAshift = v
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("zdb -C: no top-level vdevs found")
	}
	return ids, nil
}

// TopVdevs returns the pool's top-level vdevs with their IDs.
func (c *Client) TopVdevs(ctx context.Context, pool string) ([]TopVdev, error) {
	var vs []TopVdev
	err := c.zdbOpen(ctx, pool, func(z zdbPool, js []byte) (bool, error) {
		var err error
		vs, err = c.topVdevs(ctx, pool, z, js)
		return false, err
	})
	return vs, err
}

// topVdevs is TopVdevs with zdb opening the pool as z; js is the zpool
// status z was taken from.
func (c *Client) topVdevs(ctx context.Context, pool string, z zdbPool, js []byte) ([]TopVdev, error) {
	vs, err := ParseStatusJSON(js, pool)
	if err != nil {
		return nil, err
	}
	out, err := c.R.Run(ctx, "zdb", z.args([]string{"-C"})...)
	if err != nil {
		return nil, err
	}
	if g := confPoolGUID(out); g != z.GUID {
		return nil, fmt.Errorf("zdb -C: pool_guid %d, the pool has %d", g, z.GUID)
	}
	confs, err := ParseVdevConf(out)
	if err != nil {
		return nil, err
	}
	vs, err = mergeVdevConf(vs, confs)
	if err != nil {
		return nil, err
	}
	for i := range vs {
		if vs[i].Class != IndirectClass {
			continue
		}
		// The class of a removed vdev is kept in its top-level ZAP
		// (org.zfsonlinux:allocation_bias, absent for the normal class).
		if zap := confs[vs[i].GUID].TopZap; zap > 0 {
			if out, err := c.R.Run(ctx, "zdb", z.args([]string{"-dddd"}, strconv.FormatUint(zap, 10))...); err == nil {
				vs[i].Bias = ParseAllocBias(out)
			}
		}
	}
	return vs, nil
}

// confPoolGUID returns the pool_guid of a `zdb -C` config (0 if none):
// the one of the pool, before its vdev_tree.
func confPoolGUID(out []byte) uint64 {
	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		if t == "vdev_tree:" {
			break
		}
		if v, ok := strings.CutPrefix(t, "pool_guid: "); ok {
			g, _ := strconv.ParseUint(v, 10, 64)
			return g
		}
	}
	return 0
}

// ParseAllocBias returns the allocation class in the dump of a vdev's
// top-level ZAP (`zdb -dddd <pool> <object>`, a MOS object):
// org.zfsonlinux:allocation_bias, "normal" if the ZAP was dumped without
// it, "" if the output is no ZAP dump.
func ParseAllocBias(out []byte) string {
	zap := false
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[0] == "org.zfsonlinux:allocation_bias" && f[1] == "=" {
			return f[2]
		}
		if len(f) > 0 && (f[len(f)-1] == "zap" || f[0] == "microzap:" || f[0] == "Fat") {
			zap = true
		}
	}
	if zap {
		return "normal"
	}
	return ""
}

// IndirectClass is the Class of a removed top-level vdev (TopVdevs).
const IndirectClass = "indirect"

// mergeVdevConf adds the IDs and ashifts of confs to vs and appends the
// indirect (removed) top-level vdevs, which zpool status -j does not
// list, with Class IndirectClass.
func mergeVdevConf(vs []TopVdev, confs map[uint64]VdevConf) ([]TopVdev, error) {
	known := map[uint64]bool{}
	for i := range vs {
		vc, ok := confs[vs[i].GUID]
		if !ok {
			return nil, fmt.Errorf("vdev %s (guid %d) not found in zdb -C", vs[i].Name, vs[i].GUID)
		}
		vs[i].ID, vs[i].Ashift = vc.ID, vc.Ashift
		known[vs[i].GUID] = true
	}
	for guid, vc := range confs {
		if !known[guid] && vc.Type == "indirect" {
			vs = append(vs, TopVdev{ID: vc.ID, GUID: guid, Name: fmt.Sprintf("indirect-%d", vc.ID), Type: "indirect",
				State: "ONLINE", Class: IndirectClass})
		}
	}
	return vs, nil
}

// IndirectIDs returns the IDs of the removed (indirect) top-level vdevs
// whose class is unknown (Bias ""): block pointers that still name them
// were remapped to another vdev by zpool remove; where to is not known
// without the remap table. Removed vdevs of a known class count as that
// class (SpecialIDs).
func IndirectIDs(vs []TopVdev) map[uint64]bool {
	m := map[uint64]bool{}
	for _, v := range vs {
		if v.Class == IndirectClass && v.Bias == "" {
			m[v.ID] = true
		}
	}
	return m
}

// NormalSpace returns the allocated and the total bytes of the normal
// class (the HDDs), deflated like ZFS's own space accounting (`zfs list`
// available): raidz parity and padding are left out, so the numbers
// compare with the logical bytes of files (raw raidz space overstates
// the free space by the parity share, measured: 6-wide raidz2, total
// 5905580032, def_space 3933208576).
// A vdev without def_space counts raw.
func NormalSpace(vs []TopVdev) (alloc, size uint64) {
	for _, v := range vs {
		if v.Class != "normal" {
			continue
		}
		if v.DefSize == 0 || v.Size == 0 {
			alloc += v.Alloc
			size += v.Size
			continue
		}
		alloc += uint64(float64(v.Alloc) * float64(v.DefSize) / float64(v.Size))
		size += v.DefSize
	}
	return alloc, size
}

// PoolVdevs returns the top-level vdevs without IDs. It needs no root and
// no zdb (`zpool status -j` only).
func (c *Client) PoolVdevs(ctx context.Context, pool string) ([]TopVdev, error) {
	js, err := c.R.Run(ctx, "zpool", "status", "-j", "--json-int", pool)
	if err != nil {
		return nil, err
	}
	return ParseStatusJSON(js, pool)
}

// Parity is how many failed disks the top-level vdev v survives: a
// mirror's width less one, the parity of raidz and draid (from its name:
// raidz2-0, draid2:4d:6c:0s-0), 0 for a single disk or file.
func (v TopVdev) Parity() int {
	switch {
	case v.Type == "mirror":
		return max(v.Width-1, 0)
	case strings.HasPrefix(v.Type, "raidz"), strings.HasPrefix(v.Type, "draid"):
		n := strings.TrimPrefix(strings.TrimPrefix(v.Name, "raidz"), "draid")
		if len(n) > 0 && n[0] >= '1' && n[0] <= '3' {
			return int(n[0] - '0')
		}
		return 1 // "raidz-0" is raidz1
	}
	return 0
}

// HasSpecial reports whether any vdev is a special vdev.
func HasSpecial(vs []TopVdev) bool {
	for _, v := range vs {
		if v.Class == "special" {
			return true
		}
	}
	return false
}

// SpecialIDs returns the IDs of the special top-level vdevs, removed
// ones included (their blocks were copied to another special vdev).
func SpecialIDs(vs []TopVdev) map[uint64]bool {
	m := map[uint64]bool{}
	for _, v := range vs {
		if v.Class == "special" || v.Class == IndirectClass && v.Bias == "special" {
			m[v.ID] = true
		}
	}
	return m
}

// DedupEntries returns the number of entries in the dedup table of pool
// (`zpool status -D -j --json-int <pool>`, dedup_stats.obj_count: "DDT
// entries" of the plain output; from the kernel, cheap). zdb -b keeps one
// in-memory entry per dedup'd block it meets (zdb's ddt tables), so this
// sizes its extra memory.
func (c *Client) DedupEntries(ctx context.Context, pool string) (uint64, error) {
	js, err := c.R.Run(ctx, "zpool", "status", "-D", "-j", "--json-int", pool)
	if err != nil {
		return 0, err
	}
	return ParseDedupEntries(js, pool)
}

// ParseDedupEntries returns dedup_stats.obj_count of pool from
// `zpool status -D -j --json-int`; 0 without dedup_stats (no DDT).
func ParseDedupEntries(data []byte, pool string) (uint64, error) {
	var st struct {
		Pools map[string]struct {
			Dedup *struct {
				Count *uint64 `json:"obj_count"`
			} `json:"dedup_stats"`
		} `json:"pools"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return 0, fmt.Errorf("zpool status -D -j: %w", err)
	}
	p, ok := st.Pools[pool]
	switch {
	case !ok:
		return 0, fmt.Errorf("zpool status -D -j: pool %s not in the output", pool)
	case p.Dedup == nil:
		return 0, nil
	case p.Dedup.Count == nil:
		return 0, fmt.Errorf("zpool status -D -j: no dedup_stats.obj_count for pool %s", pool)
	}
	return *p.Dedup.Count, nil
}
