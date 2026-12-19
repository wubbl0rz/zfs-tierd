package config

import (
	"fmt"
	"strings"
	"testing"
)

// Diff names each changed option once, with its values as config
// shows them, and whole dataset entries added or removed; defaults
// written out are no change.
func TestDiff(t *testing.T) {
	parse := func(s string) *Config {
		t.Helper()
		c, err := Parse([]byte(s))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	old := parse(`schedule: "02:00-06:00"
datasets:
  - name: tank/data
  - name: tank/media
`)
	new := parse(`schedule: "02:00-06:00"
batch:
  max_bytes: 512M
metrics:
  listen: 0.0.0.0:9567
datasets:
  - name: tank/new
  - name: tank/data
    rules:
      min_age: 7d
`)
	var got []string
	for _, c := range Diff(old, new) {
		got = append(got, fmt.Sprint(c.Attrs()...))
	}
	want := []string{
		"optionmetrics.listenoldnew0.0.0.0:9567",
		"datasettank/newchangeadded",
		"datasettank/dataoptionrules.min_ageold24hnew7d",
		"datasettank/mediachangeremoved",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("Diff:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if cs := Diff(old, old); len(cs) != 0 {
		t.Errorf("Diff of the same config: %v", cs)
	}
}
