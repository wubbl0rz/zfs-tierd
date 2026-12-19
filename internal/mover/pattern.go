package mover

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"

	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/zfs"
)

// Pattern rules, like .gitignore:
//
//   - A pattern is matched against the file's path relative to the
//     dataset's mountpoint AND against every directory above the file:
//     a pattern that matches a directory pins everything below it
//     ("projects/current", "cache/", "*.d").
//   - A pattern with a "/" at its start or in the middle is anchored at
//     the mountpoint ("projects/current", "a/*/b"); one without (a
//     trailing "/" does not count) matches a single name at any depth
//     ("*.tmp", "node_modules", "cache/").
//   - A trailing "/" matches directories only ("cache/": everything
//     below any directory named cache, not a file named cache).
//   - "*", "?", "[...]" and "**" as in doublestar globs.
//   - Not like .gitignore: no negation ("!"), no leading "/", no "./"
//     (config errors, config.Validate).
//   - On a filesystem with casesensitivity=insensitive or mixed (SMB
//     shares) matching ignores case.

// globMatch is doublestar.Match; tests count its work.
var globMatch = doublestar.Match

// matchPattern reports whether pattern p matches the file at rel
// (slash-separated, relative) or a directory above it. fold matches
// without regard to case.
func matchPattern(p string, fold bool, rel string) bool {
	if fold {
		p, rel = strings.ToLower(p), strings.ToLower(rel)
	}
	dirOnly := strings.HasSuffix(p, "/")
	p = strings.TrimSuffix(p, "/")
	anchored := strings.Contains(p, "/")
	if anchored && fixedDepth(p) {
		// Only the path with as many components as p can match: one
		// glob instead of one per directory above the file (O(depth²)).
		end, n := 0, strings.Count(p, "/")
		for range n + 1 {
			i := strings.IndexByte(rel[end:], '/')
			if i < 0 {
				end = -1
				break
			}
			end += i + 1
		}
		var subject string
		switch {
		case end > 0:
			subject = rel[:end-1] // a directory above the file
		case strings.Count(rel, "/") == n && !dirOnly:
			subject = rel // the file itself
		default:
			return false
		}
		ok, _ := globMatch(p, subject)
		return ok
	}
	comps := strings.Split(rel, "/")
	// subject i is the path (anchored) or the name (not anchored) of
	// the i-th component: directories first, the file last.
	end := 0
	for i, c := range comps {
		end += len(c)
		if i == len(comps)-1 && dirOnly {
			break // the file itself is no directory
		}
		subject := c
		if anchored {
			subject = rel[:end]
		}
		if ok, _ := globMatch(p, subject); ok {
			return true
		}
		end++ // the "/"
	}
	return false
}

// fixedDepth reports whether every path p matches has as many components
// as p: no "**" (any number of them), no alternatives, classes or escapes
// (they may hold or match a "/").
func fixedDepth(p string) bool {
	return !strings.Contains(p, "**") && !strings.ContainsAny(p, "[{\\")
}

// matchAny reports whether a pattern matches any of the paths (hard
// links: any path pins the file).
func matchAny(patterns []string, fold bool, paths []string) bool {
	for _, p := range patterns {
		for _, rel := range paths {
			if matchPattern(p, fold, rel) {
				return true
			}
		}
	}
	return false
}

// countPinned is matchAny that also counts, per pattern, the files it
// matches (counts has one entry per pattern; nil: no counting).
func countPinned(patterns []string, fold bool, paths []string, counts []int) bool {
	if counts == nil {
		return matchAny(patterns, fold, paths)
	}
	any := false
	for i, p := range patterns {
		for _, rel := range paths {
			if matchPattern(p, fold, rel) {
				counts[i]++
				any = true
				break
			}
		}
	}
	return any
}

// Fold reports whether file names on a filesystem with these properties
// (casesensitivity) are matched without regard to case.
func Fold(props map[string]zfs.Prop) bool {
	v := props["casesensitivity"].Value
	return v == "insensitive" || v == "mixed"
}

// PinnedCounts counts the files of the members' trees each pinned
// pattern matches (check --full; the plan counts in Select).
func PinnedCounts(patterns []string, members []*Member) []int {
	counts := make([]int, len(patterns))
	for _, m := range members {
		if m.Tree == nil {
			continue
		}
		for _, f := range m.Tree.All() {
			countPinned(patterns, m.Fold, m.patternPaths(f.Paths), counts)
		}
	}
	return counts
}

// PatternMsg is one log record (or check finding) about the pinned
// patterns.
type PatternMsg struct {
	Level slog.Level
	Msg   string
	Attrs []any
	Fix   string
	// Text is the message with its details for check's human output.
	Text string
}

// Messages of PinnedReport.
const (
	PinnedUnmatchedMsg = "pinned name patterns match no file"
	PinnedNoneMsg      = "pinned pattern matches no file"
)

// PinnedReport is what check --full and every plan (run-once with or without --dry-run,
// daemon) report about the pinned patterns of dataset:
// a WARN for every pattern that names a path (it contains a "/") and
// matched nothing – a typo or a wrong base keeps data off the SSD
// silently otherwise – and one INFO naming the name patterns without
// "/" ("*.tmp") that matched nothing, which is normal (temporary files
// come and go).
func PinnedReport(dataset, mountpoint string, patterns []string, counts []int) []PatternMsg {
	var out []PatternMsg
	var names []string
	for i, p := range patterns {
		if counts[i] == 0 && !strings.Contains(p, "/") {
			names = append(names, strconv.Quote(p))
		}
	}
	if len(names) > 0 {
		verb := "match"
		if len(names) == 1 {
			verb = "matches"
		}
		out = append(out, PatternMsg{Level: slog.LevelInfo, Msg: PinnedUnmatchedMsg,
			Attrs: []any{"dataset", dataset, "patterns", strings.Join(names, ", ")},
			Text:  fmt.Sprintf("pinned %s %s no file", strings.Join(names, ", "), verb)})
	}
	for i, p := range patterns {
		if counts[i] > 0 || !strings.Contains(p, "/") {
			continue
		}
		fix := "zfs-tierd run-once --dry-run -v   # lists the files"
		// The literal part of the pattern: does it exist?
		var lit []string
		for _, c := range strings.Split(strings.TrimSuffix(p, "/"), "/") {
			if strings.ContainsAny(c, "*?[{\\") {
				break
			}
			lit = append(lit, c)
		}
		if len(lit) > 0 {
			fix = "ls -d " + shell.Quote(path.Join(mountpoint, path.Join(lit...))) + "   # does it exist?"
		}
		out = append(out, PatternMsg{Level: slog.LevelWarn, Msg: PinnedNoneMsg,
			Attrs: []any{"dataset", dataset, "pattern", p}, Fix: fix,
			Text: fmt.Sprintf("pinned pattern %q matches no file", p)})
	}
	return out
}

// logMsg logs m.
func (e *Env) logMsg(ctx context.Context, m PatternMsg) {
	attrs := m.Attrs
	if m.Fix != "" {
		attrs = append(attrs[:len(attrs):len(attrs)], "fix", m.Fix)
	}
	e.Log.Log(ctx, m.Level, m.Msg, attrs...)
}

// pinnedHDD sums the bytes of the pinned corrections (rules.pinned and
// pins).
func pinnedHDD(cs []Candidate) uint64 {
	var n uint64
	for _, c := range cs {
		if c.Why == SkipPinned {
			n += c.Bytes
		}
	}
	return n
}

// Messages about files whose age (scan.File.Age) is in the future.
const (
	FutureAgeMsg = "files created or modified in the future: treated as old"
)

// ScanPinBytes returns the size of the files of members a pin of keep
// covers that match none of patterns (ScanTotals counts those): check
// --full adds them to the pinned bytes, as every plan does.
func ScanPinBytes(keep []KeepEntry, dataset string, patterns []string, members []*Member) uint64 {
	at := map[uint64]KeepPlace{}
	for _, m := range members {
		if m.GUID != 0 {
			at[m.GUID] = KeepPlace{Name: m.Name, Mountpoint: m.Mountpoint}
		}
	}
	keep = keepIn(keep, dataset, at)
	var n uint64
	for _, m := range members {
		pin := pinCover(keep, dataset, m.Name, m.Tree)
		if pin == nil {
			continue
		}
		for i, f := range m.Tree.All() {
			if pin[i] >= 0 && !matchAny(patterns, m.Fold, m.patternPaths(f.Paths)) {
				n += uint64(max(f.Size, 0))
			}
		}
	}
	return n
}

// ScanTotals sums, over the scanned members, the size of the pinned
// files and counts the files with an age in the future (check --full;
// the plan counts both in Select), with the first three of them.
func ScanTotals(patterns []string, members []*Member, now time.Time) (pinned uint64, future int, first []string) {
	limit := now.Add(FutureSlack)
	for _, m := range members {
		for _, f := range m.Tree.All() {
			if matchAny(patterns, m.Fold, m.patternPaths(f.Paths)) {
				pinned += uint64(max(f.Size, 0))
			}
			if age, _ := f.Age(); age.After(limit) {
				future++
				if len(first) < 3 {
					first = append(first, m.Show(f.Paths[0]))
				}
			}
		}
	}
	return pinned, future, first
}
