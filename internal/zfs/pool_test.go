package zfs

import (
	"strings"
	"testing"
)

// Width, leaves and parity of the top-level vdevs (special vdev advisor).
func TestStatusLeaves(t *testing.T) {
	vs, err := ParseStatusJSON([]byte(testdata(t, "zpool-status-j.json")), "tiertest")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vs {
		switch v.Class {
		case "special":
			if v.Width != 2 || strings.Join(v.Leaves, ",") != "/var/tmp/tiertest/ssd1.img,/var/tmp/tiertest/ssd2.img" || v.Parity() != 1 {
				t.Errorf("special: %+v parity %d", v, v.Parity())
			}
		case "normal":
			if v.Width != 0 || strings.Join(v.Leaves, ",") != "/var/tmp/tiertest/hdd1.img" || v.Parity() != 0 {
				t.Errorf("data: %+v", v)
			}
		}
	}
	vs, err = ParseStatusJSON([]byte(testdata(t, "zpool-status-raidz2.json")), "tiertest-fixrz")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vs {
		if v.Class == "normal" && (v.Width != 6 || len(v.Leaves) != 6 || v.Parity() != 2) {
			t.Errorf("raidz2: %+v parity %d", v, v.Parity())
		}
	}
	for name, want := range map[string]int{"raidz1-0": 1, "raidz3-1": 3, "draid2:4d:7c:1s-0": 2} {
		typ := "raidz"
		if strings.HasPrefix(name, "draid") {
			typ = "draid"
		}
		if p := (TopVdev{Name: name, Type: typ}).Parity(); p != want {
			t.Errorf("%s: parity %d", name, p)
		}
	}
}
