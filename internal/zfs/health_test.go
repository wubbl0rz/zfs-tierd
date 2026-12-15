package zfs_test

import (
	"context"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	. "zfs-tierd/internal/zfs"
)

func health(t *testing.T, file string) *PoolHealth {
	t.Helper()
	pool := map[string]string{"zpool-status-j.json": "tiertest", "zpool-status-checkpoint.json": "tiertest-x",
		"zpool-status-removing.json": "tiertest-x", "zpool-status-removed.json": "tiertest-x",
		"zpool-status-raidz-expand.json": "tiertest-y"}[file]
	if pool == "" {
		pool = "tiertest-scrub"
	}
	h, err := ParsePoolHealth(readTestdata(t, file), pool)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// The JSON files were recorded on ZFS 2.4.4 (2026-12-04) on a throwaway
// pool: scrub and resilver held with zfs_scan_suspend_progress=1,
// degraded by zpool offline, checksum errors by overwriting one side of
// the mirror and scrubbing.
func TestParsePoolHealth(t *testing.T) {
	for file, want := range map[string]struct {
		state, scan, problem string
		paused               bool
		errors               uint64
	}{
		"zpool-status-j.json":             {"ONLINE", "", "", false, 0},
		"zpool-status-scrub-running.json": {"ONLINE", "scrub", "scrub running", false, 0},
		"zpool-status-scrub-paused.json":  {"ONLINE", "", "", true, 0},
		"zpool-status-resilver.json":      {"ONLINE", "resilver", "resilver running", false, 0},
		"zpool-status-degraded.json":      {"DEGRADED", "", "pool DEGRADED", false, 0},
		"zpool-status-cksum.json":         {"ONLINE", "", "", false, 1280},
		// Recorded 2026-12-05: a checkpoint, a zpool remove held with
		// zfs_removal_suspend_progress=1 and after it finished, a RAIDZ
		// expansion held with raidz_expand_max_reflow_bytes.
		"zpool-status-checkpoint.json":   {"ONLINE", "", CheckpointExists, false, 0},
		"zpool-status-removing.json":     {"ONLINE", "", RemovalRunning, false, 0},
		"zpool-status-removed.json":      {"ONLINE", "", "", false, 0},
		"zpool-status-raidz-expand.json": {"ONLINE", "", ExpansionRunning, false, 0},
	} {
		h := health(t, file)
		if h.State != want.state || h.Scan != want.scan || h.ScrubPaused != want.paused || h.Errors() != want.errors || h.Problem() != want.problem {
			t.Errorf("%s: got state %q scan %q paused %v errors %d problem %q", file, h.State, h.Scan, h.ScrubPaused, h.Errors(), h.Problem())
		}
		if h.GUID == 0 || len(h.Vdevs) < 4 {
			t.Errorf("%s: guid %d, %d vdevs", file, h.GUID, len(h.Vdevs))
		}
	}
	if _, err := ParsePoolHealth(readTestdata(t, "zpool-status-cksum.json"), "other"); err == nil {
		t.Fatal("missing pool accepted")
	}
}

func TestNewErrors(t *testing.T) {
	clean := health(t, "zpool-status-scrub-running.json") // same pool, no errors
	bad := health(t, "zpool-status-cksum.json")
	if d := bad.NewErrors(nil); d != nil {
		t.Fatalf("no baseline: %v", d)
	}
	want := []string{"mirror-0/hdd2.img checksum 0→1280"}
	if d := bad.NewErrors(clean); !reflect.DeepEqual(d, want) {
		t.Fatalf("got %v", d)
	}
	if d := bad.NewErrors(bad); d != nil {
		t.Fatalf("unchanged: %v", d)
	}
	if d := clean.NewErrors(bad); d != nil {
		t.Fatalf("cleared: %v", d)
	}
	// Round trip through the state file form.
	if d := bad.NewErrors(clean.Counters().Baseline()); !reflect.DeepEqual(d, want) {
		t.Fatalf("from counters: got %v", d)
	}
	// A recreated pool (other GUID) has no baseline.
	other := clean.Counters()
	other.GUID = "1"
	if d := bad.NewErrors(other.Baseline()); d != nil {
		t.Fatalf("other guid: %v", d)
	}
	// A vdev unknown to the baseline counts from zero; data errors too.
	base := clean.Counters().Baseline()
	delete(base.Vdevs, findGUID(t, bad, "mirror-0/hdd2.img"))
	bad2 := *bad
	bad2.DataErrors = 2
	if d := bad2.NewErrors(base); !reflect.DeepEqual(d, []string{"data errors 0→2", "mirror-0/hdd2.img checksum 0→1280"}) {
		t.Fatalf("got %v", d)
	}
	if l := bad.ErrorList(); !reflect.DeepEqual(l, []string{"mirror-0/hdd2.img checksum 1280"}) {
		t.Fatalf("ErrorList %v", l)
	}
}

func findGUID(t *testing.T, h *PoolHealth, name string) uint64 {
	for g, v := range h.Vdevs {
		if v.Name == name {
			return g
		}
	}
	t.Fatalf("vdev %s not found", name)
	return 0
}

func TestVersionGates(t *testing.T) {
	v := func(a, b, c int) Version { return Version{Major: a, Minor: b, Patch: c} }
	if !v(2, 4, 5).AtLeastPatch(v(2, 4, 5)) || v(2, 4, 4).AtLeastPatch(v(2, 4, 5)) || !v(2, 5, 0).AtLeastPatch(v(2, 4, 5)) || !v(3, 0, 0).AtLeastPatch(v(2, 4, 5)) {
		t.Fatal("AtLeastPatch wrong")
	}
	if v(9, 9, 9).Has(Version{}) {
		t.Fatal("a zero fix version must never count as fixed")
	}
	if !v(2, 5, 0).Has(v(2, 4, 6)) || v(2, 4, 5).Has(v(2, 4, 6)) {
		t.Fatal("Has wrong")
	}
	for name, fix := range map[string]Version{"FixEncryptedPhysical": FixEncryptedPhysical, "FixNopwrite": FixNopwrite, "FixDedup": FixDedup} {
		if fix != (Version{}) {
			t.Errorf("%s is set: re-check the gate and the tests for that release", name)
		}
	}
	if !v(2, 4, 1).AtLeastPatch(MinVersion) || v(2, 4, 0).AtLeastPatch(MinVersion) {
		t.Fatal("MinVersion is not 2.4.1")
	}
}

type sleepRunner struct{ d time.Duration }

func (s sleepRunner) Run(context.Context, string, ...string) ([]byte, error) {
	time.Sleep(s.d)
	return nil, nil
}
func (s sleepRunner) Stream(context.Context, func(io.Reader) error, string, ...string) error {
	time.Sleep(s.d)
	return nil
}

func TestTimedRunner(t *testing.T) {
	var slow []string
	tr := &TimedRunner{R: sleepRunner{20 * time.Millisecond}, Limit: 10 * time.Millisecond,
		OnSlow: func(cmd string, took time.Duration) { slow = append(slow, cmd) }}
	ctx := context.Background()
	_, _ = tr.Run(ctx, "zpool", "sync", "tank")
	_ = tr.Stream(ctx, func(io.Reader) error { return nil }, "zdb", "-dddddd", "tank/a")
	if !reflect.DeepEqual(slow, []string{"zpool sync tank"}) {
		t.Fatalf("got %v", slow)
	}
	tr.Limit = time.Second
	slow = nil
	_, _ = tr.Run(ctx, "zpool", "sync", "tank")
	if slow != nil {
		t.Fatalf("fast command reported: %v", slow)
	}
}

// A SUSPENDED pool is left out of `zfs get` without an error;
// recover must name it, and a configured pool that is not imported.
func TestParseUnreachable(t *testing.T) {
	js := []byte(`{"output_version":{"command":"zpool status"},"pools":{
		"tank":{"name":"tank","state":"ONLINE","pool_guid":1},
		"deg":{"name":"deg","state":"DEGRADED","pool_guid":2},
		"susp":{"name":"susp","state":"SUSPENDED","pool_guid":3},
		"other":{"name":"other","state":"SUSPENDED","pool_guid":4}}}`)
	got, err := ParseUnreachable(js, map[string]bool{"tank": true, "deg": true, "susp": true, "gone": true})
	want := []UnreachablePool{{"gone", NotImported}, {"susp", "SUSPENDED"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v", got, err)
	}
	// All pools (no config): only the imported ones can be named.
	got, err = ParseUnreachable(js, nil)
	want = []UnreachablePool{{"other", "SUSPENDED"}, {"susp", "SUSPENDED"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("all: got %+v, %v", got, err)
	}
	if got, err := ParseUnreachable(readTestdata(t, "zpool-status-j.json"), map[string]bool{"tiertest": true}); err != nil || len(got) != 0 {
		t.Fatalf("healthy: %+v, %v", got, err)
	}
	if got, err := ParseUnreachable([]byte("no pools available\n"), map[string]bool{"tank": true}); err != nil || len(got) != 1 || got[0].State != NotImported {
		t.Fatalf("no pools: %+v, %v", got, err)
	}
	if _, err := ParseUnreachable([]byte("garbage"), nil); err == nil {
		t.Fatal("garbage accepted")
	}
	if m := (UnreachablePool{"susp", "SUSPENDED"}).Msg(); m != "pool susp is SUSPENDED: can't check it for open windows; recover runs again after the pool is back" {
		t.Errorf("msg %q", m)
	}
	if m := (UnreachablePool{"gone", NotImported}).Msg(); !strings.HasPrefix(m, "pool gone is not imported: ") {
		t.Errorf("msg %q", m)
	}
}
