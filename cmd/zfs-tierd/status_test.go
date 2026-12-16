package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

const gib = 1 << 30

// statusCfg is a config with two datasets on tank (one disabled) and a
// state directory.
func statusCfg(t *testing.T) *config.Config {
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/data\n  - name: tank/old\n    enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir()
	return cfg
}

// fakeSources: tank's SSD 100 GiB with 30 GiB used (no reserve), no
// systemd, no locks held, no windows or markers.
func fakeSources() statusSources {
	return statusSources{
		special: func(context.Context, string) (mover.Special, error) {
			return mover.Special{Size: 100 * gib, Alloc: 30 * gib}, nil
		},
		windows:  func(context.Context) ([]zfs.OpenWindow, error) { return nil, nil },
		markers:  func(context.Context, string) ([]zfs.Marked, error) { return nil, nil },
		systemd:  func(context.Context) (map[string]string, error) { return nil, errors.New("no systemd") },
		holder:   func(string) (int, bool) { return 0, false },
		lockPath: "/run/zfs-tierd.lock",
	}
}

func runStatus(t *testing.T, cfg *config.Config, src statusSources, days int, now time.Time) (string, int) {
	t.Helper()
	return runStatusV(t, cfg, src, days, false, now)
}

func runStatusV(t *testing.T, cfg *config.Config, src statusSources, days int, verbose bool, now time.Time) (string, int) {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	code := statusWith(context.Background(), log, ui.New(&buf, &buf, false, false, false), cfg, src, days, verbose, now)
	return buf.String(), code
}

// A fresh installation without the unit: the fill, how many nights the
// forecast still needs, and one line that no run is recorded.
func TestStatusFresh(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	src := fakeSources()
	src.systemd = func(context.Context) (map[string]string, error) {
		return parseShow([]byte("LoadState=not-found\nActiveState=inactive\nStatusText=\n")), nil
	}
	got, code := runStatus(t, statusCfg(t), src, 0, now)
	want := `POOL  SSD FILL              WRITES/DAY            ROOM        SSD FULL  EMERGENCY RUNS (7D)
tank  30% of 100.0 GiB  after 2 nights  after 2 nights  after 3 nights  none

last run:  no run recorded yet
daemon:    not running (no zfs-tierd.service; see the install guide)
schedule:  02:00-06:00, next window Wed 16 Dec 02:00
datasets:  2 (1 disabled)
`
	if code != 0 || got != want {
		t.Errorf("code %d, got:\n%s\nwant:\n%s", code, got, want)
	}
	// A date in another year shows the year.
	got, _ = runStatus(t, statusCfg(t), fakeSources(), 0, time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
	if want := "next window Fri 1 Jan 2027 02:00\n"; !strings.Contains(got, want) {
		t.Errorf("new year: got\n%s\nwant %q", got, want)
	}
}

// After a few nights: the forecast from the fill samples, the emergency
// runs, the last run and with --days one row per run.
func TestStatusRuns(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	day := 24 * time.Hour
	err := emergency.Update(emergency.Path(cfg.StateDir), now, func(s *emergency.State) {
		// After the nights 40, 45, 50 GiB of 100; 10 GiB written by day.
		for i, a := range []uint64{40, 45, 50} {
			night := now.Add(time.Duration(i-3) * day)
			s.AddSample("tank", emergency.Sample{Time: night.Add(-time.Minute), When: emergency.SampleBefore, Alloc: (a + 10) * gib, Limit: 100 * gib})
			s.AddSample("tank", emergency.Sample{Time: night, When: emergency.SampleAfter, Alloc: a * gib, Limit: 100 * gib})
		}
		s.Runs = append(s.Runs, emergency.Run{Pool: "tank", Started: now.Add(-2 * time.Hour), Outcome: emergency.OutcomeDone})
		s.Runs = append(s.Runs, emergency.Run{Pool: "tank", Started: now.Add(-10 * day), Outcome: emergency.OutcomeDone})
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []runlog.Run{
		{Kind: runlog.KindNight, Started: now.Add(-9 * day), Ended: now.Add(-9 * day).Add(time.Hour), Result: runlog.ResultOK, Files: 1},
		{Kind: runlog.KindNight, Started: now.Add(-34 * time.Hour), Ended: now.Add(-33 * time.Hour), Result: runlog.ResultStopped, Files: 12, Bytes: 3 * gib, Skipped: 2},
		{Kind: runlog.KindEmergency, Pools: []string{"tank"}, Started: now.Add(-2 * time.Hour), Ended: now.Add(-2*time.Hour + 90*time.Second),
			Result: runlog.ResultPartial, Files: 1234, Bytes: 40 * gib, Skipped: 12, Errors: 1},
	} {
		if err := runlog.Append(cfg.StateDir, r, now); err != nil {
			t.Fatal(err)
		}
	}
	src := fakeSources()
	src.systemd = func(context.Context) (map[string]string, error) {
		return parseShow([]byte("LoadState=loaded\nActiveState=active\nStatusText=idle, next run 02:00\n")), nil
	}
	src.windows = func(context.Context) ([]zfs.OpenWindow, error) { return []zfs.OpenWindow{{Dataset: "tank/data"}}, nil }
	src.markers = func(context.Context, string) ([]zfs.Marked, error) {
		return []zfs.Marked{{Dataset: "tank/data/child"}}, nil
	}
	got, code := runStatus(t, cfg, src, 7, now)
	want := `POOL  SSD FILL          WRITES/DAY      ROOM     SSD FULL  EMERGENCY RUNS (7D)
tank  30% of 100.0 GiB    15.0 GiB  3.3 days  in ~10 days  1, last Tue 15 Dec 10:00 done

last run:           emergency tank, Tue 15 Dec 10:00, 1m30s: partial, moved 1234 files (40.0 GiB), 12 skipped, 1 error
daemon:             active: idle, next run 02:00
schedule:           02:00-06:00, next window Wed 16 Dec 02:00
datasets:           2 (1 disabled)
open window:        tank/data: zfs-tierd recover
correction marker:  tank/data/child

STARTED           KIND            FILES      SIZE  SKIPPED  ERRORS  STATUS
Mon 14 Dec 02:00  night              12   3.0 GiB        2       -  stopped
Tue 15 Dec 10:00  emergency tank   1234  40.0 GiB       12       1  partial
`
	if code != 0 || got != want {
		t.Errorf("code %d, got:\n%s\nwant:\n%s", code, got, want)
	}
}

// Log mode: records instead of the screen.
func TestStatusLog(t *testing.T) {
	now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	r := runlog.Run{Kind: runlog.KindNight, Started: now.Add(-time.Hour), Ended: now.Add(-time.Minute), Result: runlog.ResultOK, Files: 2, Bytes: 2048}
	if err := runlog.Append(cfg.StateDir, r, now); err != nil {
		t.Fatal(err)
	}
	src := fakeSources()
	src.holder = func(p string) (int, bool) { return 42, p == src.lockPath }
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if code := statusWith(context.Background(), log, nil, cfg, src, 1, false, now); code != 0 {
		t.Errorf("code %d", code)
	}
	for _, want := range []string{
		`level=INFO msg="SSD fill" pool=tank fill="30% of 100.0 GiB" writes_per_day="after 2 nights" room="after 2 nights" ssd_full="after 3 nights" emergency_runs=0 emergency_days=1`,
		`level=INFO msg="last run" kind=night started="2026-12-15 02:00:00+00:00" duration=59m0s result=ok moved_files=2 moved="2.0 KiB" skipped=0 errors=0`,
		`level=INFO msg=daemon daemon="not running" schedule=02:00-06:00 datasets=2 disabled=1 window_end="2026-12-15 06:00+00:00" run_pid=42`,
		`level=INFO msg=run kind=night`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, &buf)
		}
	}
}

// A state file that cannot be read: what can be read is shown, exit 1.
func TestStatusUnreadableState(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	if err := os.Mkdir(runlog.Path(cfg.StateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	got, code := runStatus(t, cfg, fakeSources(), 0, now)
	if code != 1 || !strings.Contains(got, "level=ERROR msg=\"cannot read the state\"") || !strings.Contains(got, "30% of 100.0 GiB") {
		t.Errorf("code %d:\n%s", code, got)
	}
}

// An unsafe state directory is refused before anything is read.
func TestStatusUnsafeStateDir(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0o755); err != nil {
		t.Fatal(err)
	}
	os.Chmod(state, 0o777)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	code := runCommand(context.Background(), log, nil, opts{cmd: findCommand("status"), config: p, stateDir: state})
	if code != 1 || !strings.Contains(logs.String(), "state directory "+state+" is writable by others") {
		t.Errorf("code %d:\n%s", code, &logs)
	}
}

// --days needs a positive number.
func TestStatusDaysFlag(t *testing.T) {
	o, code, done, _, _ := parse("status", "--days", "7")
	if done || code != 0 || o.days != 7 {
		t.Errorf("--days 7: done %v code %d days %d", done, code, o.days)
	}
	for _, bad := range []string{"0", "-1", "x"} {
		if _, code, done, _, _ := parse("status", "--days", bad); !done || code != 2 {
			t.Errorf("--days %s: done %v code %d", bad, done, code)
		}
	}
}

// The forecast cells say in words what they wait for: no bare "-"
// while nightly runs are missing.
func TestStatusForecastWords(t *testing.T) {
	day := 24 * time.Hour
	for _, c := range []struct {
		name               string
		has                bool
		tr                 emergency.Trend
		writes, room, full string
	}{
		{"no run yet", false, emergency.Trend{}, "after 2 nights", "after 2 nights", "after 3 nights"},
		{"one night", true, emergency.Trend{Nights: 1, Room: 50 * gib}, "after 1 night", "after 1 night", "after 2 nights"},
		{"two nights", true, emergency.Trend{Nights: 2, Room: 50 * gib, Span: day, WriteSpan: 20 * time.Hour,
			PerDay: 10 * gib, RoomDays: 5}, "10.0 GiB", "5.0 days", "after 1 night"},
		{"three runs in one day", true, emergency.Trend{Nights: 3, Room: 50 * gib, Span: 12 * time.Hour, WriteSpan: 8 * time.Hour,
			PerDay: 10 * gib, RoomDays: 5}, "10.0 GiB", "5.0 days", "after 2 nights"},
		{"not growing", true, emergency.Trend{Nights: 3, Room: 50 * gib, Span: 2 * day, WriteSpan: 40 * time.Hour},
			"none", "-", "not growing"},
		{"growing", true, emergency.Trend{Nights: 4, Room: 50 * gib, Span: 3 * day, WriteSpan: 60 * time.Hour,
			PerDay: 10 * gib, RoomDays: 5, NightPerDay: 4 * gib, FullDays: 12.5}, "10.0 GiB", "5.0 days", "in ~12 days"},
		{"full", true, emergency.Trend{Nights: 1, Room: 0, WriteSpan: 20 * time.Hour, PerDay: 10 * gib},
			"10.0 GiB", "none", "full"},
	} {
		ps := poolStatus{pool: "tank", trend: c.tr, hasTrend: c.has}
		if w, r, f := ps.writesText(), ps.roomText(), ps.fullText(); w != c.writes || r != c.room || f != c.full {
			t.Errorf("%s: got %q %q %q, want %q %q %q", c.name, w, r, f, c.writes, c.room, c.full)
		}
	}
}

// The daemon line names the next step only when it applies.
func TestStatusDaemonLine(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		show    string
		err     error
		running bool
		line    string
		attrs   string
	}{
		{show: "LoadState=loaded\nActiveState=inactive\n", line: "not running; start it: systemctl enable --now zfs-tierd",
			attrs: `daemon="not running" fix="systemctl enable --now zfs-tierd" schedule=`},
		{show: "LoadState=loaded\nActiveState=failed\n", line: "failed; start it: systemctl enable --now zfs-tierd",
			attrs: `daemon=failed fix="systemctl enable --now zfs-tierd" schedule=`},
		{show: "LoadState=loaded\nActiveState=active\nStatusText=idle, next run 02:00\n", line: "active: idle, next run 02:00",
			attrs: `daemon="active: idle, next run 02:00" schedule=`},
		{show: "LoadState=not-found\nActiveState=inactive\n", line: "not running (no zfs-tierd.service; see the install guide)",
			attrs: `daemon="not running" unit=none schedule=`},
		{err: exec.ErrNotFound, line: "not running (no zfs-tierd.service; see the install guide)",
			attrs: `daemon="not running" unit=none schedule=`},
		{err: exec.ErrNotFound, running: true, line: "running (pid 7)", attrs: `daemon="running (pid 7)" schedule=`},
		{err: errors.New("timeout"), line: "not running", attrs: `daemon="not running" schedule=`},
	} {
		src := fakeSources()
		src.systemd = func(context.Context) (map[string]string, error) {
			if c.err != nil {
				return nil, c.err
			}
			return parseShow([]byte(c.show)), nil
		}
		src.holder = func(p string) (int, bool) { return 7, c.running && p != src.lockPath }
		got, _ := runStatus(t, statusCfg(t), src, 0, now)
		if !strings.Contains(got, "\ndaemon:    "+c.line+"\n") {
			t.Errorf("%q %v: want daemon line %q:\n%s", c.show, c.err, c.line, got)
		}
		var buf bytes.Buffer
		statusWith(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), nil, statusCfg(t), src, 0, false, now)
		if !strings.Contains(buf.String(), "msg=daemon "+c.attrs) {
			t.Errorf("%q %v: log lacks %q:\n%s", c.show, c.err, c.attrs, &buf)
		}
	}
}

// writeKeep writes the keep list of cfg.
func writeKeep(t *testing.T, cfg *config.Config, now time.Time, es ...mover.KeepEntry) {
	t.Helper()
	if _, err := mover.UpdateKeep(cfg.StateDir, es, nil, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
}

// The paths moved to the SSD by hand: one line with the first window
// after an entry expires, every path with -v, the same facts in the log;
// expired entries are not counted.
func TestStatusKept(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) // Tue
	cfg := statusCfg(t)
	writeKeep(t, cfg, now,
		mover.KeepEntry{Dataset: "tank/data", Member: "tank/data", Path: "/tank/data/vm", Inode: 2, Until: now.Add(3*24*time.Hour - 30*time.Minute)},
		mover.KeepEntry{Dataset: "tank/data", Member: "tank/data", Path: "/tank/data/iso", Inode: 3, Until: now.Add(time.Hour)},
		mover.KeepEntry{Dataset: "tank/data", Member: "tank/data", Path: "/tank/data/old", Inode: 4, Until: now.Add(-time.Minute)})
	got, code := runStatus(t, cfg, fakeSources(), 0, now)
	want := "\nmoved to the SSD by hand:  2 paths; first back to the HDDs on Wed 16 Dec 02:00\n"
	if code != 0 || !strings.Contains(got, want) || !strings.HasSuffix(got, want[1:]) {
		t.Errorf("code %d, want %q at the end:\n%s", code, want, got)
	}
	got, _ = runStatusV(t, cfg, fakeSources(), 0, true, now)
	want = `moved to the SSD by hand:  2 paths; first back to the HDDs on Wed 16 Dec 02:00
                           Wed 16 Dec 02:00  /tank/data/iso
                           Sat 19 Dec 02:00  /tank/data/vm
`
	if !strings.HasSuffix(got, want) {
		t.Errorf("-v: want at the end:\n%s\ngot:\n%s", want, got)
	}
	var buf bytes.Buffer
	statusWith(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), nil, cfg, fakeSources(), 0, true, now)
	for _, w := range []string{
		`msg="moved to the SSD by hand" paths=2 first_back_to_hdds="2026-12-16 02:00+00:00"`,
		`msg="moved to the SSD by hand" path=/tank/data/iso back_to_hdds="2026-12-16 02:00+00:00"`,
		`msg="moved to the SSD by hand" path=/tank/data/vm back_to_hdds="2026-12-19 02:00+00:00"`,
	} {
		if !strings.Contains(buf.String(), w) {
			t.Errorf("log lacks %q:\n%s", w, &buf)
		}
	}
}

// One date for all entries: "moved back"; one path: "1 path".
func TestStatusKeptOneDate(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	writeKeep(t, cfg, now, mover.KeepEntry{Dataset: "tank/data", Member: "tank/data", Path: "/tank/data/vm", Inode: 2,
		Until: now.Add(2 * 24 * time.Hour)})
	got, _ := runStatus(t, cfg, fakeSources(), 0, now)
	if want := "moved to the SSD by hand:  1 path; moved back to the HDDs on Fri 18 Dec 02:00\n"; !strings.HasSuffix(got, want) {
		t.Errorf("want %q at the end:\n%s", want, got)
	}
}

// A corrupt keep list is one warning; status goes on and exits 0.
func TestStatusKeptUnreadable(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	if err := os.WriteFile(filepath.Join(cfg.StateDir, mover.KeepFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, code := runStatus(t, cfg, fakeSources(), 0, now)
	if code != 0 || strings.Count(got, "level=WARN") != 1 || !strings.Contains(got, `level=WARN msg="`+mover.KeepUnreadableMsg+`"`) ||
		strings.Contains(got, "by hand") {
		t.Errorf("code %d:\n%s", code, got)
	}
}
