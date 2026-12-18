package main

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// dsState is how dataset sees a dataset that can be added.
type dsState int

const (
	stateReady    dsState = iota // would pass check
	stateSettable                // only special_small_blocks keeps it out: dataset add can set it
	stateHidden                  // something else keeps it out (locked, not mounted, ...)
)

// candidate is a tree root, or an unset child of a pool root.
type candidate struct {
	name    string
	used    uint64
	ssb, rs string // ZFS shorthand
	state   dsState
	// root: it is a tree root now (local special_small_blocks > 0).
	root     bool
	findings []check.Finding // at warning level or above
	// members are the filesystems of its tree, itself first.
	members []string
	// ssdValue is its special_small_blocks (the default for unset ones),
	// the ssd_value for the config.
	ssdValue config.Size
}

// poolScan is what scanCandidates found in the pools with a special vdev.
type poolScan struct {
	pool  []check.Finding // pool findings at warning level or above
	cands []*candidate    // in zfs get order
	// props are the properties of every filesystem of these pools.
	props map[string]map[string]zfs.Prop
	// special: pools with a special vdev; pools: all imported pools;
	// vanished: pools exported or destroyed during the scan.
	special, pools, vanished map[string]bool
}

func (sc *poolScan) find(name string) *candidate {
	for _, d := range sc.cands {
		if d.name == name {
			return d
		}
	}
	return nil
}

// reason is the short form of the findings of d.
func (d *candidate) reason() string {
	var rs []string
	for _, f := range d.findings {
		r := f.Short
		if r == "" {
			r = f.Text()
		}
		rs = append(rs, r)
	}
	return strings.Join(rs, "; ")
}

// whyNot says why candidate d is not ready, with fix commands; for a
// settable one the fix is dataset add.
func (d *candidate) whyNot() (reason string, fixes []string) {
	for _, f := range d.findings {
		fixes = append(fixes, f.Fix...)
	}
	if d.state == stateSettable {
		fixes = []string{"zfs-tierd dataset add " + shell.Quote(d.name)}
	}
	return d.reason(), fixes
}

// whyNotAdd says why dataset add refuses name, with fix commands;
// configured are the names in the config. It is also why a configured
// dataset is no tree root.
func (sc *poolScan) whyNotAdd(name string, configured []string) (reason string, fixes []string) {
	if d := sc.find(name); d != nil {
		return d.whyNot()
	}
	pool, _, _ := strings.Cut(name, "/")
	pr, ok := sc.props[name]
	switch {
	case ok:
	case sc.vanished[pool]:
		return "pool " + pool + " gone while it was read", nil
	case sc.pools[pool] && !sc.special[pool]:
		return "pool has no special vdev", nil
	default:
		return "no such dataset", nil
	}
	if root := sc.treeOf(name); root != "" {
		if slices.Contains(configured, root) {
			return "part of the tree of " + root + ": already tiered", nil
		}
		return "part of the tree of " + root, treeFixes(sc.find(root), configured)
	}
	if pool == name {
		return "pool root without special_small_blocks: add a dataset below it", nil
	}
	ssb := pr[zfs.PropSpecialSmallBlocks]
	if from, ok := strings.CutPrefix(ssb.Source, "inherited from "); ok {
		return "special_small_blocks=" + ssb.Value + " inherited from " + from, nil
	}
	return "special_small_blocks=" + ssb.Value + ": opted out", nil
}

// configuredIn are the configured members of d's tree other than d: they
// would overlap with d, and the mover refuses overlapping datasets.
func configuredIn(d *candidate, configured []string) []string {
	var inner []string
	for _, m := range d.members[1:] {
		if slices.Contains(configured, m) {
			inner = append(inner, m)
		}
	}
	return inner
}

// treeFixes add d, after removing its configured members.
func treeFixes(d *candidate, configured []string) []string {
	add := "zfs-tierd dataset add " + shell.Quote(d.name)
	inner := configuredIn(d, configured)
	if len(inner) == 0 {
		return []string{add}
	}
	q := make([]string, len(inner))
	for i, m := range inner {
		q[i] = shell.Quote(m)
	}
	return []string{"zfs-tierd dataset remove " + strings.Join(q, " "), add}
}

// treeOf is the nearest candidate whose tree holds name, "" if none.
func (sc *poolScan) treeOf(name string) string {
	root := ""
	for _, d := range sc.cands {
		if slices.Contains(d.members, name) && len(d.name) > len(root) {
			root = d.name
		}
	}
	return root
}

// scanCandidates runs the pool checks and the dataset rules of check on the
// tree roots of the pools with a special vdev: filesystems with a local
// special_small_blocks above 0 (the pool root too). Filesystems that
// inherit it are members of a tree, not roots of their own; filesystems
// with a local 0 opted out. Children of the pool root that set nothing
// are candidates too. A candidate is ready if it has no findings; else
// settable if it would be ready with special_small_blocks=16M, else
// hidden. The zdb probe is
// skipped. A pool exported or destroyed while it is read is skipped
// (INFO); dataset add refuses the named datasets in it.
//
// only (nil: all) limits the scan to those pools: the pool checks read
// every disk of a pool (zdb), dataset add and explain need neither them
// nor other pools. The pool checks run only without only.
func scanCandidates(ctx context.Context, log *slog.Logger, c *zfs.Client, env check.Env, only map[string]bool) (*poolScan, error) {
	pools, err := c.Pools(ctx)
	if err != nil {
		return nil, err
	}
	sc := &poolScan{props: map[string]map[string]zfs.Prop{}, special: map[string]bool{}, pools: map[string]bool{}, vanished: map[string]bool{}}
	// The rewrite safety rules depend on the module version; unknown: all
	// version gates closed. The template has rewrite_flags.physical: auto.
	vs, _ := c.Versions(ctx)
	safety := mover.Safety{Kmod: vs.Kmod, Physical: "auto"}
	props := append(slices.Clone(check.DatasetPropNames), "used")
	// gone reports whether a pool whose read failed is no longer
	// imported; it is then skipped with everything the checks found.
	gone := func(pool string) bool {
		if ok, err := c.PoolExists(ctx, pool); err != nil || ok {
			return false
		}
		log.Info(poolGoneMsg, "pool", pool)
		sc.vanished[pool] = true
		delete(sc.pools, pool)
		delete(sc.special, pool)
		sc.pool = slices.DeleteFunc(sc.pool, func(f check.Finding) bool { return f.Scope == pool })
		return true
	}
	for _, pool := range pools {
		sc.pools[pool] = true
		if only != nil && !only[pool] {
			continue
		}
		vs, err := c.PoolVdevs(ctx, pool)
		if err != nil {
			if gone(pool) {
				continue
			}
			return nil, err
		}
		if !zfs.HasSpecial(vs) {
			continue
		}
		sc.special[pool] = true
		if only == nil {
			for _, f := range check.Pool(ctx, c, env, pool) {
				if f.Level >= slog.LevelWarn {
					sc.pool = append(sc.pool, f)
				}
			}
		}
		names, m, err := c.FilesystemProps(ctx, pool, props...)
		if err != nil {
			if gone(pool) {
				continue
			}
			return nil, err
		}
		for _, n := range names {
			sc.props[n] = m[n]
		}
		for _, n := range names {
			pr := m[n]
			ssbProp := pr[zfs.PropSpecialSmallBlocks]
			ssb, _ := strconv.ParseUint(ssbProp.Value, 10, 64)
			root := (ssbProp.Source == "local" || ssbProp.Source == "received") && ssb > 0
			unset := ssbProp.Source == "default" && strings.Count(n, "/") == 1
			if !root && !unset {
				continue
			}
			d := &candidate{name: n, ssb: "-", rs: "-", ssdValue: config.DefaultSSDValue, root: root}
			d.used, _ = strconv.ParseUint(pr["used"].Value, 10, 64)
			if v, err := strconv.ParseUint(ssbProp.Value, 10, 64); err == nil {
				d.ssb = ui.Prop(v)
			}
			if ssb > 0 {
				d.ssdValue = config.Size(ssb)
			}
			if v, err := strconv.ParseUint(pr["recordsize"].Value, 10, 64); err == nil {
				d.rs = ui.Prop(v)
			}
			var nodes []zfs.TreeNode
			for _, x := range names {
				if zfs.InTree(n, x, m[x][zfs.PropSpecialSmallBlocks].Source) {
					d.members = append(d.members, x)
					nodes = append(nodes, zfs.TreeNode{Name: x, Props: m[x]})
				}
			}
			// Ready: special_small_blocks set and at least the recordsize
			// of every filesystem of the tree.
			d.findings = evalCandidate(config.Dataset{Name: n, SSDValue: d.ssdValue}, pr, nodes, safety)
			switch {
			case len(d.findings) == 0:
				d.state = stateReady
			case len(evalCandidate(config.Dataset{Name: n, SSDValue: addSSB}, withSSB(pr, addSSB), nodes, safety)) == 0:
				d.state = stateSettable
			default:
				d.state = stateHidden
			}
			sc.cands = append(sc.cands, d)
		}
	}
	return sc, nil
}

// evalCandidate returns the findings of check at warning level or above for
// a dataset and its tree, the rewrite safety rules included (a tree where
// zfs rewrite has no effect is hidden).
func evalCandidate(d config.Dataset, props map[string]zfs.Prop, nodes []zfs.TreeNode, safety mover.Safety) []check.Finding {
	var fs []check.Finding
	all := append(check.EvalDataset(d, props), check.TreeRecordsize(d, nodes)...)
	for _, f := range append(all, check.RewriteSafety(d, nodes, safety, false)...) {
		if f.Level >= slog.LevelWarn {
			fs = append(fs, f)
		}
	}
	return fs
}

// withSSB returns a copy of props with special_small_blocks set to v.
func withSSB(props map[string]zfs.Prop, v config.Size) map[string]zfs.Prop {
	m := make(map[string]zfs.Prop, len(props))
	for k, p := range props {
		m[k] = p
	}
	m[zfs.PropSpecialSmallBlocks] = zfs.Prop{Value: strconv.FormatUint(uint64(v), 10), Source: "local"}
	return m
}

// poolGoneMsg: a pool vanished during the scan.
const poolGoneMsg = "pool gone while it was read, skipped"

// addSSB is the special_small_blocks dataset add sets on a dataset that
// is not ready: 16M, the maximum, covers every recordsize.
const addSSB config.Size = config.DefaultSSDValue

// poolsOf returns the pools of datasets (scanCandidates only).
func poolsOf(datasets ...string) map[string]bool {
	m := map[string]bool{}
	for _, d := range datasets {
		m[zfs.PoolOf(d)] = true
	}
	return m
}
