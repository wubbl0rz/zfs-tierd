package main

import (
	"context"
	"io"
	"log/slog"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/zfs"
)

// statusDoc is the document of status --json (guide/status.md).
type statusDoc struct {
	Version          int       `json:"version"`
	Time             jsonTime  `json:"time"`
	Pools            []poolDoc `json:"pools"`
	EmergencyDays    int       `json:"emergency_days"`
	LastRun          *runDoc   `json:"last_run"`
	Daemon           daemonDoc `json:"daemon"`
	RunActive        bool      `json:"run_active"`
	RunPID           *int      `json:"run_pid"`
	Schedule         string    `json:"schedule"`
	InSchedule       bool      `json:"in_schedule"`
	ScheduleEnd      jsonTime  `json:"schedule_end"`
	NextSchedule     jsonTime  `json:"next_schedule"`
	Datasets         int       `json:"datasets"`
	DisabledDatasets int       `json:"disabled_datasets"`
	OpenWindows      []string  `json:"open_windows"`
	Markers          []string  `json:"correction_markers"`
	UnfinishedNights []string  `json:"unfinished_nights"`
	KeptOnSSD        []keptDoc `json:"kept_on_ssd"`
	Days             int       `json:"days"`
	Runs             []runDoc  `json:"runs"`
}

// poolDoc is one pool: the SSD fill and its forecast. The forecast
// fields are null while the samples are too few (the *_nights_needed
// fields say how many nightly runs are missing) or nothing grows.
type poolDoc struct {
	Pool               string         `json:"pool"`
	Error              *string        `json:"error"`
	HasSSD             bool           `json:"has_ssd"`
	SSDSizeBytes       uint64         `json:"ssd_size_bytes"`
	SSDUsedBytes       uint64         `json:"ssd_used_bytes"`
	DataLimitBytes     uint64         `json:"data_limit_bytes"`
	FillPercent        *float64       `json:"fill_percent"`
	WritesPerDayBytes  *int64         `json:"writes_per_day_bytes"`
	WritesNightsNeeded int            `json:"writes_nights_needed"`
	RoomBytes          *int64         `json:"room_bytes"`
	RoomDays           *float64       `json:"room_days"`
	Full               bool           `json:"full"`
	FullInDays         *float64       `json:"full_in_days"`
	FullNightsNeeded   int            `json:"full_nights_needed"`
	EmergencyRuns      []emergencyDoc `json:"emergency_runs"`
}

// emergencyDoc is one emergency run of a pool.
type emergencyDoc struct {
	Started           jsonTime `json:"started"`
	Ended             jsonTime `json:"ended"`
	FillBeforePercent float64  `json:"fill_before_percent"`
	FillAfterPercent  float64  `json:"fill_after_percent"`
	MovedBytes        uint64   `json:"moved_bytes"`
	Outcome           string   `json:"outcome"`
}

// runDoc is one run of the history.
type runDoc struct {
	Kind            string   `json:"kind"`
	Pools           []string `json:"pools"`
	Started         jsonTime `json:"started"`
	Ended           jsonTime `json:"ended"`
	DurationSeconds int64    `json:"duration_seconds"`
	Result          string   `json:"result"`
	ExitCode        int      `json:"exit_code"`
	MovedFiles      int      `json:"moved_files"`
	MovedBytes      uint64   `json:"moved_bytes"`
	CorrectedFiles  int      `json:"corrected_files"`
	Skipped         int      `json:"skipped"`
	Warnings        int      `json:"warnings"`
	Errors          int      `json:"errors"`
}

// daemonDoc is what systemd and the daemon lock tell.
type daemonDoc struct {
	Unit       bool    `json:"unit"`
	UnitState  *string `json:"unit_state"`
	StatusText *string `json:"status_text"`
	Running    bool    `json:"running"`
	PID        *int    `json:"pid"`
	Fix        *string `json:"fix"`
}

// keptDoc is one path of the keep list.
type keptDoc struct {
	Path  string   `json:"path"`
	Until jsonTime `json:"until"`
}

// cmdStatusJSON is status --json: the status as one JSON document on w.
// Exit 1 if a state file cannot be read; the document is written then
// too, without what could not be read.
func cmdStatusJSON(ctx context.Context, log *slog.Logger, w io.Writer, c *zfs.Client, cfg *config.Config, lockPath string, days int) int {
	src := statusSources{
		special:  func(ctx context.Context, pool string) (mover.Special, error) { return readSpecial(ctx, c, pool) },
		windows:  c.OpenWindows,
		markers:  c.Markers,
		systemd:  systemctlShow,
		holder:   func(p string) (int, bool) { return runActive(log, p) },
		lockPath: lockPath,
	}
	return statusJSONWith(ctx, log, w, cfg, src, days, time.Now())
}

// statusJSONWith is status --json with the readers src at now.
func statusJSONWith(ctx context.Context, log *slog.Logger, w io.Writer, cfg *config.Config, src statusSources, days int, now time.Time) int {
	si := gatherStatus(ctx, log, cfg, src, days, now)
	code := 0
	if err := writeJSON(w, si.doc()); err != nil {
		log.Error("cannot write the JSON document", "err", err)
		code = 1
	}
	for _, err := range si.errs {
		log.Error("cannot read the state", "err", err)
	}
	if len(si.errs) > 0 {
		code = 1
	}
	return code
}

// doc is the status as the document of status --json.
func (si *statusInfo) doc() statusDoc {
	d := statusDoc{Version: jsonVersion, Time: jsonTime(si.now), EmergencyDays: si.emergencyDays,
		Schedule: si.schedule, InSchedule: si.inWindow, NextSchedule: jsonTime(si.nextWindow),
		Datasets: si.datasets, DisabledDatasets: si.disabled, RunActive: si.runActive, Days: si.days,
		Pools: []poolDoc{}, OpenWindows: nonNil(si.windows), Markers: nonNil(si.markers),
		UnfinishedNights: nonNil(si.night), KeptOnSSD: []keptDoc{}, Runs: []runDoc{}}
	if si.inWindow {
		d.ScheduleEnd = jsonTime(si.windowEnd)
	}
	if si.runActive {
		d.RunPID = &si.runPID
	}
	for _, ps := range si.pools {
		d.Pools = append(d.Pools, ps.doc())
	}
	if si.last != nil {
		r := runDocOf(*si.last)
		d.LastRun = &r
	}
	dm := si.daemon
	d.Daemon = daemonDoc{Unit: dm.unit, Running: dm.running}
	if dm.unit {
		d.Daemon.UnitState, d.Daemon.StatusText = optString(dm.active), optString(dm.text)
	}
	if dm.running {
		d.Daemon.PID = &dm.pid
	}
	_, fix := si.daemonState()
	d.Daemon.Fix = optString(fix)
	for _, k := range si.kept {
		d.KeptOnSSD = append(d.KeptOnSSD, keptDoc{Path: k.path, Until: jsonTime(k.back)})
	}
	for _, r := range si.runs {
		d.Runs = append(d.Runs, runDocOf(r))
	}
	return d
}

// doc is the pool's row of the status screen in numbers: the cells
// that say "after 2 nights", "none" or "-" are null.
func (ps poolStatus) doc() poolDoc {
	d := poolDoc{Pool: ps.pool, WritesNightsNeeded: ps.writeNights(), FullNightsNeeded: ps.fullNights(),
		EmergencyRuns: []emergencyDoc{}}
	if ps.err != nil {
		d.Error = optString(ps.err.Error())
	} else {
		d.SSDSizeBytes, d.SSDUsedBytes, d.DataLimitBytes = ps.sp.Size, ps.sp.Alloc, ps.sp.DataLimit()
		if d.HasSSD = ps.sp.Size > 0 && ps.sp.DataLimit() > 0; d.HasSSD {
			p := jsonPct(emergency.FillPct(ps.sp))
			d.FillPercent = &p
		}
	}
	t := ps.trend
	if d.WritesNightsNeeded == 0 {
		b := int64(max(t.PerDay, 0))
		d.WritesPerDayBytes = &b
	}
	if ps.hasTrend {
		room := max(t.Room, 0)
		d.RoomBytes = &room
	}
	if d.WritesNightsNeeded == 0 && t.Room > 0 && t.PerDay > 0 {
		days := jsonDays(t.RoomDays)
		d.RoomDays = &days
	}
	d.Full = ps.hasTrend && t.Room <= 0
	if !d.Full && d.FullNightsNeeded == 0 && t.NightPerDay > 0 {
		days := jsonDays(t.FullDays)
		d.FullInDays = &days
	}
	for _, r := range ps.emergency {
		d.EmergencyRuns = append(d.EmergencyRuns, emergencyDoc{Started: jsonTime(r.Started), Ended: jsonTime(r.Ended),
			FillBeforePercent: jsonPct(r.FillBefore), FillAfterPercent: jsonPct(r.FillAfter), MovedBytes: r.Moved, Outcome: r.Outcome})
	}
	return d
}

// runDocOf is a run of the history in the documents.
func runDocOf(r runlog.Run) runDoc {
	return runDoc{Kind: r.Kind, Pools: nonNil(r.Pools), Started: jsonTime(r.Started), Ended: jsonTime(r.Ended),
		DurationSeconds: jsonSeconds(r.Duration()), Result: r.Result, ExitCode: r.ExitCode,
		MovedFiles: r.Files, MovedBytes: r.Bytes, CorrectedFiles: r.Corrected, Skipped: r.Skipped,
		Warnings: r.Warnings, Errors: r.Errors}
}
