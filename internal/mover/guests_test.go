package mover

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"zfs-tierd/internal/pve"
	"zfs-tierd/internal/zfs"
)

func TestGuestStores(t *testing.T) {
	node := func(name, mp string) zfs.TreeNode {
		return zfs.TreeNode{Name: name, Props: map[string]zfs.Prop{"mountpoint": {Value: mp}}}
	}
	tree := &zfs.Tree{Root: "tank/data", Filesystems: []zfs.TreeNode{
		node("tank/data", "/tank/data"),
		node("tank/data/ct", "/tank/data/ct"),
		node("tank/data/ct/subvol-101-disk-0", "/tank/data/ct/subvol-101-disk-0"),
		node("tank/data/ct/subvol-111-disk-0", "/tank/data/ct/subvol-111-disk-0"),
		// Named like PVE volumes, in no storage: no warning from names.
		node("tank/data/subvol-300-disk-0", "/tank/data/subvol-300-disk-0"),
	}}
	ct := func(id, name string, vols ...pve.Volume) pve.Guest {
		return pve.Guest{Kind: "ct", ID: id, Name: name, Volumes: vols}
	}
	vm := func(id string, vols ...pve.Volume) pve.Guest { return pve.Guest{Kind: "vm", ID: id, Volumes: vols} }
	c := &pve.Config{
		Storages: pve.ParseStorage(strings.NewReader(`zfspool: tank-ct
	pool tank/data/ct
	content rootdir,images
zfspool: tank-vm
	pool tank/data
	content images
zfspool: local-zfs
	pool rpool/data
dir: nas
	path /tank/data/pve
	content images
dir: backups
	path /tank/data/dump
	content backup
dir: own
	path /tank/data/own/images
`)),
		Guests: []pve.Guest{
			ct("101", "web", pve.Volume{Storage: "tank-ct", Name: "subvol-101-disk-0"}),
			ct("102", "", pve.Volume{Storage: "tank-ct", Name: "subvol-102-disk-0"}), // gone or not in the tree
			// Linked clone of template 101.
			ct("111", "lc", pve.Volume{Storage: "tank-ct", Name: "base-101-disk-0/subvol-111-disk-0"}),
			ct("103", "db", pve.Volume{Storage: "local-zfs", Name: "subvol-103-disk-0"}),
			vm("200", pve.Volume{Storage: "nas", Name: "200/vm-200-disk-0.qcow2"}, pve.Volume{Storage: "tank-vm", Name: "vm-200-disk-1"}),
			vm("201", pve.Volume{Storage: "nas", Name: "iso/x.iso"}),
		},
	}
	type hit struct {
		ID, Member string
		Guests     []string
	}
	hits := func(mountinfo string) []hit {
		var out []hit
		for _, g := range GuestStores(tree, c, mountinfo) {
			out = append(out, hit{g.Storage.ID, g.Member, g.Guests})
		}
		return out
	}
	// Without a mount table the deepest member mountpoint counts: own
	// lies on tank/data.
	want := []hit{{"tank-ct", "tank/data/ct", []string{"ct 101 (web)", "ct 111 (lc)"}}, {"nas", "tank/data", []string{"vm 200"}}, {"own", "tank/data", nil}}
	if got := hits(""); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	// With it: /tank/data/own is a filesystem of its own outside the
	// tree (special_small_blocks=0).
	mi := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(mi, []byte("1 0 0:1 / / rw - ext4 /dev/sda1 rw\n"+
		"2 1 0:2 / /tank/data rw - zfs tank/data rw\n"+
		"3 2 0:3 / /tank/data/own rw - zfs tank/data/own rw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := hits(mi); !reflect.DeepEqual(got, want[:2]) {
		t.Errorf("mountinfo: %+v", got)
	}
	if GuestStores(tree, nil, "") != nil {
		t.Error("warning without Proxmox")
	}
	g := GuestStores(tree, c, "")[0]
	attrs := GuestAttrs("tank/data", g)
	if len(attrs) != 12 || attrs[9] != "ct 101 (web), ct 111 (lc)" ||
		!strings.HasPrefix(attrs[11].(string), "zfs set special_small_blocks=0 tank/data/ct   # takes the storage out of the tree; or move guest storage") {
		t.Errorf("attrs %q", attrs)
	}
	// The storage is the root: only a move helps.
	root := GuestStore{Storage: pve.Storage{ID: "tank-vm", Type: "zfspool", Pool: "tank/data"}, Member: "tank/data"}
	if got := GuestFix("tank/data", root); got != "move guest storage to an untiered dataset (zfs create -o special_small_blocks=0 'tank/<name>', add it as a storage, move the disks there)" {
		t.Errorf("root fix %q", got)
	}
	if got := GuestList([]string{"a", "b", "c", "d", "e", "f", "g"}); got != "a, b, c, d, e and 2 more" {
		t.Errorf("list %q", got)
	}
}
