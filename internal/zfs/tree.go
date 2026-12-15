package zfs

import (
	"context"
	"strings"
)

// TreePropNames are the properties DatasetTree reads for every dataset of
// a tree. checksum, compression and dedup (with encryptionroot) feed the
// rewrite safety rules (mover.Safety); readonly=on members are skipped
// (mover.MemberSkip); origin and usedbysnapshots feed the shared-block
// rules (mover.SharedOf); receive_resume_token, written, createtxg,
// creation and the sources of all of them (acltype, xattr, atime and
// refquota only for that: properties a `zfs send -p/-R` stream commonly
// carries) tell replication targets (mover.ReplicationTarget);
// casesensitivity makes the patterns case-insensitive (mover.Fold);
// available, used, quota, refquota and referenced give the room the space
// guard allows a member to grow by (mover.RoomOf); guid finds the members
// with a pending marker correction (night.Away).
var TreePropNames = []string{"type", "guid", PropSpecialSmallBlocks, "mounted", "keystatus", "keyformat", "encryptionroot", "mountpoint", "canmount", "recordsize",
	"checksum", "compression", "dedup", "readonly", "origin", "usedbysnapshots",
	"receive_resume_token", "written", "createtxg", "creation", "acltype", "xattr", "atime", "refquota", "casesensitivity",
	"available", "used", "quota", "referenced"}

// InTree reports whether dataset name belongs to the tree of root: it is
// root itself, or a descendant whose special_small_blocks reaches it from
// root by inheritance only, so that a tiering window on root flips it
// too. ssbSource is the raw SOURCE column of name's special_small_blocks.
// A descendant that sets the property itself (local or received, any
// value) is not in the tree, and neither is anything that inherits from
// such a descendant.
func InTree(root, name, ssbSource string) bool {
	if name == root {
		return true
	}
	if !strings.HasPrefix(name, root+"/") {
		return false
	}
	switch {
	case ssbSource == "default":
		// Set nowhere above name, so not between root and name either.
		return true
	case strings.HasPrefix(ssbSource, "inherited from "):
		from := strings.TrimPrefix(ssbSource, "inherited from ")
		return !strings.HasPrefix(from, root+"/")
	}
	return false
}

// TreeNode is one dataset of a tree with the properties of TreePropNames.
type TreeNode struct {
	Name  string
	Props map[string]Prop
}

// Tree is a configured dataset with the descendants that inherit its
// special_small_blocks.
type Tree struct {
	Root string
	// Filesystems are the filesystems of the tree, the root first, then
	// in zfs get order (parents before children).
	Filesystems []TreeNode
	// Volumes are the zvols of the tree.
	Volumes []TreeNode
}

// BuildTree selects the tree of root from the recursive properties of
// root (names in zfs get order, props with TreePropNames).
func BuildTree(root string, names []string, props map[string]map[string]Prop) *Tree {
	t := &Tree{Root: root}
	for _, n := range names {
		p := props[n]
		if !InTree(root, n, p[PropSpecialSmallBlocks].Source) {
			continue
		}
		node := TreeNode{Name: n, Props: p}
		switch p["type"].Value {
		case "filesystem":
			if n == root {
				t.Filesystems = append([]TreeNode{node}, t.Filesystems...)
			} else {
				t.Filesystems = append(t.Filesystems, node)
			}
		case "volume":
			t.Volumes = append(t.Volumes, node)
		}
	}
	return t
}

// DatasetTree reads the tree of root with one recursive zfs get.
func (c *Client) DatasetTree(ctx context.Context, root string) (*Tree, error) {
	names, m, err := c.RecursiveProps(ctx, root, "filesystem,volume", TreePropNames...)
	if err != nil {
		return nil, err
	}
	return BuildTree(root, names, m), nil
}

// Contains reports whether name is a member of the tree.
func (t *Tree) Contains(name string) bool {
	for _, n := range t.Filesystems {
		if n.Name == name {
			return true
		}
	}
	for _, n := range t.Volumes {
		if n.Name == name {
			return true
		}
	}
	return false
}

// Overlap returns the configured datasets (other than t.Root) that are
// inside the tree of t.Root. Their windows and moves would interfere.
func (t *Tree) Overlap(configured []string) []string {
	var out []string
	for _, n := range configured {
		if n != t.Root && t.Contains(n) {
			out = append(out, n)
		}
	}
	return out
}

// InsideOf returns the configured datasets whose tree contains name
// (ancestors from which name inherits special_small_blocks), given the
// raw source of name's special_small_blocks.
func InsideOf(name, ssbSource string, configured []string) []string {
	var out []string
	for _, c := range configured {
		if c != name && InTree(c, name, ssbSource) {
			out = append(out, c)
		}
	}
	return out
}
