package zfs

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Version is an OpenZFS version (major.minor.patch).
type Version struct {
	Major, Minor, Patch int
	Raw                 string
}

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch) }

// AtLeast reports whether v >= major.minor.
func (v Version) AtLeast(major, minor int) bool {
	return v.Major > major || (v.Major == major && v.Minor >= minor)
}

// AtLeastPatch reports whether v >= o (major.minor.patch).
func (v Version) AtLeastPatch(o Version) bool {
	if v.Major != o.Major {
		return v.Major > o.Major
	}
	if v.Minor != o.Minor {
		return v.Minor > o.Minor
	}
	return v.Patch >= o.Patch
}

// Has reports whether v contains a fix first released in fixed. A zero
// fixed means no release has the fix yet: always false.
func (v Version) Has(fixed Version) bool {
	return fixed.Major != 0 && v.AtLeastPatch(fixed)
}

// Releases that matter for zfs rewrite. The bugs are in the kernel
// module, so the gates compare the module version. A zero Version means
// "in no release yet": set it once a release ships the fix (and Proxmox
// carries it), then the gate opens by itself.
var (
	// MinVersion is the oldest supported OpenZFS (userland and kernel
	// module): the oldest ZFS of the supported platforms Proxmox VE,
	// Debian stable (+backports) and Ubuntu LTS is 2.4.1 (Ubuntu 26.04).
	// No gate distinguishes older versions.
	MinVersion = Version{Major: 2, Minor: 4, Patch: 1}
	// SkipFlagsRelease is the first release whose kernel module accepts
	// the rewrite flags SKIP_SNAPSHOT and SKIP_BRT (zfs rewrite -S, -C;
	// OpenZFS PR #18179; rewrite.CapabilitiesFor).
	SkipFlagsRelease = Version{Major: 2, Minor: 4, Patch: 5}
	// FixEncryptedPhysical: zfs rewrite -P on an encrypted dataset makes
	// the next raw incremental send leave the rewritten blocks out; the
	// replica then fails to mount (issue #19366, fix PR #19601, master
	// only, not in 2.4.5).
	FixEncryptedPhysical = Version{}
	// FixNopwrite: on a dataset with a nopwrite-capable checksum
	// (sha256, sha512, skein, edonr, blake3) and compression, zfs rewrite
	// silently moves nothing (issue #19372, fix PR #19375 open).
	FixNopwrite = Version{}
	// FixDedup: zfs rewrite leaves blocks of a dataset with dedup on
	// where they are (PR #19389 open).
	FixDedup = Version{}
)

// Versions holds the userland and kernel module versions from `zfs version`.
type Versions struct {
	Userland, Kmod Version
}

var versionRe = regexp.MustCompile(`^zfs(-kmod)?-(\d+)\.(\d+)\.(\d+)`)

// ParseVersions parses the output of `zfs version`, e.g.
//
//	zfs-2.4.1-1ubuntu5.1
//	zfs-kmod-2.4.1-1ubuntu5.1
func ParseVersions(out string) (Versions, error) {
	var vs Versions
	var haveUser, haveKmod bool
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		m := versionRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		v := Version{Raw: line}
		v.Major, _ = strconv.Atoi(m[2])
		v.Minor, _ = strconv.Atoi(m[3])
		v.Patch, _ = strconv.Atoi(m[4])
		if m[1] == "" {
			vs.Userland, haveUser = v, true
		} else {
			vs.Kmod, haveKmod = v, true
		}
	}
	if !haveUser || !haveKmod {
		return vs, fmt.Errorf("unexpected `zfs version` output: %q", out)
	}
	return vs, nil
}

// Versions runs `zfs version` (c.Known if set).
func (c *Client) Versions(ctx context.Context) (Versions, error) {
	if c.Known != nil {
		return *c.Known, nil
	}
	out, err := c.R.Run(ctx, "zfs", "version")
	if err != nil {
		return Versions{}, err
	}
	return ParseVersions(string(out))
}

// Range is a byte range of a file.
type Range struct {
	Offset, Length uint64
}
