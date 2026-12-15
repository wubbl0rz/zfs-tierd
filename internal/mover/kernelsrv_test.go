package mover

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
)

// One INFO per kernel file server exporting a path of the
// tree, with the paths; shares elsewhere are left out.
func TestKernelShareMsgs(t *testing.T) {
	shares := []scan.KernelShare{
		{Server: scan.ServerNFSv3, Path: "/tank/data/nfs"},
		{Server: scan.ServerNFSv3, Path: "/tank"},
		{Server: scan.ServerNFSv3, Path: "/srv"},
	}
	ms := KernelShareMsgs("tank/data", []string{"/tank/data", "/mnt/away"}, shares)
	if len(ms) != 1 || ms[0].Msg != KernelNFSMsg {
		t.Fatalf("msgs = %+v", ms)
	}
	if ms[0].Level != slog.LevelInfo || ms[0].Text != KernelNFSMsg+": /tank/data/nfs, /tank" || ms[0].Fix != KernelNFSFix {
		t.Errorf("nfs = %+v", ms[0])
	}
	if len(KernelShareMsgs("tank/data", []string{"/tank/data"}, shares[2:3])) != 0 {
		t.Error("share outside the tree reported")
	}
	// The plan logs them.
	var logs bytes.Buffer
	e := &Env{Log: slog.New(slog.NewTextHandler(&logs, nil)), KernelShares: func() []scan.KernelShare { return shares }}
	e.logKernelShares(&Plan{Dataset: config.Dataset{Name: "tank/data"}, Members: []*Member{{Name: "tank/data", Mountpoint: "/tank/data"}}})
	if !strings.Contains(logs.String(), "exports=\"/tank/data/nfs, /tank\"") {
		t.Errorf("logs:\n%s", logs.String())
	}
}
