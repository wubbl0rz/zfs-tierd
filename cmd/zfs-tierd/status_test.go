package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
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

// fakeSources: tank's SSD 100 GiB with 30 GiB used (no reserve), its
// HDDs 1000 GiB with 200 GiB used, no systemd, no locks held, no
// windows or markers.
func fakeSources() statusSources {
	return statusSources{
		space: func(context.Context, string) (poolSpace, error) {
			return poolSpace{ssd: mover.Special{Size: 100 * gib, Alloc: 30 * gib}, hddUsed: 200 * gib, hddSize: 1000 * gib,
				state: "ONLINE"}, nil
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
	want := `POOL  SSD FILL           HDD FILL             WRITES/DAY  ROOM  SSD FULL  EMERGENCY RUNS (7D)
tank  30G of 100G (30%)  200G of 1000G (20%)           -     -         -  none
forecast:  needs nightly runs

DATASET      ON SSD    ON HDD
tank/data         -         -
tank/old   disabled  disabled

last run:  no run recorded yet
daemon:    not running, no zfs-tierd.service
schedule:  02:00-06:00, next Wed 16 Dec 02:00
`
	if code != 0 || got != want {
		t.Errorf("code %d, got:\n%s\nwant:\n%s", code, got, want)
	}
	// A date in another year shows the year.
	got, _ = runStatus(t, statusCfg(t), fakeSources(), 0, time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
	if want := "next Fri 1 Jan 2027 02:00\n"; !strings.Contains(got, want) {
		t.Errorf("new year: got\n%s\nwant %q", got, want)
	}
}

// A SUSPENDED pool: zfs get leaves it out, so its windows and markers
// are unknown. status names it with recover's words and the fix of
// check, in every form, does not ask zfs for its markers, and exits 1
// like recover.
func TestStatusSuspended(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	src := fakeSources()
	space := src.space
	src.space = func(ctx context.Context, pool string) (poolSpace, error) {
		sp, err := space(ctx, pool)
		sp.state = "SUSPENDED"
		return sp, err
	}
	src.markers = func(context.Context, string) ([]zfs.Marked, error) {
		t.Error("markers read on a suspended pool")
		return nil, nil
	}
	got, code := runStatus(t, statusCfg(t), src, 0, now)
	want := "\npool:      tank is SUSPENDED: its windows are closed once it is back\n  zpool status -v tank\nlast run:"
	if code != 1 || !strings.Contains(got, want) {
		t.Errorf("code %d, want %q in:\n%s", code, want, got)
	}

	var out, logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if code := statusShortWith(context.Background(), log, &out, statusCfg(t), src, now); code != 1 ||
		!strings.HasPrefix(out.String(), "tank: SSD 30%, pool SUSPENDED, HDDs 20%, ") {
		t.Errorf("short: code %d %q", code, out.String())
	}
	out.Reset()
	if code := statusJSONWith(context.Background(), log, &out, statusCfg(t), src, 0, now); code != 1 ||
		!strings.Contains(out.String(), `"pool":"tank","error":null,"state":"SUSPENDED",`+
			`"problem":"pool tank is SUSPENDED: its windows are closed once it is back","fixes":["zpool status -v tank"]`) {
		t.Errorf("json: code %d\n%s", code, out.String())
	}
	logs.Reset()
	if code := statusWith(context.Background(), log, nil, statusCfg(t), src, 0, false, now); code != 1 ||
		!strings.Contains(logs.String(), `level=WARN msg="pool tank is SUSPENDED: its windows are closed once it is back" pool=tank state=SUSPENDED fix="zpool status -v tank"`) {
		t.Errorf("log: code %d\n%s", code, logs.String())
	}

	// ONLINE and DEGRADED pools are readable: no line, exit 0.
	for _, st := range []string{"ONLINE", "DEGRADED"} {
		src.space = func(ctx context.Context, pool string) (poolSpace, error) {
			sp, err := space(ctx, pool)
			sp.state = st
			return sp, err
		}
		src.markers = fakeSources().markers
		if got, code := runStatus(t, statusCfg(t), src, 0, now); code != 0 || strings.Contains(got, "pool:") {
			t.Errorf("%s: code %d\n%s", st, code, got)
		}
	}
}

// readSpace takes the state from the same zpool status -j as the
// space: one call, also for a SUSPENDED pool.
func TestReadSpaceState(t *testing.T) {
	js := testdata(t, "zpool-status-j.json")
	for _, st := range []string{"ONLINE", "SUSPENDED"} {
		f := zfstest.New(t)
		f.On("zpool status -j --json-int tiertest", strings.Replace(js, `"state":"ONLINE"`, `"state":"`+st+`"`, 1))
		sp, err := readSpace(context.Background(), &zfs.Client{R: f}, "tiertest")
		if err != nil || sp.state != st || sp.hddSize == 0 || len(f.Calls) != 1 {
			t.Errorf("%s: %+v %v %q", st, sp, err, f.Calls)
		}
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
	want := `POOL  SSD FILL           HDD FILL             WRITES/DAY      ROOM     SSD FULL  EMERGENCY RUNS (7D)
tank  30G of 100G (30%)  200G of 1000G (20%)       15.0G  3.3 days  in ~10 days  1, last Tue 15 Dec 10:00 done

DATASET      ON SSD    ON HDD
tank/data         -         -
tank/old   disabled  disabled

last run:           emergency tank, Tue 15 Dec 10:00, 1m30s: partial, moved 1234 files (40G), 12 skipped, 1 error
daemon:             active: idle, next run 02:00
schedule:           02:00-06:00, next Wed 16 Dec 02:00
open window:        tank/data
  zfs-tierd recover
correction marker:  tank/data/child

STARTED           KIND            FILES  SIZE  SKIPPED  ERRORS  STATUS
Mon 14 Dec 02:00  night              12    3G        2       -  stopped
Tue 15 Dec 10:00  emergency tank   1234   40G       12       1  partial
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
		`level=INFO msg="SSD fill" pool=tank fill="30G of 100G (30%)" hdd_fill="200G of 1000G (20%)" emergency_runs=0 emergency_days=1`,
		`level=INFO msg=forecast forecast="needs nightly runs"`,
		`level=INFO msg=dataset dataset=tank/data enabled=yes` + "\n",
		`level=INFO msg=dataset dataset=tank/old enabled=no` + "\n",
		`level=INFO msg="last run" kind=night started="2026-12-15 02:00:00+00:00" duration=59m0s result=ok moved_files=2 moved=2K skipped=0 errors=0`,
		`level=INFO msg=daemon daemon="not running" schedule=02:00-06:00 datasets=2 disabled=1 schedule_end="2026-12-15 06:00+00:00" run_pid=42`,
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
	if code != 1 || !strings.Contains(got, "level=ERROR msg=\"cannot read the state\"") || !strings.Contains(got, "30G of 100G (30%)") {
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

// The forecast cells: "-" while nightly runs are missing
// (forecastText), else a value or words.
func TestStatusForecastWords(t *testing.T) {
	day := 24 * time.Hour
	for _, c := range []struct {
		name               string
		has                bool
		tr                 emergency.Trend
		writes, room, full string
	}{
		{"no run yet", false, emergency.Trend{}, "-", "-", "-"},
		{"one night", true, emergency.Trend{Nights: 1, Room: 50 * gib}, "-", "-", "-"},
		{"two nights", true, emergency.Trend{Nights: 2, Room: 50 * gib, Span: day, WriteSpan: 20 * time.Hour,
			PerDay: 10 * gib, RoomDays: 5}, "10G", "5.0 days", "-"},
		{"three runs in one day", true, emergency.Trend{Nights: 3, Room: 50 * gib, Span: 12 * time.Hour, WriteSpan: 8 * time.Hour,
			PerDay: 10 * gib, RoomDays: 5}, "10G", "5.0 days", "-"},
		{"not growing", true, emergency.Trend{Nights: 3, Room: 50 * gib, Span: 2 * day, WriteSpan: 40 * time.Hour},
			"none", "-", "not growing"},
		{"growing", true, emergency.Trend{Nights: 4, Room: 50 * gib, Span: 3 * day, WriteSpan: 60 * time.Hour,
			PerDay: 10 * gib, RoomDays: 5, NightPerDay: 4 * gib, FullDays: 12.5}, "10G", "5.0 days", "in ~12 days"},
		{"full", true, emergency.Trend{Nights: 1, Room: 0, WriteSpan: 20 * time.Hour, PerDay: 10 * gib},
			"10G", "none", "full"},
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
		{show: "LoadState=loaded\nActiveState=inactive\n", line: "not running\n  systemctl enable --now zfs-tierd",
			attrs: `daemon="not running" fix="systemctl enable --now zfs-tierd" schedule=`},
		{show: "LoadState=loaded\nActiveState=failed\n", line: "failed\n  journalctl -u zfs-tierd -n 50",
			attrs: `daemon=failed fix="journalctl -u zfs-tierd -n 50" schedule=`},
		{show: "LoadState=loaded\nActiveState=active\nStatusText=idle, next run 02:00\n", line: "active: idle, next run 02:00",
			attrs: `daemon="active: idle, next run 02:00" schedule=`},
		{show: "LoadState=not-found\nActiveState=inactive\n", line: "not running, no zfs-tierd.service",
			attrs: `daemon="not running" unit=none schedule=`},
		{err: exec.ErrNotFound, line: "not running, no zfs-tierd.service",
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

// The paths held on the SSD: one line with the first window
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
	want := "\nkept on SSD:  2 paths, until Wed 16 Dec 02:00 (first)\n"
	if code != 0 || !strings.Contains(got, want) || !strings.HasSuffix(got, want[1:]) {
		t.Errorf("code %d, want %q at the end:\n%s", code, want, got)
	}
	got, _ = runStatusV(t, cfg, fakeSources(), 0, true, now)
	want = `kept on SSD:  2 paths, until Wed 16 Dec 02:00 (first)
              Wed 16 Dec 02:00  /tank/data/iso
              Sat 19 Dec 02:00  /tank/data/vm
`
	if !strings.HasSuffix(got, want) {
		t.Errorf("-v: want at the end:\n%s\ngot:\n%s", want, got)
	}
	var buf bytes.Buffer
	statusWith(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), nil, cfg, fakeSources(), 0, true, now)
	for _, w := range []string{
		`msg="kept on SSD" paths=2 first_until="2026-12-16 02:00+00:00"`,
		`msg="kept on SSD" path=/tank/data/iso until="2026-12-16 02:00+00:00"`,
		`msg="kept on SSD" path=/tank/data/vm until="2026-12-19 02:00+00:00"`,
	} {
		if !strings.Contains(buf.String(), w) {
			t.Errorf("log lacks %q:\n%s", w, &buf)
		}
	}
}

// One date for all entries: no "(first)"; one path: "1 path".
func TestStatusKeptOneDate(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	writeKeep(t, cfg, now, mover.KeepEntry{Dataset: "tank/data", Member: "tank/data", Path: "/tank/data/vm", Inode: 2,
		Until: now.Add(2 * 24 * time.Hour)})
	got, _ := runStatus(t, cfg, fakeSources(), 0, now)
	if want := "kept on SSD:  1 path, until Fri 18 Dec 02:00\n"; !strings.HasSuffix(got, want) {
		t.Errorf("want %q at the end:\n%s", want, got)
	}
}

// Keep entries follow a rename of their member (by GUID): the path
// under the new name. One whose member is gone, or renamed out of every
// configured tree, is not kept on SSD. An entry without a GUID, or of a
// pool that cannot be read, shows as stored.
func TestStatusKeptRenamed(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	until := now.Add(2 * 24 * time.Hour)
	writeKeep(t, cfg, now,
		mover.KeepEntry{Dataset: "tank/data", Member: "tank/data/sub", GUID: 7, Path: "/tank/data/sub/ks", Rel: "ks", Inode: 2, Until: until},
		mover.KeepEntry{Dataset: "tank/data", Member: "tank/data/w", GUID: 8, Path: "tank/data/w", Whole: true, Inode: 3, Until: until},
		mover.KeepEntry{Dataset: "tank/data", Member: "tank/data/gone", GUID: 9, Path: "/tank/data/gone/f", Rel: "f", Inode: 4, Until: until},
		mover.KeepEntry{Dataset: "tank/data", Member: "tank/data/out", GUID: 10, Path: "/tank/data/out/f", Rel: "f", Inode: 5, Until: until},
		mover.KeepEntry{Dataset: "tank/data", Member: "tank/data", Path: "/tank/data/legacy", Inode: 6, Until: until},
		mover.KeepEntry{Dataset: "other/data", Member: "other/data", GUID: 11, Path: "/other/data/f", Rel: "f", Inode: 7, Until: until})
	src := fakeSources()
	src.places = func(_ context.Context, pool string) (map[uint64]mover.KeepPlace, error) {
		if pool != "tank" {
			return nil, errors.New("no such pool")
		}
		return map[uint64]mover.KeepPlace{
			7:  {Name: "tank/data/sub-r", Mountpoint: "/tank/data/sub-r"},
			8:  {Name: "tank/data/w2", Mountpoint: "/tank/data/w2"},
			10: {Name: "tank/elsewhere", Mountpoint: "/tank/elsewhere"},
		}, nil
	}
	got, code := runStatusV(t, cfg, src, 0, true, now)
	want := `kept on SSD:  4 paths, until Fri 18 Dec 02:00
              Fri 18 Dec 02:00  /tank/data/sub-r/ks
              Fri 18 Dec 02:00  tank/data/w2
              Fri 18 Dec 02:00  /tank/data/legacy
              Fri 18 Dec 02:00  /other/data/f
`
	if code != 0 || !strings.HasSuffix(got, want) {
		t.Errorf("code %d, want at the end:\n%s\ngot:\n%s", code, want, got)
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
		strings.Contains(got, "kept on SSD") {
		t.Errorf("code %d:\n%s", code, got)
	}
}

// The data of each dataset from the last run that planned it, in
// config order: a later run without the dataset (or recorded before
// runs kept it) leaves the numbers as they were; a disabled dataset
// says so; -v adds the run's start.
func TestStatusDatasets(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/data\n  - name: tank/old\n    enabled: false\n  - name: tank/vm\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir()
	night := now.Add(-10 * time.Hour)
	for _, r := range []runlog.Run{
		{Kind: runlog.KindNight, Started: night, Ended: night.Add(time.Hour), Result: runlog.ResultOK,
			Placed: []runlog.Placed{{Dataset: "tank/data", SSD: 95 << 20, HDD: 800 << 20}, {Dataset: "tank/old", SSD: 1, HDD: 1}}},
		{Kind: runlog.KindManual, Started: now.Add(-time.Hour), Ended: now.Add(-time.Hour), Result: runlog.ResultOK},
	} {
		if err := runlog.Append(cfg.StateDir, r, now); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := runStatus(t, cfg, fakeSources(), 0, now)
	want := "\nDATASET      ON SSD    ON HDD\ntank/data       95M      800M\ntank/old   disabled  disabled\ntank/vm           -         -\n\n"
	if !strings.Contains(got, want) {
		t.Errorf("want %q in:\n%s", want, got)
	}
	got, _ = runStatusV(t, cfg, fakeSources(), 0, true, now)
	want = "\nDATASET      ON SSD    ON HDD  STARTED\ntank/data       95M      800M  Tue 15 Dec 02:00\n" +
		"tank/old   disabled  disabled  -\ntank/vm           -         -  -\n\n"
	if !strings.Contains(got, want) {
		t.Errorf("-v: want %q in:\n%s", want, got)
	}
	var out bytes.Buffer
	statusJSONWith(context.Background(), slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), &out, cfg, fakeSources(), 0, now)
	var doc struct {
		Placement []map[string]any `json:"placement"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if p := doc.Placement; len(p) != 3 || p[0]["dataset"] != "tank/data" || p[0]["enabled"] != true ||
		p[0]["ssd_bytes"] != float64(95<<20) || p[0]["hdd_bytes"] != float64(800<<20) ||
		p[0]["run_started"] != "2026-12-15T02:00:00Z" || p[1]["dataset"] != "tank/old" || p[1]["enabled"] != false ||
		p[1]["ssd_bytes"] != nil || p[1]["run_started"] != nil || p[2]["enabled"] != true || p[2]["ssd_bytes"] != nil {
		t.Errorf("placement %v", p)
	}
}

// The problems of the last run: one is shown with all its own fixes (or
// status -v), several are counted with status -v as the fix, which
// lists every message with its fixes; none is no line. A dry run's
// counts are named as such in --short.
func TestStatusProblems(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	run := time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)
	fixes := []string{"zfs get special_small_blocks tank/x   # value before the window",
		"zfs set special_small_blocks=VALUE tank/x", "zfs inherit zfs-tierd:window tank/x"}
	one := runlog.Problems{Kind: runlog.KindNight, Started: run, Warnings: 1,
		List: []runlog.Problem{{Level: "warn", Message: "tank/x: window journal unreadable: dataset skipped", Fixes: fixes}}}
	two := runlog.Problems{Kind: runlog.KindDryRun, Started: run, Warnings: 2, Errors: 1,
		List: []runlog.Problem{{Level: "error", Message: "tank: cannot read", Err: "boom"},
			{Level: "warn", Message: "tank/x: window journal unreadable: dataset skipped", Fixes: fixes}}}
	oneErr := runlog.Problems{Kind: runlog.KindManual, Started: run, Errors: 1,
		List: []runlog.Problem{{Level: "error", Message: "tank/x: cannot be planned", Err: "no such dataset"}}}
	for _, c := range []struct {
		name    string
		p       *runlog.Problems
		verbose bool
		want    string
	}{
		{"none", &runlog.Problems{Kind: runlog.KindNight, Started: run}, false,
			"last run:  no run recorded yet\ndaemon:"},
		{"one", &one, false,
			"last run:  no run recorded yet\nproblems:  tank/x: window journal unreadable: dataset skipped, run of Thu 17 Dec 02:00\n" +
				"  zfs get special_small_blocks tank/x   # value before the window\n" +
				"  zfs set special_small_blocks=VALUE tank/x\n  zfs inherit zfs-tierd:window tank/x\ndaemon:"},
		{"one -v", &one, true,
			"problems:  tank/x: window journal unreadable: dataset skipped, run of Thu 17 Dec 02:00\n" +
				"  zfs get special_small_blocks tank/x   # value before the window\n" +
				"  zfs set special_small_blocks=VALUE tank/x\n  zfs inherit zfs-tierd:window tank/x\ndaemon:"},
		{"several", &two, false,
			"last run:  no run recorded yet\nproblems:  1 error, 2 warnings, dry run of Thu 17 Dec 02:00\n  zfs-tierd status -v\ndaemon:"},
		{"several -v", &two, true,
			"problems:  1 error, 2 warnings, dry run of Thu 17 Dec 02:00\n           tank: cannot read: boom\n" +
				"           tank/x: window journal unreadable: dataset skipped\n" +
				"             zfs get special_small_blocks tank/x   # value before the window\n" +
				"             zfs set special_small_blocks=VALUE tank/x\n" +
				"             zfs inherit zfs-tierd:window tank/x\ndaemon:"},
		{"one error", &oneErr, false,
			"problems:  tank/x: cannot be planned, run of Thu 17 Dec 02:00\n  zfs-tierd status -v\ndaemon:"},
		{"one error -v", &oneErr, true,
			"problems:  tank/x: cannot be planned, run of Thu 17 Dec 02:00\n           tank/x: cannot be planned: no such dataset\ndaemon:"},
	} {
		cfg := statusCfg(t)
		if err := runlog.SaveProblems(cfg.StateDir, *c.p); err != nil {
			t.Fatal(err)
		}
		got, code := runStatusV(t, cfg, fakeSources(), 0, c.verbose, now)
		if code != 0 || !strings.Contains(got, c.want) {
			t.Errorf("%s: code %d, want %q in:\n%s", c.name, code, c.want, got)
		}
		var out bytes.Buffer
		statusShortWith(context.Background(), slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), &out, cfg, fakeSources(), now)
		short := map[string]string{"none": "no run yet, daemon", "one": "no run yet, 1 warning, daemon",
			"several": "no run yet, dry run: 1 error, 2 warnings, daemon", "one error": "no run yet, 1 error, daemon"}[strings.TrimSuffix(c.name, " -v")]
		if !strings.Contains(out.String(), short) {
			t.Errorf("%s: short %q lacks %q", c.name, out.String(), short)
		}
	}
	// No record: no line, and null in --json.
	got, _ := runStatus(t, statusCfg(t), fakeSources(), 0, now)
	if strings.Contains(got, "problems") {
		t.Errorf("no record:\n%s", got)
	}
	cfg := statusCfg(t)
	if err := runlog.SaveProblems(cfg.StateDir, two); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	statusJSONWith(context.Background(), slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), &out, cfg, fakeSources(), 0, now)
	want := `"problems":{"kind":"dry-run","started":"2026-12-17T02:00:00Z","warnings":2,"errors":1,` +
		`"messages":[{"level":"error","message":"tank: cannot read","error":"boom","fixes":[]},` +
		`{"level":"warn","message":"tank/x: window journal unreadable: dataset skipped","error":null,` +
		`"fixes":["zfs get special_small_blocks tank/x   # value before the window",` +
		`"zfs set special_small_blocks=VALUE tank/x","zfs inherit zfs-tierd:window tank/x"]}]}`
	if !strings.Contains(out.String(), want) {
		t.Errorf("json lacks %s:\n%s", want, &out)
	}
}

// The forecast line: the nightly run after which each column is known,
// columns known together in one group; without the daemon only that
// nightly runs are needed; nothing when all are known.
func TestStatusForecastLine(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	sched := statusCfg(t).Schedule
	day := 24 * time.Hour
	for _, c := range []struct {
		name string
		has  bool
		tr   emergency.Trend
		up   bool
		want string
	}{
		{"no run yet", false, emergency.Trend{}, true,
			"WRITES/DAY and ROOM from Thu 17 Dec 02:00, SSD FULL from Fri 18 Dec 02:00"},
		{"no daemon", false, emergency.Trend{}, false, "needs nightly runs"},
		{"one night", true, emergency.Trend{Nights: 1, Room: 50 * gib}, true,
			"WRITES/DAY and ROOM from Wed 16 Dec 02:00, SSD FULL from Thu 17 Dec 02:00"},
		{"two nights", true, emergency.Trend{Nights: 2, Room: 50 * gib, Span: day, WriteSpan: 20 * time.Hour, PerDay: gib}, true,
			"SSD FULL from Wed 16 Dec 02:00"},
		{"three in a day", true, emergency.Trend{Nights: 1, Room: 50 * gib, Span: time.Hour}, true,
			"WRITES/DAY and ROOM from Wed 16 Dec 02:00, SSD FULL from Thu 17 Dec 02:00"},
		{"full", true, emergency.Trend{Nights: 1}, true, "WRITES/DAY from Wed 16 Dec 02:00"},
		{"known", true, emergency.Trend{Nights: 3, Room: 50 * gib, Span: 2 * day, WriteSpan: 40 * time.Hour}, true, ""},
	} {
		si := &statusInfo{now: now, sched: sched, firstNight: sched.NextStart(now), daemon: daemonState{running: c.up},
			pools: []poolStatus{{pool: "tank", sp: mover.Special{Size: gib}, trend: c.tr, hasTrend: c.has}}}
		if got := si.forecastText(); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// Inside the schedule tonight's run counts until it is recorded.
	in := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	src := fakeSources()
	src.systemd = func(context.Context) (map[string]string, error) {
		return parseShow([]byte("LoadState=loaded\nActiveState=active\nStatusText=moving\n")), nil
	}
	cfg := statusCfg(t)
	got, _ := runStatus(t, cfg, src, 0, in)
	if want := "\nforecast:  WRITES/DAY and ROOM from Thu 17 Dec 02:00, SSD FULL from Fri 18 Dec 02:00\n"; !strings.Contains(got, want) {
		t.Errorf("in the schedule: want %q in:\n%s", want, got)
	}
	r := runlog.Run{Kind: runlog.KindNight, Started: in.Add(-time.Hour), Ended: in.Add(-time.Minute), Result: runlog.ResultOK}
	if err := runlog.Append(cfg.StateDir, r, in); err != nil {
		t.Fatal(err)
	}
	got, _ = runStatus(t, cfg, src, 0, in)
	if want := "\nforecast:  WRITES/DAY and ROOM from Fri 18 Dec 02:00, SSD FULL from Sat 19 Dec 02:00\n"; !strings.Contains(got, want) {
		t.Errorf("after tonight's run: want %q in:\n%s", want, got)
	}
}

// The fix under open windows is the command that closes them: recover
// for the configured trees, recover --all for a window of zfs-tierd
// outside them (a configured dataset renamed, chaos 2026-12-18), only
// removing the journal for one anyone may have set.
func TestStatusWindowFix(t *testing.T) {
	cfg := statusCfg(t)
	ws := []zfs.OpenWindow{{Dataset: "tank/data", Raw: "1048576,local"}, {Dataset: "tank/data-r", Raw: "1048576,local"},
		{Dataset: "tank/x", Raw: "0,default"}}
	src := fakeSources()
	src.unclosed = func(_ context.Context, s *zfs.Scope, ws []zfs.OpenWindow) []zfs.Unclosed {
		if !s.Root("tank/data") {
			t.Errorf("scope %+v", s)
		}
		return []zfs.Unclosed{{OpenWindow: ws[1], Ours: true}, {OpenWindow: ws[2]}}
	}
	si := &statusInfo{windows: []string{"tank/data", "tank/data-r", "tank/x"}, windowFix: windowFix(context.Background(), src, cfg, ws)}
	if got, want := si.windowFixes(), []string{"zfs-tierd recover", "zfs-tierd recover --all", "zfs inherit zfs-tierd:window tank/x"}; !slices.Equal(got, want) {
		t.Errorf("fix %q", got)
	}
	if got := si.windowFix["tank/data-r"]; !slices.Equal(got, []string{"zfs-tierd recover --all"}) {
		t.Errorf("tank/data-r: %q", got)
	}
}
