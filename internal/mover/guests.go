package mover

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"zfs-tierd/internal/pve"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/zfs"
)

// GuestStorageMsg is the warning about Proxmox guest storage in a tree.
const GuestStorageMsg = "Proxmox guest storage in the tree: tiering it gains nothing (running guests keep their disks open " +
	"and are skipped, their random I/O belongs on the SSD, templates with linked clones stay on the SSD anyway)"

// MaxGuests caps the guests a guest storage warning lists.
const MaxGuests = 5

// GuestStore is a Proxmox storage for guests inside a tree.
type GuestStore struct {
	Storage pve.Storage
	// Member is the tree member it lies in.
	Member string
	// Guests are the guests with volumes in the tree on it ("ct 101
	// (web)"): container volumes of a zfspool storage (VM disks are
	// zvols, with a warning of their own), any guest of a dir storage.
	Guests []string
}

// dirVolume is a guest volume of a dir storage: "<vmid>/<file>".
var dirVolume = regexp.MustCompile(`^[0-9]+/[^/]+$`)

// GuestStores returns the Proxmox storages for guests that lie in tree t:
// a zfspool storage whose pool is a member and that holds containers (a
// storage for VM disks only holds zvols, which have their own warning),
// a dir storage whose path lies on a member. The filesystem of a path
// comes from mountinfo ("": the deepest member mountpoint above it).
// Only Proxmox's own config counts, never dataset names alone.
func GuestStores(t *zfs.Tree, c *pve.Config, mountinfo string) []GuestStore {
	if c == nil || t == nil {
		return nil
	}
	members := map[string]bool{}
	for _, n := range t.Filesystems {
		members[n.Name] = true
	}
	var out []GuestStore
	for _, s := range c.Storages {
		if !s.Guests() {
			continue
		}
		g := GuestStore{Storage: s}
		switch s.Type {
		case "zfspool":
			if !members[s.Pool] || s.Content != nil && !slices.Contains(s.Content, "rootdir") {
				continue
			}
			g.Member = s.Pool
			// A linked clone's volume is "base-101-disk-0/subvol-111-disk-0":
			// template, then the clone's own dataset, a child of the pool.
			g.Guests = guestsOn(c, s.ID, func(v string) bool { return members[s.Pool+"/"+path.Base(v)] })
		case "dir":
			g.Member = memberOf(t, members, s.Path, mountinfo)
			if g.Member == "" {
				continue
			}
			g.Guests = guestsOn(c, s.ID, dirVolume.MatchString)
		default:
			continue
		}
		out = append(out, g)
	}
	return out
}

// guestsOn returns the labels of the guests with a volume on storage id
// that in tells is in the tree.
func guestsOn(c *pve.Config, id string, in func(volume string) bool) []string {
	var out []string
	for _, g := range c.Guests {
		for _, v := range g.Volumes {
			if v.Storage == id && in(v.Name) {
				out = append(out, g.Label())
				break
			}
		}
	}
	return out
}

// memberOf returns the member of t the directory dir lies on, "" if
// none.
func memberOf(t *zfs.Tree, members map[string]bool, dir, mountinfo string) string {
	if dir == "" {
		return ""
	}
	if mountinfo != "" {
		_, src, fstype, ok, err := scan.MountUnder(mountinfo, dir)
		if err == nil && ok {
			if fstype == "zfs" && members[src] {
				return src
			}
			return ""
		}
	}
	best, bestLen := "", -1
	for _, n := range t.Filesystems {
		mp := n.Props["mountpoint"].Value
		if !filepath.IsAbs(mp) {
			continue
		}
		if (dir == mp || strings.HasPrefix(dir, strings.TrimSuffix(mp, "/")+"/")) && len(mp) > bestLen {
			best, bestLen = n.Name, len(mp)
		}
	}
	return best
}

// GuestAttrs are the slog attributes of the warning for g in tree root,
// with the fix.
func GuestAttrs(root string, g GuestStore) []any {
	attrs := []any{"dataset", root, "storage", g.Storage.ID, "type", g.Storage.Type}
	if g.Storage.Type == "zfspool" {
		attrs = append(attrs, "pool", g.Storage.Pool)
	} else {
		attrs = append(attrs, "path", g.Storage.Path, "member", g.Member)
	}
	if len(g.Guests) > 0 {
		attrs = append(attrs, "guests", GuestList(g.Guests))
	}
	return append(attrs, "fix", GuestFix(root, g))
}

// GuestList joins the first MaxGuests labels.
func GuestList(gs []string) string {
	if len(gs) > MaxGuests {
		return strings.Join(gs[:MaxGuests], ", ") + fmt.Sprintf(" and %d more", len(gs)-MaxGuests)
	}
	return strings.Join(gs, ", ")
}

// GuestFix is the fix for g in tree root: take the storage's dataset
// out of the tree, or, where that is the root itself or a member that
// holds more than the guests, move the guest storage to an untiered
// dataset.
func GuestFix(root string, g GuestStore) string {
	move := "move guest storage to an untiered dataset (zfs create -o special_small_blocks=0 " +
		shell.Quote(zfs.PoolOf(g.Member)+"/<name>") + ", add it as a storage, move the disks there)"
	if g.Storage.Type == "zfspool" && g.Storage.Pool != root {
		return "zfs set special_small_blocks=0 " + shell.Quote(g.Storage.Pool) + "   # takes the storage out of the tree; or " + move
	}
	return move
}
