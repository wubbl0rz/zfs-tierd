package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// cmdStatusShort prints status --short: one line per pool on w.
func cmdStatusShort(ctx context.Context, log *slog.Logger, w io.Writer, c *zfs.Client, cfg *config.Config, lockPath string) int {
	return statusShortWith(ctx, log, w, cfg, statusSourcesFor(log, c, lockPath), time.Now())
}

// statusShortWith is status --short with the readers src at now. The
// lines go to w in every log format: they are made for scripts.
func statusShortWith(ctx context.Context, log *slog.Logger, w io.Writer, cfg *config.Config, src statusSources, now time.Time) int {
	si := gatherStatus(ctx, log, cfg, src, 0, now)
	for _, l := range si.shortLines() {
		fmt.Fprintln(w, l)
	}
	return statusExit(log, si)
}

// shortLines are the lines of status --short, one per pool:
// "tank: SSD 62%, HDDs 10%, last run ok 41G, next Thu 17 Dec 02:00".
// Trouble shows as words: "pool SUSPENDED", "full", "last run failed",
// "daemon failed", "open window", "config changed", "config invalid",
// "metrics not served", "state unreadable".
func (si *statusInfo) shortLines() []string {
	last := "no run yet"
	if r := si.last; r != nil {
		last = "last run " + r.Result
		if r.Result != runlog.ResultFailed {
			last += " " + ui.Bytes(r.Bytes)
		}
	}
	if p := si.problems; p != nil && !p.None() {
		if p.Kind == runlog.KindDryRun {
			// Not the counts of the last run (there is none, or an
			// old record).
			last += ", dry run: " + problemCounts(p)
		} else {
			last += ", " + problemCounts(p)
		}
	}
	next := "next " + ui.WhenAt(si.nextWindow, si.now)
	switch state, _ := si.daemonState(); {
	case si.runActive:
		next = "run in progress"
	case state == "failed" || state == "not running":
		next = "daemon " + state
	case si.inWindow:
		next = "in the schedule until " + si.windowEnd.Format("15:04")
	}
	lines := make([]string, 0, len(si.pools))
	for _, ps := range si.pools {
		f := []string{ps.shortFill()}
		if ps.unreachable() != nil {
			f = append(f, "pool "+ps.state)
		}
		if ps.fullText() == "full" {
			f = append(f, "full")
		}
		if ps.err == nil && ps.hddSize > 0 {
			f = append(f, fmt.Sprintf("HDDs %.0f%%", float64(ps.hddUsed)*100/float64(ps.hddSize)))
		}
		f = append(f, last, next)
		if !si.runActive && hasPool(si.windows, ps.pool) {
			f = append(f, "open window")
		}
		if hasPool(si.markers, ps.pool) {
			f = append(f, "correction marker")
		}
		if hasPool(si.night, ps.pool) {
			f = append(f, "unfinished night")
		}
		switch {
		case si.daemon.changed:
			f = append(f, "config changed")
		case si.daemon.invalid != nil:
			f = append(f, "config invalid")
		}
		if si.metricsDown != nil {
			f = append(f, "metrics not served")
		}
		if len(si.errs) > 0 {
			f = append(f, "state unreadable")
		}
		lines = append(lines, ps.pool+": "+strings.Join(f, ", "))
	}
	return lines
}

// shortFill is "SSD 62%", "SSD unknown" or "no SSD", like fillText.
func (ps poolStatus) shortFill() string {
	switch {
	case ps.err != nil:
		return "SSD unknown"
	case ps.noSSD():
		return "no SSD"
	}
	return fmt.Sprintf("SSD %.0f%%", emergency.FillPct(ps.sp))
}

// hasPool reports whether one of names (pools or datasets) is on pool.
func hasPool(names []string, pool string) bool {
	for _, n := range names {
		if p, _, _ := strings.Cut(n, "/"); p == pool {
			return true
		}
	}
	return false
}
