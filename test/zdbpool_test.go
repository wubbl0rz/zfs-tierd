//go:build integration

package test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"

	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

// recRunner runs the real tools and records the zdb calls.
type recRunner struct {
	mu    sync.Mutex
	calls []string
}

func (r *recRunner) note(name string, args []string) {
	if name == "zdb" {
		r.mu.Lock()
		r.calls = append(r.calls, strings.Join(append([]string{name}, args...), " "))
		r.mu.Unlock()
	}
}

func (r *recRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	r.note(name, args)
	return zfs.ExecRunner{}.Run(ctx, name, args...)
}

func (r *recRunner) Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error {
	r.note(name, args)
	return zfs.ExecRunner{}.Stream(ctx, fn, name, args...)
}

// vdevKey is what TopVdevs takes from the vdev config: ID, GUID,
// ashift, class and the class of removed vdevs.
type vdevKey struct {
	ID, GUID, Ashift uint64
	Class, Bias      string
}

// zdb opens every pool with -e from its own leaf vdevs and by GUID, so a
// pool without a cachefile (cachefile=none, as Proxmox imports its
// pools), one imported under a temporary name and one with a stale pool
// of the same name next to its vdevs all give the same vdevs and
// inventory; check, dry run and run-once work on a cachefile=none pool.
func TestZdbWithoutCachefile(t *testing.T) {
	t.Parallel()
	p := testPool(t, "zdbe", 12, "h1", "h2", "special", "mirror", "s1", "s2")
	dir := "/var/tmp/" + p
	ds := mkds(t, p+"/ds")
	mp := dir + "/mnt/ds"
	writeRandom(t, mp+"/a.bin", 4*MiB)
	run(t, "zpool", "sync", p)
	// Removed: an indirect vdev whose class comes from its ZAP.
	run(t, "zpool", "remove", "-w", p, dir+"/h2")
	guid := strings.TrimSpace(run(t, "zpool", "get", "-Hp", "-o", "value", "guid", p))
	e := "zdb -e -p " + dir + "/h1 -p " + dir + "/s1 -p " + dir + "/s2 "

	// look runs TopVdevs and the inventory of ds as pool name.
	look := func(what, name string) ([]vdevKey, map[uint64]zfs.FileMap) {
		t.Helper()
		r := &recRunner{}
		c := &zfs.Client{R: r}
		vs, err := c.TopVdevs(context.Background(), name)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		var ks []vdevKey
		for _, v := range vs {
			ks = append(ks, vdevKey{v.ID, v.GUID, v.Ashift, v.Class, v.Bias})
		}
		slices.SortFunc(ks, func(a, b vdevKey) int { return int(a.ID) - int(b.ID) })
		tree, err := scan.Walk(mp)
		if err != nil {
			t.Fatal(err)
		}
		inv, err := c.Inventory(context.Background(), name, zfs.Placement{Special: zfs.SpecialIDs(vs)},
			[]zfs.Want{{Name: name + "/ds", File: func(o uint64) (zfs.FileInfo, bool) {
				f, ok := tree.Lookup(o)
				if !ok {
					return zfs.FileInfo{}, false
				}
				return fileInfo(f), true
			}}})
		if err != nil || inv.Err[0] != nil {
			t.Fatalf("%s: inventory %v %v", what, err, inv.Err)
		}
		for _, call := range r.calls {
			if !strings.HasPrefix(call, e) || !strings.Contains(call, " "+guid) {
				t.Errorf("%s: zdb call %q, want %s… %s", what, call, e, guid)
			}
		}
		return ks, inv.Files[0]
	}
	want, files := look("default cachefile", p)
	if len(want) != 3 || want[1].Class != zfs.IndirectClass || want[1].Bias != "normal" || want[2].Class != "special" || want[0].Ashift != 12 {
		t.Fatalf("vdevs %+v", want)
	}
	if len(files) != 1 {
		t.Fatalf("inventory %+v", files)
	}
	same := func(what, name string) {
		t.Helper()
		got, gotFiles := look(what, name)
		if !slices.Equal(got, want) || len(gotFiles) != len(files) {
			t.Errorf("%s: %+v %d files, want %+v %d", what, got, len(gotFiles), want, len(files))
		}
	}

	run(t, "zpool", "export", p)
	// A stale pool of the same name in the same directory.
	stale := images(t, dir, []string{"x1"})
	run(t, "zpool", "create", "-f", "-o", "cachefile=none", "-m", "none", p, stale[0])
	run(t, "zpool", "export", p)
	run(t, "zpool", "import", "-d", dir, "-o", "cachefile=none", guid)
	if got := strings.TrimSpace(run(t, "zpool", "get", "-H", "-o", "value", "cachefile", p)); got != "none" {
		t.Fatalf("cachefile %q", got)
	}
	same("cachefile=none next to a stale pool", p)

	// Imported under a temporary name: zdb opens it by GUID.
	tmp := p + "-tmp"
	t.Cleanup(func() { destroyPool(t, tmp) })
	run(t, "zpool", "export", p)
	run(t, "zpool", "import", "-d", dir, "-t", guid, tmp)
	same("temporary name", tmp)
	run(t, "zpool", "export", tmp)
	run(t, "zpool", "import", "-d", dir, "-o", "cachefile=none", guid)

	cfg := writeConfig(t, "name: "+ds)
	for _, args := range [][]string{{"check"}, {"run-once", "--dry-run"}, {"--now", "run-once"}} {
		h := human(t, append([]string{"--config", cfg}, args...)...)
		if all := h.stdout + h.stderr; h.code != 0 || strings.Contains(all, "no matching pools") || strings.Contains(all, "cannot read vdev layout") {
			t.Errorf("%s: %s", args[len(args)-1], h)
		}
	}
	expectPlaces(t, placementPool(t, p, ds, mp), map[string]place{"a.bin": onHDD})
	if _, err := os.Stat(dir + "/x1"); err != nil {
		t.Fatal(err)
	}
}

// loopDev attaches image as a loop device (with its partitions) and
// detaches it when the test ends; img with part gets an MBR partition
// table with one partition first, and the partition is returned.
func loopDev(t *testing.T, img string, part bool) string {
	t.Helper()
	run(t, "truncate", "-s", "300M", img)
	if part {
		e := make([]byte, 66)
		e[4] = 0x83                                          // Linux
		binary.LittleEndian.PutUint32(e[8:], 2048)           // first sector
		binary.LittleEndian.PutUint32(e[12:], 300*2048-2048) // sectors
		e[64], e[65] = 0x55, 0xaa
		f, err := os.OpenFile(img, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteAt(e, 446)
		if err := errors.Join(err, f.Close()); err != nil {
			t.Fatal(err)
		}
	}
	dev := strings.TrimSpace(run(t, "losetup", "-f", "-P", "--show", img))
	t.Cleanup(func() { exec.Command("losetup", "-d", dev).Run() })
	run(t, "udevadm", "settle", "-t", "10")
	if part {
		dev += "p1"
	}
	return dev
}

// A leaf path that is gone while the pool stays imported (here a
// symlink the pool was imported through; in real life a /dev/sdX or
// by-id link that changed): zdb is retried with the device udev records
// for the leaf's vdev GUID (a partition here), the runs warn with the fix
// and still move. A file vdev renamed (udev knows nothing of it) is an
// error with the fix: nothing is searched.
func TestZdbLeafRenamed(t *testing.T) {
	t.Parallel()
	p := throwawayPrefix + "zdbmv"
	assertThrowaway(t, p)
	dir := "/var/tmp/" + p
	destroyPool(t, p)
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir+"/links", 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	h1, s1, s2 := loopDev(t, dir+"/h1", true), loopDev(t, dir+"/s1", false), loopDev(t, dir+"/s2", false)
	t.Cleanup(func() { destroyPool(t, p) })
	for name, dev := range map[string]string{"h1": h1, "s1": s1, "s2": s2} {
		if err := os.Symlink(dev, dir+"/links/"+name); err != nil {
			t.Fatal(err)
		}
	}
	run(t, "zpool", "create", "-f", "-o", "ashift=12", "-m", dir+"/mnt", p, h1, "special", "mirror", s1, s2)
	run(t, "zpool", "export", p)
	run(t, "zpool", "import", "-d", dir+"/links", p)
	ds := mkds(t, p+"/ds")
	mp := dir + "/mnt/ds"
	writeRandom(t, mp+"/a.bin", 4*MiB)
	run(t, "zpool", "sync", p)
	if err := os.Remove(dir + "/links/h1"); err != nil {
		t.Fatal(err)
	}
	cfg := writeConfig(t, "name: "+ds)
	for _, args := range [][]string{{"check"}, {"--now", "run-once"}} {
		h := human(t, append([]string{"--config", cfg}, args...)...)
		all := h.stdout + h.stderr
		if h.code != 0 || !strings.Contains(all, zfs.LeafMissingMsg) || !strings.Contains(all, p+": "+zfs.LeafMissingMsg+": "+dir+"/links/h1 → "+h1+"\n") ||
			!strings.Contains(all, "zpool import -d /dev/disk/by-id") {
			t.Errorf("%s: %s", args[len(args)-1], h)
		}
	}
	expectPlaces(t, placementPool(t, p, ds, mp), map[string]place{"a.bin": onHDD})

	// File vdevs: udev has no record, an error with the fix.
	fp := testPool(t, "zdbmvf", 12, "h1", "h2", "special", "mirror", "s1", "s2")
	fdir := "/var/tmp/" + fp
	fds := mkds(t, fp+"/ds")
	if err := os.Rename(fdir+"/h2", fdir+"/h2.moved"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Rename(fdir+"/h2.moved", fdir+"/h2") })
	fcfg := writeConfig(t, "name: "+fds)
	for _, args := range [][]string{{"check"}, {"--now", "run-once"}} {
		h := human(t, append([]string{"--config", fcfg}, args...)...)
		all := h.stdout + h.stderr
		if h.code != 1 || strings.Contains(all, zfs.LeafMissingMsg) || !strings.Contains(all, fdir+"/h2") {
			t.Errorf("file vdev %s: %s", args[len(args)-1], h)
		}
		if args[0] == "check" && !strings.Contains(all, "zpool import -d /dev/disk/by-id") {
			t.Errorf("check without the fix: %s", h)
		}
	}
}
