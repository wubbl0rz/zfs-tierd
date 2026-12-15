package pve

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const storageCfg = `dir: local
	path /var/lib/vz
	content iso,vztmpl,backup

zfspool: local-zfs
	pool rpool/data
	sparse
	content images,rootdir

# a comment
zfspool: tank-ct
        pool /tank/data/ct/
        content rootdir

dir: nas-images
	path /tank/data/pve/
	content images
	shared 0

nfs: remote
	server 10.0.0.1
	path /mnt/pve/remote
	content images

pbs: backup
	datastore x

dir: broken
	path relative/dir
zfspool:
	pool lost
`

func TestParseStorage(t *testing.T) {
	got := ParseStorage(strings.NewReader(storageCfg))
	want := []Storage{
		{ID: "local", Type: "dir", Path: "/var/lib/vz", Content: []string{"iso", "vztmpl", "backup"}},
		{ID: "local-zfs", Type: "zfspool", Pool: "rpool/data", Content: []string{"images", "rootdir"}},
		{ID: "tank-ct", Type: "zfspool", Pool: "tank/data/ct", Content: []string{"rootdir"}},
		{ID: "nas-images", Type: "dir", Path: "/tank/data/pve", Content: []string{"images"}},
		{ID: "broken", Type: "dir"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	var guests []bool
	for _, s := range got {
		guests = append(guests, s.Guests())
	}
	if !reflect.DeepEqual(guests, []bool{false, true, true, true, true}) {
		t.Errorf("guests %v", guests)
	}
}

func TestParseGuest(t *testing.T) {
	ct := ParseGuest(strings.NewReader(`arch: amd64
hostname: web
rootfs: tank-ct:subvol-101-disk-0,size=8G
mp0: tank-ct:subvol-101-disk-1,mp=/srv,size=32G
mp1: /tank/data/media,mp=/media
lxc.mount.entry: /dev/net dev/net none bind,create=dir
unused0: local-zfs:subvol-101-disk-2

[before-upgrade]
hostname: old
rootfs: tank-ct:subvol-101-disk-0,size=8G
mp2: tank-ct:subvol-101-disk-3,mp=/old
`), "ct", "101")
	want := Guest{Kind: "ct", ID: "101", Name: "web", Volumes: []Volume{
		{"tank-ct", "subvol-101-disk-0"}, {"tank-ct", "subvol-101-disk-1"}, {"local-zfs", "subvol-101-disk-2"}, {"tank-ct", "subvol-101-disk-3"}}}
	if !reflect.DeepEqual(ct, want) || ct.Label() != "ct 101 (web)" {
		t.Errorf("ct %+v", ct)
	}
	vm := ParseGuest(strings.NewReader(`boot: order=scsi0
ide2: local:iso/debian.iso,media=cdrom,size=600M
ide0: none,media=cdrom
scsi0: nas-images:200/vm-200-disk-0.qcow2,size=32G
efidisk0: local-zfs:vm-200-disk-1,efitype=4m
sata1: /dev/disk/by-id/ata-X
scsihw: virtio-scsi-pci
net0: virtio=AA:BB:CC:DD:EE:FF,bridge=vmbr0
`), "vm", "200")
	want = Guest{Kind: "vm", ID: "200", Volumes: []Volume{{"nas-images", "200/vm-200-disk-0.qcow2"}, {"local-zfs", "vm-200-disk-1"}}}
	if !reflect.DeepEqual(vm, want) || vm.Label() != "vm 200" {
		t.Errorf("vm %+v", vm)
	}
}

// The explicit key form (volume=, file=, anywhere in the list) and disks
// after a line longer than bufio's default 64 KiB are seen.
func TestParseGuestKeysLongLines(t *testing.T) {
	ct := ParseGuest(strings.NewReader("description: "+strings.Repeat("x", 200<<10)+"\n"+
		"rootfs: volume=tank-ct:subvol-102-disk-0,size=8G\n"+
		"mp0: mp=/srv,volume=tank-ct:subvol-102-disk-1,backup=1\n"), "ct", "102")
	want := []Volume{{"tank-ct", "subvol-102-disk-0"}, {"tank-ct", "subvol-102-disk-1"}}
	if !reflect.DeepEqual(ct.Volumes, want) {
		t.Errorf("ct volumes %+v", ct.Volumes)
	}
	vm := ParseGuest(strings.NewReader("scsi0: file=local-zfs:vm-300-disk-0,size=32G\n"+
		"ide2: file=local:iso/x.iso,media=cdrom\n"), "vm", "300")
	if want := []Volume{{"local-zfs", "vm-300-disk-0"}}; !reflect.DeepEqual(vm.Volumes, want) {
		t.Errorf("vm volumes %+v", vm.Volumes)
	}
	st := ParseStorage(strings.NewReader("# " + strings.Repeat("y", 100<<10) + "\nzfspool: tank-ct\n\tpool tank/ct\n"))
	if len(st) != 1 || st[0].Pool != "tank/ct" {
		t.Errorf("storage %+v", st)
	}
}

// Read finds nothing without /etc/pve and reads what it can else.
func TestRead(t *testing.T) {
	root := t.TempDir()
	if Read(root) != nil || Read("") != nil {
		t.Fatal("config without /etc/pve")
	}
	write := func(p, s string) {
		t.Helper()
		p = filepath.Join(root, "etc/pve", p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("lxc/101.conf", "hostname: web\nrootfs: tank-ct:subvol-101-disk-0,size=8G\n")
	if c := Read(root); c == nil || len(c.Storages) != 0 || len(c.Guests) != 1 {
		t.Fatalf("no storage.cfg: %+v", c)
	}
	write("storage.cfg", storageCfg)
	write("qemu-server/200.conf", "scsi0: nas-images:200/vm-200-disk-0.qcow2\n")
	write("qemu-server/notes.txt", "scsi0: x:y\n")
	c := Read(root)
	if c == nil || len(c.Storages) != 5 || len(c.Guests) != 2 || c.Guests[1].Label() != "vm 200" || c.Storage("tank-ct") == nil || c.Storage("nfs") != nil {
		t.Errorf("%+v", c)
	}
}
