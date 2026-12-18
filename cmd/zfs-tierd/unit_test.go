package main

import (
	"bufio"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/caps"
	"zfs-tierd/internal/zfs"
)

// TestShippedUnitHardening: the shipped unit must not hide what the
// daemon has to see or block what it does. ProtectSystem, ProtectHome,
// PrivateTmp and PrivateDevices hide or freeze pool mounts and
// /dev/zfs; ProtectProc and ProcSubset hide the running zfs send
// processes, /proc/sys (leases-enable) and /proc/fs/nfsd;
// RestrictSUIDSGID makes openat2 fail (ENOSYS), so every file looks
// changed and nothing moves. CapabilityBoundingSet must be the set the
// program keeps itself (caps.Needed): without CAP_LEASE the open-file
// probe is blind, without CAP_SYS_PTRACE a running zfs send is not seen.
// The metrics endpoint needs IP sockets, not a private network, while
// only localhost may connect by default.
func TestShippedUnitHardening(t *testing.T) {
	f, err := os.Open("../../deploy/zfs-tierd.service")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	forbidden := []string{"ProtectSystem", "ProtectHome", "PrivateTmp", "PrivateDevices",
		"ProtectKernelTunables", "ProtectProc", "ProcSubset", "RestrictSUIDSGID", "AmbientCapabilities", "PrivateNetwork"}
	var bounding []string
	values := map[string]string{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, ";") {
			continue
		}
		key, val, _ := strings.Cut(l, "=")
		key = strings.TrimSpace(key)
		if slices.Contains(forbidden, key) {
			t.Errorf("line %d: %s", n, l)
		}
		if key == "CapabilityBoundingSet" {
			bounding = append(bounding, strings.Fields(val)...)
		}
		values[key] = strings.TrimSpace(val)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, c := range caps.Needed {
		want = append(want, c.Name)
	}
	slices.Sort(bounding)
	slices.Sort(want)
	if !slices.Equal(bounding, want) {
		t.Errorf("CapabilityBoundingSet=%s, want %s (caps.Needed)", strings.Join(bounding, " "), strings.Join(want, " "))
	}
	// The start waits for the recover before readiness; a start timeout
	// fails the unit and releases smbd, NFS and guests early.
	if d := unitSpan(t, values["TimeoutStartSec"]); d <= recoverTimeout+zfs.KillDelay {
		t.Errorf("TimeoutStartSec=%s, want more than the recover before readiness (%s)", values["TimeoutStartSec"], recoverTimeout+zfs.KillDelay)
	}
	if d := unitSpan(t, values["TimeoutStopSec"]); d <= stopTimeout {
		t.Errorf("TimeoutStopSec=%s, want more than stopTimeout (%s)", values["TimeoutStopSec"], stopTimeout)
	}
	fams := strings.Fields(values["RestrictAddressFamilies"])
	slices.Sort(fams)
	if want := []string{"AF_INET", "AF_INET6", "AF_NETLINK", "AF_UNIX"}; !slices.Equal(fams, want) {
		t.Errorf("RestrictAddressFamilies=%s, want %s", values["RestrictAddressFamilies"], strings.Join(want, " "))
	}
	if values["IPAddressDeny"] != "any" || values["IPAddressAllow"] != "localhost" {
		t.Errorf("IPAddressDeny=%q IPAddressAllow=%q, want any and localhost", values["IPAddressDeny"], values["IPAddressAllow"])
	}
	// SIGTERM to the daemon only: a child killed by systemd first would
	// be reported as a failed rewrite.
	if values["KillMode"] != "mixed" {
		t.Errorf("KillMode=%q, want mixed", values["KillMode"])
	}
}

// unitSpan parses a systemd time span such as "4min", "90s" or "1min 30s".
func unitSpan(t *testing.T, s string) time.Duration {
	t.Helper()
	units := map[string]time.Duration{"": time.Second, "s": time.Second, "sec": time.Second,
		"m": time.Minute, "min": time.Minute, "h": time.Hour}
	var d time.Duration
	parts := regexp.MustCompile(`(\d+)\s*([a-z]*)`).FindAllStringSubmatch(s, -1)
	if len(parts) == 0 {
		t.Fatalf("time span %q: unset or not understood", s)
	}
	for _, p := range parts {
		n, _ := strconv.Atoi(p[1])
		u, ok := units[p[2]]
		if !ok {
			t.Fatalf("time span %q: unit %q not understood", s, p[2])
		}
		d += time.Duration(n) * u
	}
	return d
}
