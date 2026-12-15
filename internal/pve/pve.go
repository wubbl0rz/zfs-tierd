// Package pve reads the storage and guest configs of Proxmox VE, to
// find guest storage inside tiered trees. It reads what it understands
// and ignores the rest: an unknown key, a line it cannot parse or an
// unreadable file never fails a run.
package pve

import (
	"bufio"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Storage is a storage of storage.cfg that can hold guest volumes.
type Storage struct {
	ID   string
	Type string // "zfspool" or "dir"
	// Pool is the dataset of a zfspool storage; guest volumes are its
	// children (<pool>/subvol-101-disk-0).
	Pool string
	// Path is the directory of a dir storage; guest volumes lie in its
	// images directory (<path>/images/101/vm-101-disk-0.qcow2).
	Path string
	// Content is the content list ("images", "rootdir", "backup", ...).
	Content []string
}

// Guests reports whether the storage may hold guest disks or container
// volumes. Without a content line PVE's default holds both for both
// types.
func (s Storage) Guests() bool {
	return s.Content == nil || slices.Contains(s.Content, "images") || slices.Contains(s.Content, "rootdir")
}

// Guest is a container or VM of this node.
type Guest struct {
	Kind string // "ct" or "vm"
	ID   string
	Name string // hostname or name, "" if none
	// Volumes are its volumes on a storage: "<storage>:<volume>" split.
	Volumes []Volume
}

// Label is "ct 101 (web)" or "vm 200".
func (g Guest) Label() string {
	s := g.Kind + " " + g.ID
	if g.Name != "" {
		s += " (" + g.Name + ")"
	}
	return s
}

// Volume is a volume of a guest on a storage.
type Volume struct {
	Storage string
	Name    string // subvol-101-disk-0, 101/vm-101-disk-0.qcow2, ...
}

// Config is what Read found.
type Config struct {
	Storages []Storage
	Guests   []Guest
}

// Storage returns the storage id, nil if unknown.
func (c *Config) Storage(id string) *Storage {
	for i := range c.Storages {
		if c.Storages[i].ID == id {
			return &c.Storages[i]
		}
	}
	return nil
}

// Read reads the Proxmox config below root ("/" on the host): nil if
// root/etc/pve does not exist (no Proxmox) or root is "".
func Read(root string) *Config {
	if root == "" {
		return nil
	}
	dir := filepath.Join(root, "etc/pve")
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil
	}
	c := &Config{}
	if f, err := os.Open(filepath.Join(dir, "storage.cfg")); err == nil {
		c.Storages = ParseStorage(f)
		f.Close()
	}
	for _, k := range []struct{ kind, sub string }{{"ct", "lxc"}, {"vm", "qemu-server"}} {
		files, _ := filepath.Glob(filepath.Join(dir, k.sub, "*.conf"))
		slices.Sort(files)
		for _, p := range files {
			f, err := os.Open(p)
			if err != nil {
				continue
			}
			g := ParseGuest(f, k.kind, strings.TrimSuffix(filepath.Base(p), ".conf"))
			f.Close()
			c.Guests = append(c.Guests, g)
		}
	}
	return c
}

// ParseStorage parses storage.cfg: "<type>: <id>" starts a section, its
// options are indented "<key> <value>" lines. Only zfspool and dir
// storages are kept.
func ParseStorage(r io.Reader) []Storage {
	var out []Storage
	var cur *Storage
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, maxLine)
	for sc.Scan() {
		line := sc.Text()
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			cur = nil
			typ, id, ok := strings.Cut(t, ":")
			typ, id = strings.TrimSpace(typ), strings.TrimSpace(id)
			if ok && id != "" && (typ == "zfspool" || typ == "dir") {
				out = append(out, Storage{ID: id, Type: typ})
				cur = &out[len(out)-1]
			}
			continue
		}
		if cur == nil {
			continue
		}
		k, v, _ := strings.Cut(t, " ")
		v = strings.TrimSpace(v)
		switch k {
		case "pool":
			cur.Pool = strings.Trim(v, "/")
		case "path":
			if filepath.IsAbs(v) {
				cur.Path = filepath.Clean(v)
			}
		case "content":
			cur.Content = []string{}
			for _, c := range strings.Split(v, ",") {
				if c = strings.TrimSpace(c); c != "" {
					cur.Content = append(cur.Content, c)
				}
			}
		}
	}
	return out
}

// diskKey reports whether key of a guest config names a volume:
// rootfs, mpN, unusedN and the VM disks (scsiN, virtioN, sataN, ideN,
// efidiskN, tpmstateN).
func diskKey(key string) bool {
	if key == "rootfs" {
		return true
	}
	for _, p := range []string{"mp", "unused", "scsi", "virtio", "sata", "ide", "efidisk", "tpmstate"} {
		if n, ok := strings.CutPrefix(key, p); ok && n != "" && strings.Trim(n, "0123456789") == "" {
			return true
		}
	}
	return false
}

// maxLine is the longest config line read: a longer one (a huge
// description) must not end the scan before the disks.
const maxLine = 16 << 20

// volumeSpec returns the volume of a disk value: its first item, or the
// one with the explicit key (volume= for containers, file= for VMs),
// which PVE accepts anywhere in the list.
func volumeSpec(v string) string {
	items := strings.Split(v, ",")
	for _, it := range items {
		if k, val, ok := strings.Cut(it, "="); ok && (k == "volume" || k == "file") {
			return val
		}
	}
	return items[0]
}

// ParseGuest parses a guest config (/etc/pve/lxc/<id>.conf or
// qemu-server/<id>.conf): its name and the volumes of the current
// config and of its snapshots ("[name]" sections), each once.
func ParseGuest(r io.Reader, kind, id string) Guest {
	g := Guest{Kind: kind, ID: id}
	seen := map[Volume]bool{}
	snapshot := false
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, maxLine)
	for sc.Scan() {
		t := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(t, "[") {
			snapshot = true
			continue
		}
		k, v, ok := strings.Cut(t, ":")
		if !ok || strings.HasPrefix(t, "#") {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if (k == "hostname" || k == "name") && !snapshot {
			g.Name = v
			continue
		}
		if !diskKey(k) {
			continue
		}
		spec := volumeSpec(v)
		if strings.Contains(","+v+",", ",media=cdrom,") {
			continue
		}
		st, vol, ok := strings.Cut(spec, ":")
		// Bind mounts and devices are paths, cdroms "none" or "cdrom".
		if !ok || st == "" || vol == "" || strings.HasPrefix(spec, "/") || strings.Contains(st, "=") {
			continue
		}
		vv := Volume{Storage: st, Name: path.Clean(vol)}
		if !seen[vv] {
			seen[vv] = true
			g.Volumes = append(g.Volumes, vv)
		}
	}
	return g
}
