package mover

import (
	"fmt"
	"log/slog"
	"strings"

	"zfs-tierd/internal/scan"
)

// Messages about kernel file servers, whose writers the open-file check
// may not see.
const (
	KernelNFSMsg = "NFSv3 export: files written over NFSv3 may be moved while open (data safe)"
)

// KernelShareMsgs are the INFO records about the kernel file servers
// that export a mountpoint of dataset's tree (or a directory above or
// below one): one per server, with the exported paths.
func KernelShareMsgs(dataset string, mountpoints []string, shares []scan.KernelShare) []PatternMsg {
	by := map[string][]string{}
	for _, s := range scan.SharesUnder(shares, mountpoints) {
		p := s.Path
		if p == "" {
			p = "(config unreadable)"
		}
		by[s.Server] = append(by[s.Server], p)
	}
	var out []PatternMsg
	for _, x := range []struct{ server, msg string }{
		{scan.ServerNFSv3, KernelNFSMsg},
	} {
		paths := by[x.server]
		if len(paths) == 0 {
			continue
		}
		out = append(out, PatternMsg{Level: slog.LevelInfo, Msg: x.msg,
			Attrs: []any{"dataset", dataset, "exports", strings.Join(paths, ", ")},
			Text:  fmt.Sprintf("%s: %s", x.msg, strings.Join(paths, ", "))})
	}
	return out
}

// logKernelShares logs KernelShareMsgs for p.
func (e *Env) logKernelShares(p *Plan) {
	if e.KernelShares == nil {
		return
	}
	shares := e.KernelShares()
	if len(shares) == 0 {
		return
	}
	mps := make([]string, 0, len(p.Members))
	for _, m := range p.Members {
		mps = append(mps, m.Mountpoint)
	}
	for _, m := range KernelShareMsgs(p.Dataset.Name, mps, shares) {
		e.Log.Info(m.Msg, append(m.Attrs[:len(m.Attrs):len(m.Attrs)], "fix", m.Fix)...)
	}
}
