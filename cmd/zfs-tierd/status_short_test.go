package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/zfs"
)

// shortCfg has datasets on tank and fast.
func shortCfg(t *testing.T) *config.Config {
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/data\n  - name: fast/vm\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir()
	return cfg
}

func runShort(t *testing.T, cfg *config.Config, src statusSources, now time.Time) (string, string, int) {
	t.Helper()
	var out, logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	code := statusShortWith(context.Background(), log, &out, cfg, src, now)
	return out.String(), logs.String(), code
}

// One line per pool: the fill, the last run, the next window.
func TestStatusShort(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cfg := shortCfg(t)
	r := runlog.Run{Kind: runlog.KindNight, Started: now.Add(-10 * time.Hour), Ended: now.Add(-9 * time.Hour),
		Result: runlog.ResultOK, Files: 12, Bytes: 41 * gib}
	if err := runlog.Append(cfg.StateDir, r, now); err != nil {
		t.Fatal(err)
	}
	src := fakeSources()
	src.space = func(_ context.Context, pool string) (poolSpace, error) {
		if pool == "fast" {
			return poolSpace{ssd: mover.Special{Size: 100 * gib, Alloc: 62 * gib}, hddUsed: 200 * gib, hddSize: 1000 * gib}, nil
		}
		return poolSpace{ssd: mover.Special{Size: 100 * gib, Alloc: 30 * gib}, hddUsed: 200 * gib, hddSize: 1000 * gib}, nil
	}
	src.systemd = func(context.Context) (map[string]string, error) {
		return parseShow([]byte("LoadState=loaded\nActiveState=active\nStatusText=idle, next run 02:00\n")), nil
	}
	got, logs, code := runShort(t, cfg, src, now)
	want := "tank: SSD 30%, HDDs 20%, last run ok 41G, next Thu 17 Dec 02:00\n" +
		"fast: SSD 62%, HDDs 20%, last run ok 41G, next Thu 17 Dec 02:00\n"
	if code != 0 || got != want || logs != "" {
		t.Errorf("code %d, got:\n%s\nwant:\n%s\nlogs:\n%s", code, got, want, logs)
	}

	// Inside the window, and with a run in progress.
	in := time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC)
	if got, _, _ := runShort(t, cfg, src, in); got != "tank: SSD 30%, HDDs 20%, last run ok 41G, in the schedule until 06:00\n"+
		"fast: SSD 62%, HDDs 20%, last run ok 41G, in the schedule until 06:00\n" {
		t.Errorf("in the schedule:\n%s", got)
	}
	src.holder = func(p string) (int, bool) { return 42, p == src.lockPath }
	if got, _, _ := runShort(t, cfg, src, in); got != "tank: SSD 30%, HDDs 20%, last run ok 41G, run in progress\n"+
		"fast: SSD 62%, HDDs 20%, last run ok 41G, run in progress\n" {
		t.Errorf("run in progress:\n%s", got)
	}
}

// Trouble shows as words on the line of its pool.
func TestStatusShortTrouble(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cfg := shortCfg(t)
	day := 24 * time.Hour
	err := emergency.Update(emergency.Path(cfg.StateDir), now, func(s *emergency.State) {
		// fast: nothing left of its 100 GiB after the nightly runs.
		for i := range 3 {
			night := now.Add(time.Duration(i-3) * day)
			s.AddSample("fast", emergency.Sample{Time: night.Add(-time.Hour), When: emergency.SampleBefore, Alloc: 100 * gib, Limit: 100 * gib})
			s.AddSample("fast", emergency.Sample{Time: night, When: emergency.SampleAfter, Alloc: 100 * gib, Limit: 100 * gib})
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	r := runlog.Run{Kind: runlog.KindNight, Started: now.Add(-10 * time.Hour), Ended: now.Add(-9 * time.Hour),
		Result: runlog.ResultFailed, Errors: 3}
	if err := runlog.Append(cfg.StateDir, r, now); err != nil {
		t.Fatal(err)
	}
	src := fakeSources()
	src.space = func(_ context.Context, pool string) (poolSpace, error) {
		if pool == "fast" {
			return poolSpace{ssd: mover.Special{Size: 100 * gib, Alloc: 97 * gib}, hddUsed: 200 * gib, hddSize: 1000 * gib}, nil
		}
		return poolSpace{ssd: mover.Special{Size: 100 * gib, Alloc: 30 * gib}, hddUsed: 200 * gib, hddSize: 1000 * gib}, nil
	}
	src.systemd = func(context.Context) (map[string]string, error) {
		return parseShow([]byte("LoadState=loaded\nActiveState=failed\nStatusText=\n")), nil
	}
	src.windows = func(context.Context) ([]zfs.OpenWindow, error) { return []zfs.OpenWindow{{Dataset: "tank/data"}}, nil }
	src.markers = func(_ context.Context, pool string) ([]zfs.Marked, error) {
		if pool == "fast" {
			return []zfs.Marked{{Dataset: "fast/vm/child"}}, nil
		}
		return nil, nil
	}
	got, _, code := runShort(t, cfg, src, now)
	want := "tank: SSD 30%, HDDs 20%, last run failed, daemon failed, open window\n" +
		"fast: SSD 97%, full, HDDs 20%, last run failed, daemon failed, correction marker\n"
	if code != 0 || got != want {
		t.Errorf("code %d, got:\n%s\nwant:\n%s", code, got, want)
	}
}

// A state file that cannot be read: the lines say so, exit 1 as status.
func TestStatusShortUnreadableState(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cfg := shortCfg(t)
	if err := os.Mkdir(runlog.Path(cfg.StateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	src := fakeSources()
	src.space = func(_ context.Context, pool string) (poolSpace, error) {
		if pool == "fast" {
			return poolSpace{ssd: mover.Special{}, hddUsed: 200 * gib, hddSize: 1000 * gib}, nil
		}
		return poolSpace{ssd: mover.Special{Size: 100 * gib, Alloc: 30 * gib}, hddUsed: 200 * gib, hddSize: 1000 * gib}, nil
	}
	src.systemd = func(context.Context) (map[string]string, error) {
		return parseShow([]byte("LoadState=loaded\nActiveState=inactive\nStatusText=\n")), nil
	}
	got, logs, code := runShort(t, cfg, src, now)
	want := "tank: SSD 30%, HDDs 20%, no run yet, daemon not running, state unreadable\n" +
		"fast: no SSD, HDDs 20%, no run yet, daemon not running, state unreadable\n"
	if code != 1 || got != want || !strings.Contains(logs, `msg="cannot read the state"`) {
		t.Errorf("code %d, got:\n%s\nwant:\n%s\nlogs:\n%s", code, got, want, logs)
	}
}

// --short excludes the flags that do not change its line.
func TestStatusShortFlags(t *testing.T) {
	if o, code, done, _, _ := parse("status", "--short"); done || code != 0 || !o.short {
		t.Errorf("--short: done %v code %d short %v", done, code, o.short)
	}
	for _, tc := range []struct {
		args []string
		msg  string
	}{
		{[]string{"status", "--short", "--days", "7"}, "zfs-tierd: --short and --days exclude each other: drop one\n"},
		{[]string{"status", "-v", "--short"}, "zfs-tierd: --short and -v exclude each other: drop one\n"},
		{[]string{"status", "--short", "--verbose"}, "zfs-tierd: --short and --verbose exclude each other: drop one\n"},
		{[]string{"status", "--short", "--json"}, "zfs-tierd: --short and --json exclude each other: drop one\n"},
	} {
		_, code, done, _, errs := parse(tc.args...)
		if !done || code != 2 || !strings.HasPrefix(errs, tc.msg) {
			t.Errorf("%v: done %v code %d:\n%s", tc.args, done, code, errs)
		}
	}
}

// An unfinished night shows on its pool only.
func TestStatusShortNight(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	si := &statusInfo{now: now, nextWindow: now.Add(14 * time.Hour), daemon: daemonState{running: true, pid: 7},
		night: []string{"fast"}, pools: []poolStatus{
			{pool: "tank", sp: mover.Special{Size: 100 * gib, Alloc: 30 * gib}},
			{pool: "fast", sp: mover.Special{Size: 100 * gib, Alloc: 50 * gib}},
		}}
	got := strings.Join(si.shortLines(), "\n")
	want := "tank: SSD 30%, no run yet, next Thu 17 Dec 02:00\n" +
		"fast: SSD 50%, no run yet, next Thu 17 Dec 02:00, unfinished night"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
