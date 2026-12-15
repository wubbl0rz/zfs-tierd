package main

import (
	"strings"
	"syscall"
	"testing"
	"time"
)

func (h *harness) expectEmergency(deadline time.Time) {
	h.t.Helper()
	select {
	case c := <-h.emergencies:
		if !c.deadline.Equal(deadline) || !c.locked {
			h.t.Fatalf("emergency check with deadline %v locked %v, want %v locked", c.deadline, c.locked, deadline)
		}
	case <-time.After(2 * time.Second):
		h.t.Fatalf("no emergency check; log:\n%s", h.logs)
	}
}

func (h *harness) expectNoEmergency() {
	h.t.Helper()
	select {
	case c := <-h.emergencies:
		h.t.Fatalf("unexpected emergency check %+v; log:\n%s", c, h.logs)
	case <-time.After(50 * time.Millisecond):
	}
}

// The daemon checks for emergency runs every interval outside the
// schedule window, under the mover lock, never while another process
// holds it, never inside the window; the deadline is the next window's
// start.
func TestDaemonEmergency(t *testing.T) {
	h := newHarness(t, at(0, 12, 0), "02:00-06:00")
	h.emergency = true
	h.start(nil)
	h.recovers()
	h.expectNoEmergency()

	h.advance(at(0, 12, 5))
	h.expectEmergency(at(1, 2, 0))
	h.emergencyRelease <- 1 // a failed emergency run is not the last nightly run
	h.idle()

	// Another process holds the lock: skipped until the next check.
	h.setLockHeld(true)
	h.advance(at(0, 12, 10))
	h.expectNoEmergency()
	h.setLockHeld(false)
	h.advance(at(0, 12, 15))
	h.expectEmergency(at(1, 2, 0))

	// The schedule window begins while it runs: the nightly run waits
	// for it (the emergency run stops at its deadline).
	h.advance(at(1, 2, 0))
	h.expectNoRun()
	h.emergencyRelease <- 0
	h.idle()
	h.expectRun(at(1, 6, 0))
	h.release <- 0
	h.idle()
	// Inside the window: no checks.
	h.advance(at(1, 2, 30))
	h.expectNoEmergency()
	// After the window they resume.
	h.advance(at(1, 6, 5))
	h.expectEmergency(at(2, 2, 0))
	h.emergencyRelease <- 0
	h.idle()
	if strings.Contains(h.logs.String(), "last run failed") {
		t.Errorf("log:\n%s", h.logs)
	}
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// emergency.enabled: false – no checks.
func TestDaemonEmergencyDisabled(t *testing.T) {
	h := newHarness(t, at(0, 12, 0), "02:00-06:00")
	off := false
	h.cfg.Emergency.Enabled = &off
	h.emergency = true
	h.start(nil)
	h.advance(at(0, 12, 5))
	h.advance(at(0, 12, 30))
	h.expectNoEmergency()
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}

// SIGTERM during an emergency run cancels it like a nightly run.
func TestDaemonEmergencyStop(t *testing.T) {
	h := newHarness(t, at(0, 12, 0), "02:00-06:00")
	h.emergency = true
	h.start(nil)
	h.advance(at(0, 12, 5))
	h.expectEmergency(at(1, 2, 0))
	h.signal(syscall.SIGTERM)
	h.expectExit(0)
}
