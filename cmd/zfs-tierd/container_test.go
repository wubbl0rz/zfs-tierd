package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"zfs-tierd/internal/container"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/ui"
)

// Inside a container every command that touches pools stops with exit 2
// and the reason; check shows it as its error.
func TestRefuseContainer(t *testing.T) {
	lxc := func() (container.Result, bool) {
		return container.Result{Name: "lxc", By: "systemd-detect-virt --container"}, true
	}
	host := func() (container.Result, bool) { return container.Result{}, false }

	for _, cmd := range []string{"run-once", "dry-run", "daemon", "config", "config add", "recover", "check"} {
		var logs bytes.Buffer
		log := slog.New(slog.NewTextHandler(&logs, nil))
		code, refused := refuseContainer(log, nil, cmd, lxc)
		if code != 2 || !refused || !strings.Contains(logs.String(), "level=ERROR") ||
			!strings.Contains(logs.String(), "running inside a container (lxc, detected by systemd-detect-virt --container) is not supported") ||
			!strings.Contains(logs.String(), "fix=\"run zfs-tierd on the host") {
			t.Errorf("%s: code %d refused %v\n%s", cmd, code, refused, logs.String())
		}
		if code, refused := refuseContainer(log, nil, cmd, host); code != 0 || refused {
			t.Errorf("%s on the host: code %d refused %v", cmd, code, refused)
		}
	}

	// Human check output: the error with its fix, nothing else.
	var buf bytes.Buffer
	out := ui.New(&buf, &buf, false, false, false)
	log := slog.New(logx.NewPretty(out.LogWriter(), slog.LevelWarn, false))
	if code, _ := refuseContainer(log, out, "check", lxc); code != 2 {
		t.Errorf("check: code %d", code)
	}
	want := "error: " + container.Result{Name: "lxc", By: "systemd-detect-virt --container"}.Msg() + "\n  " + container.Fix + "\n\n1 error\n"
	if buf.String() != want {
		t.Errorf("check output:\n%s\nwant:\n%s", buf.String(), want)
	}
}
