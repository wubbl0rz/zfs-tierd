package ssd

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The fixtures follow the JSON of smartmontools 7.x and nvme-cli 2.x
// (field names of their documentation and source; values made up).
func TestParseSmartctl(t *testing.T) {
	for _, c := range []struct {
		file           string
		proto, model   string
		pct            int
		written, hours uint64
	}{
		{"smartctl-nvme.json", "NVMe", "Samsung SSD 980 PRO 1TB", 4, 78125000 * 512000, 17520},
		// No device statistics: Wear_Leveling_Count 88 → 12 % used.
		{"smartctl-sata.json", "ATA", "Samsung SSD 870 EVO 500GB", 12, 117187500000 * 512, 13140},
		// Device statistics page 7 wins over the vendor attribute 233.
		{"smartctl-sata-devstat.json", "ATA", "INTEL SSDSC2KB480G8", 3, 20000000000 * 512, 26280},
	} {
		w, err := ParseSmartctl(fixture(t, c.file))
		if err != nil {
			t.Fatal(c.file, err)
		}
		if w.Protocol != c.proto || w.Model != c.model || w.PercentUsed != c.pct || w.Written != c.written || w.PowerOnHours != c.hours {
			t.Errorf("%s: %+v", c.file, w)
		}
	}
	if _, err := ParseSmartctl([]byte("not json")); err == nil {
		t.Error("no error for bad JSON")
	}
	if smartctlUsable(fixture(t, "smartctl-virtual.json")) {
		t.Error("virtual disk usable")
	}
	if !smartctlUsable(fixture(t, "smartctl-sata.json")) {
		t.Error("exit status 4 (SMART state bits) not usable")
	}
}

func TestParseNvme(t *testing.T) {
	w, err := ParseNvmeSmartLog(fixture(t, "nvme-smart-log.json"))
	if err != nil {
		t.Fatal(err)
	}
	if w.PercentUsed != 4 || w.Written != 78125000*512000 || w.PowerOnHours != 17520 || w.Protocol != "NVMe" {
		t.Errorf("%+v", w)
	}
	w, err = ParseNvmeSmartLog([]byte(`{"percentage_used":7}`))
	if err != nil || w.PercentUsed != 7 || w.Written != 0 {
		t.Errorf("percentage_used: %+v %v", w, err)
	}
	m, vwc, err := ParseNvmeIDCtrl(fixture(t, "nvme-id-ctrl.json"))
	if err != nil || m != "Samsung SSD 980 PRO 1TB" || vwc == nil || !*vwc {
		t.Errorf("id-ctrl: %q %v %v", m, vwc, err)
	}
	_, vwc, _ = ParseNvmeIDCtrl([]byte(`{"mn":"x","vwc":6}`))
	if vwc == nil || *vwc {
		t.Errorf("vwc 6 (bit 0 clear): %v", vwc)
	}
	_, vwc, _ = ParseNvmeIDCtrl([]byte(`{"mn":"x"}`))
	if vwc != nil {
		t.Error("vwc missing: not nil")
	}
}

func TestYearsLeft(t *testing.T) {
	w := Wear{PercentUsed: 4, Written: 40e12, PowerOnHours: 17520}
	near := func(a, b float64) bool { return math.Abs(a-b) < 0.05 }
	if y, b, ok := YearsLeft(w, 100e9); !ok || b != BasisWrites || !near(y, 26.3) {
		t.Errorf("100 GB/day: %v %q %v", y, b, ok)
	}
	if y, _, ok := YearsLeft(w, 1e12); !ok || !near(y, 2.63) {
		t.Errorf("1 TB/day: %v %v", y, ok)
	}
	if y, b, ok := YearsLeft(w, 0); !ok || b != BasisAge || !near(y, 47.97) {
		t.Errorf("by age: %v %q %v", y, b, ok)
	}
	for _, w := range []Wear{{PercentUsed: -1}, {PercentUsed: 0, Written: 1e12, PowerOnHours: 9000}, {PercentUsed: 3, PowerOnHours: 100}} {
		// Unknown, 0 % (too early), no written bytes and too few hours.
		if _, _, ok := YearsLeft(w, 1e9); ok {
			t.Errorf("%+v: projected", w)
		}
	}
	if y, b, ok := YearsLeft(Wear{PercentUsed: 101}, 0); !ok || y != 0 || b != BasisWornOut {
		t.Errorf("worn out: %v %q %v", y, b, ok)
	}
}

func TestParseIostat(t *testing.T) {
	out := "tiertest\t11919360\t12067676160\t0\t6\t77003\t707088\n" +
		"/var/tmp/tiertest/hdd1.img\t0\t8053063680\t0\t1\t73340\t265502\n\n" +
		"mirror-1\t11919360\t4014612480\t0\t5\t3663\t441586\n" +
		"/var/tmp/tiertest/ssd1.img\t0\t0\t0\t2\t1907\t220793\n" +
		"/dev/disk/by-id/nvme-X-part1\t0\t0\t0\t2\t1756\t1000\n"
	m := ParseIostat([]byte(out))
	if len(m) != 3 || m["/var/tmp/tiertest/ssd1.img"] != 220793 || m["/dev/disk/by-id/nvme-X-part1"] != 1000 {
		t.Errorf("%v", m)
	}
}

// A fake /sys/class/block: a partition resolves to its disk, a
// device-mapper device to the disks below it.
func TestDisks(t *testing.T) {
	root := t.TempDir()
	devs := filepath.Join(root, "devices")
	mk := func(p string) {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mk(filepath.Join(devs, "nvme0n1", "nvme0n1p1"))
	if err := os.WriteFile(filepath.Join(devs, "nvme0n1", "nvme0n1p1", "partition"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mk(filepath.Join(devs, "sda"))
	mk(filepath.Join(devs, "dm-0", "slaves", "nvme0n1p1"))
	mk(filepath.Join(devs, "dm-0", "slaves", "sda"))
	sys := filepath.Join(root, "class")
	mk(sys)
	for name, target := range map[string]string{"nvme0n1p1": "nvme0n1/nvme0n1p1", "nvme0n1": "nvme0n1", "sda": "sda", "dm-0": "dm-0"} {
		if err := os.Symlink(filepath.Join(devs, target), filepath.Join(sys, name)); err != nil {
			t.Fatal(err)
		}
	}
	r := &Reader{SysBlock: sys}
	for name, want := range map[string]string{"nvme0n1p1": "/dev/nvme0n1", "sda": "/dev/sda", "dm-0": "/dev/nvme0n1,/dev/sda"} {
		var out []string
		r.disks(name, &out, 0)
		if strings.Join(out, ",") != want {
			t.Errorf("%s: %v, want %s", name, out, want)
		}
	}
	if d := r.WholeDisks(filepath.Join(root, "no-such")); d != nil {
		t.Errorf("missing path: %v", d)
	}
	f := filepath.Join(root, "file.img")
	os.WriteFile(f, nil, 0o644)
	if d := r.WholeDisks(f); d != nil {
		t.Errorf("file vdev: %v", d)
	}
}

type fakeRun map[string][]byte

func (f fakeRun) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	k := filepath.Base(name) + " " + strings.Join(args, " ")
	out, ok := f[k]
	if !ok {
		return nil, errors.New("unexpected: " + k)
	}
	if strings.Contains(string(out), `"exit_status": 4`) || strings.Contains(string(out), `"exit_status": 2`) {
		return out, errors.New("exit status")
	}
	return out, nil
}

func tools(names ...string) func(string) (string, error) {
	return func(n string) (string, error) {
		for _, x := range names {
			if x == n {
				return "/usr/sbin/" + n, nil
			}
		}
		return "", exec.ErrNotFound
	}
}

func TestRead(t *testing.T) {
	ctx := context.Background()
	f := fakeRun{
		"smartctl -j -a /dev/nvme0n1":         fixture(t, "smartctl-nvme.json"),
		"smartctl -j -a /dev/sda":             fixture(t, "smartctl-sata.json"),
		"smartctl -j -a /dev/vda":             fixture(t, "smartctl-virtual.json"),
		"nvme smart-log -o json /dev/nvme0n1": fixture(t, "nvme-smart-log.json"),
		"nvme id-ctrl -o json /dev/nvme0n1":   fixture(t, "nvme-id-ctrl.json"),
	}
	// smartctl and nvme-cli: the wear from smartctl, the cache from id-ctrl.
	r := &Reader{R: f, LookPath: tools("smartctl", "nvme")}
	w, err := r.Read(ctx, "/dev/nvme0n1")
	if err != nil || w.Source != "smartctl" || w.PercentUsed != 4 || w.VolatileCache == nil || !*w.VolatileCache {
		t.Errorf("both: %+v %v", w, err)
	}
	// nvme-cli only.
	r = &Reader{R: f, LookPath: tools("nvme")}
	w, err = r.Read(ctx, "/dev/nvme0n1")
	if err != nil || w.Source != "nvme" || w.PercentUsed != 4 || w.Model != "Samsung SSD 980 PRO 1TB" || w.Device != "/dev/nvme0n1" {
		t.Errorf("nvme only: %+v %v", w, err)
	}
	// SATA with SMART status bits in the exit code.
	r = &Reader{R: f, LookPath: tools("smartctl", "nvme")}
	w, err = r.Read(ctx, "/dev/sda")
	if err != nil || w.PercentUsed != 12 || w.VolatileCache != nil {
		t.Errorf("sata: %+v %v", w, err)
	}
	if _, err := r.Read(ctx, "/dev/vda"); err == nil {
		t.Error("virtual disk: no error")
	}
	r = &Reader{R: f, LookPath: tools()}
	if _, err := r.Read(ctx, "/dev/sda"); !errors.Is(err, ErrNoTool) || r.HaveTool() {
		t.Errorf("no tool: %v", err)
	}
}
