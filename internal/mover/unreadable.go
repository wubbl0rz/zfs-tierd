package mover

import (
	"fmt"
	"log/slog"

	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/shell"
)

// Messages about what the directory scan could not read (scan.Unreadable,
// an I/O error on a damaged pool): check, every plan and the correction
// run report it. The rest of the dataset is moved.
const (
	UnreadableMsg     = "cannot read a directory or file, skipped with everything below it: nothing there is moved or corrected"
	UnreadableMoreMsg = "more unreadable directories or files skipped"
)

// maxUnreadable is how many unreadable paths of a member are reported
// one by one; the rest are counted.
const maxUnreadable = 10

// unreadableFix is the fix of UnreadableMsg on pool.
func unreadableFix(pool string) string {
	return "zpool status -v " + shell.Quote(pool) + "   # lists damaged files; restore them from a backup"
}

// UnreadableReport reports the unreadable paths us of member m of
// dataset on pool: a WARN each for the first maxUnreadable, one WARN
// counting the rest.
func UnreadableReport(dataset, pool string, m *Member, us []scan.Unreadable) []PatternMsg {
	var out []PatternMsg
	for i, u := range us {
		if i == maxUnreadable {
			n := len(us) - maxUnreadable
			out = append(out, PatternMsg{Level: slog.LevelWarn, Msg: UnreadableMoreMsg,
				Attrs: []any{"dataset", dataset, "member", m.Name, "count", n}, Fix: unreadableFix(pool),
				Text: fmt.Sprintf("%s: %d in %s", UnreadableMoreMsg, n, m.Name)})
			break
		}
		abs := m.Tree.Abs(u.Rel)
		out = append(out, PatternMsg{Level: slog.LevelWarn, Msg: UnreadableMsg,
			Attrs: []any{"dataset", dataset, "member", m.Name, "path", abs, "err", u.Err}, Fix: unreadableFix(pool),
			Text: fmt.Sprintf("%s: %s", UnreadableMsg, abs)})
	}
	return out
}

// unreadable counts the paths the directory scan of p's members skipped.
func (p *Plan) unreadable() int {
	n := 0
	for _, m := range p.Members {
		if m.Tree != nil {
			n += len(m.Tree.Unreadable)
		}
	}
	return n
}
