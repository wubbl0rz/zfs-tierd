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
	KernelNFSMsg = "the kernel NFS server exports files of this dataset with NFSv3 enabled: files written over NFSv3 are seen " +
		"as open only while nfsd keeps them open (about 2 s after a write; NFSv4 opens are seen) and may be moved while written; the data is safe (concurrent writes win) and a file " +
		"changed during a zfs rewrite -P is rewritten without -P (incremental sends stay complete)"
	KernelNFSFix = "NFSv4 only: set vers3=n in the [nfsd] section of /etc/nfs.conf, then systemctl restart nfs-server   # optional"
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
	for _, x := range []struct{ server, msg, fix string }{
		{scan.ServerNFSv3, KernelNFSMsg, KernelNFSFix},
	} {
		paths := by[x.server]
		if len(paths) == 0 {
			continue
		}
		out = append(out, PatternMsg{Level: slog.LevelInfo, Msg: x.msg, Fix: x.fix,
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
