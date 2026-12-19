package main

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/zfs"
)

// statusDoc is the document of status --json (guide/status.md).
type statusDoc struct {
	Version          int               `json:"version"`
	Time             jsonTime          `json:"time"`
	Pools            []poolDoc         `json:"pools"`
	EmergencyDays    int               `json:"emergency_days"`
	LastRun          *runDoc           `json:"last_run"`
	Daemon           daemonDoc         `json:"daemon"`
	Metrics          *metricsStatusDoc `json:"metrics"`
	RunActive        bool              `json:"run_active"`
	RunPID           *int              `json:"run_pid"`
	Schedule         string            `json:"schedule"`
	InSchedule       bool              `json:"in_schedule"`
	ScheduleEnd      jsonTime          `json:"schedule_end"`
	NextSchedule     jsonTime          `json:"next_schedule"`
	Datasets         int               `json:"datasets"`
	DisabledDatasets int               `json:"disabled_datasets"`
	Placement        []placedDoc       `json:"placement"`
	Problems         *problemsDoc      `json:"problems"`
	OpenWindows      []string          `json:"open_windows"`
	Markers          []string          `json:"correction_markers"`
	UnfinishedNights []string          `json:"unfinished_nights"`
	KeptOnSSD        []keptDoc         `json:"kept_on_ssd"`
	PinnedOnSSD      []pinnedDoc       `json:"pinned_on_ssd"`
	Days             int               `json:"days"`
	Runs             []runDoc          `json:"runs"`
}

// poolDoc is one pool: the SSD fill and its forecast. The forecast
// fields are null while the samples are too few (the *_nights_needed
// fields say how many nightly runs are missing) or nothing grows.
type poolDoc struct {
	Pool  string  `json:"pool"`
	Error *string `json:"error"`
	// State is the pool's state (null: unknown); Problem names a pool
	// whose datasets cannot be read (SUSPENDED …), with its Fixes.
	State              *string        `json:"state"`
	Problem            *string        `json:"problem"`
	Fixes              []string       `json:"fixes"`
	HasSSD             bool           `json:"has_ssd"`
	SSDSizeBytes       uint64         `json:"ssd_size_bytes"`
	SSDUsedBytes       uint64         `json:"ssd_used_bytes"`
	DataLimitBytes     uint64         `json:"data_limit_bytes"`
	FillPercent        *float64       `json:"fill_percent"`
	HDDSizeBytes       uint64         `json:"hdd_size_bytes"`
	HDDUsedBytes       uint64         `json:"hdd_used_bytes"`
	HDDFillPercent     *float64       `json:"hdd_fill_percent"`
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
	ToSSDFiles      int      `json:"to_ssd_files"`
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
	// ConfigInvalidSince: the daemon's config file is invalid since then.
	ConfigInvalidSince jsonTime `json:"config_invalid_since"`
	// ConfigChanged: the config file changed since the daemon read it.
	ConfigChanged bool `json:"config_changed"`
}

// metricsStatusDoc is the metrics endpoint of metrics.listen (null: off).
type metricsStatusDoc struct {
	Listen string `json:"listen"`
	URL    string `json:"url"`
	// Served: the daemon runs and listens there.
	Served         bool     `json:"served"`
	Error          *string  `json:"error"`
	NotServedSince jsonTime `json:"not_served_since"`
}

// placedDoc is a dataset with where its data was after the last run
// that planned it; null bytes and run_started if none did or it is
// disabled.
type placedDoc struct {
	Dataset    string   `json:"dataset"`
	Enabled    bool     `json:"enabled"`
	SSDBytes   *uint64  `json:"ssd_bytes"`
	HDDBytes   *uint64  `json:"hdd_bytes"`
	RunStarted jsonTime `json:"run_started"`
}

// problemsDoc are the warnings and errors of the last run.
type problemsDoc struct {
	Kind     string       `json:"kind"` // night, emergency, manual, dry-run
	Started  jsonTime     `json:"started"`
	Warnings int          `json:"warnings"`
	Errors   int          `json:"errors"`
	Messages []problemDoc `json:"messages"`
}

// problemDoc is one warning or error of the last run.
type problemDoc struct {
	Level   string   `json:"level"` // warn or error
	Message string   `json:"message"`
	Error   *string  `json:"error"`
	Fixes   []string `json:"fixes"` // in order, [] if none
}

// keptDoc is one path of the keep list.
type keptDoc struct {
	Path  string   `json:"path"`
	Until jsonTime `json:"until"`
}

// pinnedDoc is one pin of the keep list.
type pinnedDoc struct {
	Path string `json:"path"`
}

// cmdStatusJSON is status --json: the status as one JSON document on w.
// Exit 1 if a state file cannot be read; the document is written then
// too, without what could not be read.
func cmdStatusJSON(ctx context.Context, log *slog.Logger, w io.Writer, c *zfs.Client, cfg *config.Config, lockPath string, days int) int {
	return statusJSONWith(ctx, log, w, cfg, statusSourcesFor(log, c, lockPath), days, time.Now())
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
	if len(si.errs) > 0 || si.unreachable() {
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
		UnfinishedNights: nonNil(si.night), KeptOnSSD: []keptDoc{}, PinnedOnSSD: []pinnedDoc{}, Runs: []runDoc{}, Placement: []placedDoc{}}
	for _, dp := range si.placed {
		pd := placedDoc{Dataset: dp.name, Enabled: dp.enabled}
		if p := dp.placed; p != nil {
			pd.SSDBytes, pd.HDDBytes, pd.RunStarted = &p.SSD, &p.HDD, jsonTime(dp.at)
		}
		d.Placement = append(d.Placement, pd)
	}
	if p := si.problems; p != nil {
		d.Problems = &problemsDoc{Kind: p.Kind, Started: jsonTime(p.Started), Warnings: p.Warnings, Errors: p.Errors,
			Messages: []problemDoc{}}
		for _, m := range p.List {
			d.Problems.Messages = append(d.Problems.Messages, problemDoc{Level: m.Level, Message: m.Message, Error: optString(m.Err),
				Fixes: nonNil(slices.Clone(m.Fixes))})
		}
	}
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
	if dm.invalid != nil {
		d.Daemon.ConfigInvalidSince = jsonTime(dm.invalid.Since)
	}
	d.Daemon.ConfigChanged = dm.changed
	if si.metricsListen != "" {
		m := &metricsStatusDoc{Listen: si.metricsListen, URL: metricsURL(si.metricsListen), Served: dm.running && si.metricsDown == nil}
		if md := si.metricsDown; md != nil {
			m.Error, m.NotServedSince = optString(md.Err), jsonTime(md.Since)
		}
		d.Metrics = m
	}
	_, fix := si.daemonState()
	d.Daemon.Fix = optString(fix)
	for _, k := range si.kept {
		d.KeptOnSSD = append(d.KeptOnSSD, keptDoc{Path: k.path, Until: jsonTime(k.back)})
	}
	for _, p := range si.pinned {
		d.PinnedOnSSD = append(d.PinnedOnSSD, pinnedDoc{Path: p})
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
		EmergencyRuns: []emergencyDoc{}, State: optString(ps.state), Fixes: []string{}}
	if u := ps.unreachable(); u != nil {
		d.Problem, d.Fixes = optString(u.Msg()), []string{unreachableFix(ps.pool)}
	}
	if ps.err != nil {
		d.Error = optString(ps.err.Error())
	} else {
		d.SSDSizeBytes, d.SSDUsedBytes, d.DataLimitBytes = ps.sp.Size, ps.sp.Alloc, ps.sp.DataLimit()
		d.HDDSizeBytes, d.HDDUsedBytes = ps.hddSize, ps.hddUsed
		if ps.hddSize > 0 {
			p := jsonPct(float64(ps.hddUsed) * 100 / float64(ps.hddSize))
			d.HDDFillPercent = &p
		}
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
		MovedFiles: r.Files, MovedBytes: r.Bytes, ToSSDFiles: r.ToSSD, Skipped: r.Skipped,
		Warnings: r.Warnings, Errors: r.Errors}
}
