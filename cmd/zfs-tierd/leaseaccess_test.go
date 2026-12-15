package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
)

// A failed self-test of the open-file detection is an
// ERROR with cause and fix, and dry run (like every run) plans nothing.
func TestProcVisible(t *testing.T) {
	old := leaseAccess
	defer func() { leaseAccess = old }()
	leaseAccess = func() error { return &scan.BlindError{Cause: "CAP_LEASE is missing"} }
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tiertest/data\n"))
	if err != nil {
		t.Fatal(err)
	}
	// No zfs client is needed: the run stops before the first plan.
	if code := cmdDryRun(context.Background(), log, nil, nil, cfg, ""); code != 1 {
		t.Errorf("exit %d", code)
	}
	s := logs.String()
	if !strings.Contains(s, "level=ERROR") || !strings.Contains(s, scan.BlindMsg) ||
		!strings.Contains(s, `cause="CAP_LEASE is missing"`) || !strings.Contains(s, "fix=") {
		t.Errorf("log:\n%s", s)
	}
	leaseAccess = func() error { return nil }
	if !selfTest(log) {
		t.Error("visible: false")
	}
}

// A blocked openat2 (a seccomp filter) is an ERROR with cause and fix,
// and dry run plans nothing.
func TestOpenat2Blocked(t *testing.T) {
	old := openat2Access
	defer func() { openat2Access = old }()
	openat2Access = func() error { return &scan.Openat2Error{Cause: "ENOSYS: function not implemented"} }
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tiertest/data\n"))
	if err != nil {
		t.Fatal(err)
	}
	if code := cmdDryRun(context.Background(), log, nil, nil, cfg, ""); code != 1 {
		t.Errorf("exit %d", code)
	}
	s := logs.String()
	if !strings.Contains(s, "level=ERROR") || !strings.Contains(s, scan.Openat2Msg) ||
		!strings.Contains(s, `cause="ENOSYS: function not implemented"`) || !strings.Contains(s, `fix="systemctl edit zfs-tierd   # allow openat2"`) {
		t.Errorf("log:\n%s", s)
	}
}

// Without CAP_SYS_PTRACE the self-test warns and the run goes on.
func TestSendBlind(t *testing.T) {
	oldS, oldL, oldO := sendAccess, leaseAccess, openat2Access
	defer func() { sendAccess, leaseAccess, openat2Access = oldS, oldL, oldO }()
	leaseAccess = func() error { return nil }
	openat2Access = func() error { return nil }
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	sendAccess = func() bool { return false }
	if !selfTest(log) {
		t.Error("a missing CAP_SYS_PTRACE stops the run")
	}
	if s := logs.String(); !strings.Contains(s, "level=WARN") || !strings.Contains(s, scan.SendBlindMsg) || !strings.Contains(s, "CAP_SYS_PTRACE") {
		t.Errorf("log:\n%s", s)
	}
	logs.Reset()
	sendAccess = func() bool { return true }
	selfTest(log)
	if strings.Contains(logs.String(), scan.SendBlindMsg) {
		t.Errorf("warned with CAP_SYS_PTRACE:\n%s", logs.String())
	}
}

// Missing CAP_SYS_ADMIN or CAP_DAC_OVERRIDE is an ERROR naming them
// with the fix, and dry run plans nothing; a missing CAP_FOWNER only
// warns.
func TestCapsMissing(t *testing.T) {
	oldC, oldF, oldL, oldO, oldS := capsAccess, fownerAccess, leaseAccess, openat2Access, sendAccess
	defer func() {
		capsAccess, fownerAccess, leaseAccess, openat2Access, sendAccess = oldC, oldF, oldL, oldO, oldS
	}()
	leaseAccess = func() error { return nil }
	openat2Access = func() error { return nil }
	sendAccess = func() bool { return true }
	capsAccess = func() error { return &scan.CapsError{Cause: "CAP_DAC_OVERRIDE is missing"} }
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tiertest/data\n"))
	if err != nil {
		t.Fatal(err)
	}
	// No zfs client is needed: the run stops before the first plan.
	if code := cmdDryRun(context.Background(), log, nil, nil, cfg, ""); code != 1 {
		t.Errorf("exit %d", code)
	}
	s := logs.String()
	if !strings.Contains(s, "level=ERROR") || !strings.Contains(s, scan.CapsMsg) ||
		!strings.Contains(s, `cause="CAP_DAC_OVERRIDE is missing"`) || !strings.Contains(s, "# keep CAP_SYS_ADMIN") {
		t.Errorf("log:\n%s", s)
	}
	logs.Reset()
	capsAccess = func() error { return nil }
	fownerAccess = func() bool { return false }
	if !selfTest(log) {
		t.Error("a missing CAP_FOWNER stops the run")
	}
	if s := logs.String(); !strings.Contains(s, "level=WARN") || !strings.Contains(s, scan.FownerMsg) {
		t.Errorf("log:\n%s", s)
	}
}
