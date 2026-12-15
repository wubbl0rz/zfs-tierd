package zfs

import (
	"slices"
	"testing"
)

func TestInTree(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		want      bool
	}{
		{"tank/data", "local", true}, // the root itself
		{"tank/data/a", "inherited from tank/data", true},
		{"tank/data/a/b", "inherited from tank/data", true}, // through an inheriting child
		{"tank/data/a", "inherited from tank", true},        // root inherits too: no local in between
		{"tank/data/a", "default", true},
		{"tank/data/a", "local", false}, // opt-out or own tree
		{"tank/data/a", "received", false},
		{"tank/data/a/b", "inherited from tank/data/a", false}, // below an opted-out child
		{"tank/database", "inherited from tank", false},        // name prefix, not a child
		{"tank/other", "inherited from tank", false},
	} {
		if got := InTree("tank/data", tc.name, tc.src); got != tc.want {
			t.Errorf("%s (%s): %v", tc.name, tc.src, got)
		}
	}
}

func TestBuildTree(t *testing.T) {
	p := func(typ, ssb, src string) map[string]Prop {
		return map[string]Prop{"type": {Value: typ}, PropSpecialSmallBlocks: {Value: ssb, Source: src}}
	}
	names := []string{"tank/data", "tank/data/a", "tank/data/own", "tank/data/own/x", "tank/data/vm", "tank/data/a/b"}
	props := map[string]map[string]Prop{
		"tank/data":       p("filesystem", "1048576", "local"),
		"tank/data/a":     p("filesystem", "1048576", "inherited from tank/data"),
		"tank/data/own":   p("filesystem", "0", "local"),
		"tank/data/own/x": p("filesystem", "0", "inherited from tank/data/own"),
		"tank/data/vm":    p("volume", "1048576", "inherited from tank/data"),
		"tank/data/a/b":   p("filesystem", "1048576", "inherited from tank/data"),
	}
	tr := BuildTree("tank/data", names, props)
	var fs, vs []string
	for _, n := range tr.Filesystems {
		fs = append(fs, n.Name)
	}
	for _, n := range tr.Volumes {
		vs = append(vs, n.Name)
	}
	if !slices.Equal(fs, []string{"tank/data", "tank/data/a", "tank/data/a/b"}) || !slices.Equal(vs, []string{"tank/data/vm"}) {
		t.Fatalf("filesystems %v volumes %v", fs, vs)
	}
	if got := tr.Overlap([]string{"tank/data", "tank/data/a", "tank/data/own", "tank/media"}); !slices.Equal(got, []string{"tank/data/a"}) {
		t.Errorf("overlap %v", got)
	}
	if got := InsideOf("tank/data/a", "inherited from tank/data", []string{"tank/data", "tank/data/a", "tank"}); !slices.Equal(got, []string{"tank/data"}) {
		t.Errorf("inside of %v", got)
	}
}
