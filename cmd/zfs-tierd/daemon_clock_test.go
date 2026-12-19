package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The wall clock jumps back after a run (RTC ahead at boot, then NTP):
// the last run lies in the future and must not suppress the next window.
func TestDaemonClockJumpsBack(t *testing.T) {
	h := newHarness(t, at(0, 1, 0), "02:00-06:00")
	h.start(nil)
	h.advance(at(0, 2, 0))
	h.expectRun(at(0, 6, 0))
	h.release <- 0
	h.idle()
	// Back to 01:00 the same day; the reload wakes the loop (a real
	// timer is monotonic and fires anyway).
	h.clock.set(at(0, 1, 0))
	h.signal(syscall.SIGHUP)
	h.idle()
	if !strings.Contains(h.logs.String(), "the clock went back since the last run") {
		t.Errorf("clock jump not logged:\n%s", h.logs)
	}
	h.expectNoRun()
	h.advance(at(0, 2, 0))
	h.expectRun(at(0, 6, 0))
	h.release <- 0
	h.idle()
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// A jump back inside the window that already had its run: no second run.
func TestDaemonClockJumpsBackInWindow(t *testing.T) {
	h := newHarness(t, at(0, 1, 0), "02:00-06:00")
	h.start(nil)
	h.advance(at(0, 3, 0))
	h.expectRun(at(0, 6, 0))
	h.release <- 0
	h.idle()
	h.clock.set(at(0, 2, 30))
	h.signal(syscall.SIGHUP)
	h.idle()
	h.expectNoRun()
	h.advance(at(1, 2, 0))
	h.expectRun(at(1, 6, 0))
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

func TestTimeZone(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip(err)
	}
	// time.Local is read once at the process start (host TZ): pin it.
	t.Setenv("TZ", "Europe/Berlin")
	oldLocal := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = oldLocal })
	z, err := loadZone()
	if err != nil || z.name != "Europe/Berlin" {
		t.Fatalf("TZ: %+v %v", z, err)
	}
	if got := z.describe(time.Date(2027, 1, 1, 0, 0, 0, 0, loc)); got != "Europe/Berlin (CET, +01:00)" {
		t.Errorf("winter: %q", got)
	}
	if got := z.describe(time.Date(2027, 7, 1, 0, 0, 0, 0, loc)); got != "Europe/Berlin (CEST, +02:00)" {
		t.Errorf("summer: %q", got)
	}

	// Without TZ: the zone file, its name from the symlink; a new link
	// (timedatectl set-timezone) is a new key.
	os.Unsetenv("TZ")
	dir := t.TempDir()
	old := zoneFile
	t.Cleanup(func() { zoneFile = old })
	zoneFile = filepath.Join(dir, "localtime")
	if z, err := loadZone(); err != nil || z.name != "UTC" || z.loc != time.UTC {
		t.Errorf("no zone file: %+v %v", z, err)
	}
	link := func(name string) zone {
		t.Helper()
		os.Remove(zoneFile)
		if err := os.Symlink("/usr/share/zoneinfo/"+name, zoneFile); err != nil {
			t.Fatal(err)
		}
		z, err := loadZone()
		if err != nil {
			t.Fatal(err)
		}
		return z
	}
	berlin, utc := link("Europe/Berlin"), link("Etc/UTC")
	if berlin.name != "Europe/Berlin" || utc.name != "Etc/UTC" || berlin.key == utc.key || link("Europe/Berlin").key != berlin.key {
		t.Errorf("zones %+v %+v", berlin, utc)
	}
	if got := berlin.describe(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)); got != "Europe/Berlin (CET, +01:00)" {
		t.Errorf("zone file: %q", got)
	}
	if err := os.WriteFile(zoneFile+".bad", []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	zoneFile += ".bad"
	if _, err := loadZone(); err == nil {
		t.Error("garbage zone file accepted")
	}
}

// The local time zone changes while the daemon runs (timedatectl
// set-timezone): it is noticed at the next wake-up or reload and used
// from then on, but not inside a window: that night ends in its zone and
// gets no second run in the new one.
func TestDaemonTimeZoneChange(t *testing.T) {
	berlin, err1 := time.LoadLocation("Europe/Berlin")
	utc, err2 := time.LoadLocation("UTC")
	if err := errors.Join(err1, err2); err != nil {
		t.Skip(err)
	}
	zones := map[string]zone{"berlin": {name: "Europe/Berlin", loc: berlin, key: "berlin"}, "utc": {name: "UTC", loc: utc, key: "utc"}}
	b := func(day, hh, mm int) time.Time { return time.Date(2026, 12, 4+day, hh, mm, 0, 0, berlin) }
	u := func(day, hh, mm int) time.Time { return time.Date(2026, 12, 4+day, hh, mm, 0, 0, utc) }
	harness := func(start time.Time) (*harness, func(string)) {
		h := newHarness(t, start, "02:00-06:00")
		var mu sync.Mutex
		cur := "berlin"
		h.zone = func() (zone, error) {
			mu.Lock()
			defer mu.Unlock()
			return zones[cur], nil
		}
		return h, func(z string) { mu.Lock(); cur = z; mu.Unlock() }
	}
	const switched = `msg="time zone changed: the schedule uses the new one from now on" old="Europe/Berlin (CET, +01:00)" new="UTC (UTC, +00:00)"`

	// Idle: the reload switches, the next run is 02:00 UTC.
	h, set := harness(b(0, 7, 0))
	h.start(nil)
	if !strings.Contains(h.logs.String(), `time_zone="Europe/Berlin (CET, +01:00)"`) ||
		!strings.Contains(h.logs.String(), `next_run="2026-12-05 02:00+01:00"`) {
		t.Fatalf("start:\n%s", h.logs)
	}
	set("utc")
	h.signal(syscall.SIGHUP)
	h.idle()
	if !strings.Contains(h.logs.String(), switched) || !strings.Contains(h.logs.String(), `next_run="2026-12-05 02:00+00:00"`) {
		t.Fatalf("switch:\n%s", h.logs)
	}
	// The reload line names the zone in effect, not the old one.
	if !strings.Contains(h.logs.String(), `msg="config reloaded" changes=0 schedule=02:00-06:00 time_zone="UTC (UTC, +00:00)"`) {
		t.Fatalf("reload line:\n%s", h.logs)
	}
	h.advance(b(1, 2, 0))
	h.expectNoRun()
	h.advance(u(1, 2, 0))
	h.expectRun(u(1, 6, 0))
	h.release <- 0
	h.idle()
	h.signal(syscall.SIGTERM)
	h.expectExit(0)

	// Inside the window: noticed at a wake-up, used after the window.
	h, set = harness(b(0, 1, 0))
	h.start(nil)
	h.advance(b(0, 2, 0))
	h.expectRun(b(0, 6, 0))
	set("utc")
	h.advance(b(0, 2, 5)) // recover interval: a wake-up
	const later = `msg="time zone changed: the schedule switches to it after tonight's schedule"`
	if !strings.Contains(h.logs.String(), later) || strings.Contains(h.logs.String(), switched) {
		t.Fatalf("during the run:\n%s", h.logs)
	}
	h.release <- 0
	h.idle()
	h.advance(b(0, 5, 0))
	if strings.Contains(h.logs.String(), switched) || strings.Count(h.logs.String(), later) != 1 {
		t.Fatalf("inside the window:\n%s", h.logs)
	}
	// 06:05 Berlin is 05:05 UTC, inside the UTC window: no second run.
	h.advance(b(0, 6, 5))
	if !strings.Contains(h.logs.String(), switched) {
		t.Fatalf("after the window:\n%s", h.logs)
	}
	h.expectNoRun()
	h.advance(u(1, 2, 0))
	h.expectRun(u(1, 6, 0))
	h.release <- 0
	h.idle()
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}
