package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// privateRef matches references to the maintainer's notes, which are not
// part of this repository: a reader of the code can't follow them.
var privateRef = regexp.MustCompile(`docs/(SPEC|TODO|UPGRADE|EDGE-CASES)\.md|` +
	`docs/(notes|dev)/|\bSPEC(\.md)? ?[0-9]|` +
	`RACE-19368|LEASE-OPENERS|REVIEW-20|CHAOS-20|SECURITY-AUDIT|PROXMOX-TEST|` +
	`ZDB-(MEMORY|PARSING|ALTERNATIVES)|EDGE-CASES|` +
	`(?i:edge cases? E[0-9]|review 20[0-9]{2}-|security audit|chaos test|decision 20[0-9]{2}-)`)

// edgeCaseID matches an edge case number of those notes used as a name
// (e25-upgrade.sh, /root/e25, dataset "e11").
var edgeCaseID = regexp.MustCompile("(?:^|[/._\"'`-])[eE][0-9]{1,2}(?:[/._\"'`-]|$)")

// Every tracked file must stand on its own.
func TestNoPrivateRefs(t *testing.T) {
	out, err := exec.Command("git", "-C", "../..", "ls-files", "-z").Output()
	if err != nil {
		t.Skipf("not a git checkout: %v", err)
	}
	self, _ := filepath.Abs("privrefs_test.go")
	for _, name := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if name == ".gitignore" {
			continue
		}
		if m := edgeCaseID.FindString(name); m != "" {
			t.Errorf("%s: file name contains an edge case number %q", name, m)
		}
		path := filepath.Join("../..", name)
		if abs, _ := filepath.Abs(path); abs == self {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.IndexByte(b, 0) >= 0 {
			continue // binary
		}
		for i, line := range strings.Split(string(b), "\n") {
			if m := privateRef.FindString(line); m != "" {
				t.Errorf("%s:%d: reference to private notes %q", name, i+1, m)
			}
			if m := edgeCaseID.FindString(line); m != "" {
				t.Errorf("%s:%d: edge case number used as a name %q", name, i+1, m)
			}
		}
	}
}
