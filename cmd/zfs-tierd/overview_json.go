package main

import (
	"io"
	"log/slog"
	"slices"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
)

// findingDoc is one finding of check, also a pool finding of dataset.
type findingDoc struct {
	Level string `json:"level"` // info, warn or error
	// Scope is the pool or dataset, null for a global finding.
	Scope   *string `json:"scope"`
	Message string  `json:"message"`
	// Note: an info finding the human output shows.
	Note  bool     `json:"note"`
	Fixes []string `json:"fixes"`
}

// levelName is the level of a finding in the documents.
func levelName(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "error"
	case l >= slog.LevelWarn:
		return "warn"
	}
	return "info"
}

func findingDocOf(f check.Finding) findingDoc {
	return findingDoc{Level: levelName(f.Level), Scope: optString(f.Scope), Message: f.Text(), Note: f.Note,
		Fixes: nonNil(slices.Clone(f.Fix))}
}

func findingDocs(fs []check.Finding) []findingDoc {
	ds := []findingDoc{}
	for _, f := range fs {
		ds = append(ds, findingDocOf(f))
	}
	return ds
}

// checkDoc is the document of check --json (guide/check.md).
type checkDoc struct {
	Version int      `json:"version"`
	Time    jsonTime `json:"time"`
	// ZFSVersion and KmodVersion: OpenZFS userland and kernel module.
	ZFSVersion        *string       `json:"zfs_version"`
	KmodVersion       *string       `json:"kmod_version"`
	RewritePhysical   *bool         `json:"rewrite_physical"`
	RewriteSkipCloned *bool         `json:"rewrite_skip_cloned"`
	FilesScanned      bool          `json:"files_scanned"`
	Rows              []checkRowDoc `json:"rows"`
	Findings          []findingDoc  `json:"findings"`
	Errors            int           `json:"errors"`
	Warnings          int           `json:"warnings"`
}

// checkRowDoc is a row of the check table: a pool or a dataset.
type checkRowDoc struct {
	Name    string   `json:"name"`
	Type    string   `json:"type"` // pool or dataset
	Special *string  `json:"special"`
	Fill    *float64 `json:"fill_percent"`
	// Used and Limit of a pool's SSD, null for a dataset.
	Used  *uint64 `json:"ssd_used_bytes"`
	Limit *uint64 `json:"data_limit_bytes"`
	SSB   *uint64 `json:"special_small_blocks_bytes"`
	// Filesystems of a dataset's tree, null if unknown.
	Filesystems *int   `json:"filesystems"`
	Status      string `json:"status"`
}

// checkDocOf is the check report r at now as the document of check --json.
func checkDocOf(r *check.Report, now time.Time) checkDoc {
	d := checkDoc{Version: jsonVersion, Time: jsonTime(now), ZFSVersion: optString(r.Userland), KmodVersion: optString(r.Kmod),
		RewritePhysical: r.RewriteP, RewriteSkipCloned: r.RewriteC, FilesScanned: r.FilesScanned,
		Rows: []checkRowDoc{}, Findings: findingDocs(r.Findings), Errors: r.Errors(), Warnings: r.Warnings()}
	for _, row := range r.Rows {
		rd := checkRowDoc{Name: row.Name, Type: row.Type, Special: optString(row.Special), Status: row.Status, SSB: row.SSBBytes,
			Used: row.FillUsed, Limit: row.FillLimit}
		if row.FillPct != nil {
			p := jsonPct(*row.FillPct)
			rd.Fill = &p
		}
		if row.Filesystems > 0 {
			n := row.Filesystems
			rd.Filesystems = &n
		}
		d.Rows = append(d.Rows, rd)
	}
	return d
}

// datasetDoc is the document of dataset --json (guide/dataset.md).
type datasetDoc struct {
	Version      int             `json:"version"`
	Time         jsonTime        `json:"time"`
	ConfigPath   string          `json:"config_path"`
	ConfigExists bool            `json:"config_exists"`
	Datasets     []configuredDoc `json:"datasets"`
	PoolFindings []findingDoc    `json:"pool_findings"`
	CanBeAdded   []addableDoc    `json:"can_be_added"`
}

// configuredDoc is a configured dataset: a row of the table.
type configuredDoc struct {
	Dataset        string   `json:"dataset"`
	Enabled        bool     `json:"enabled"`
	SSDValue       uint64   `json:"ssd_value_bytes"`
	MinAge         int64    `json:"min_age_seconds"`
	MinSize        uint64   `json:"min_size_bytes"`
	MaxSize        uint64   `json:"max_size_bytes"` // 0: no limit
	Pinned         []string `json:"pinned"`
	SnapshotShared string   `json:"snapshot_shared"`
	// Filesystems of its tree, 0 if it is no tree root; Reason then says
	// why (the TREE cell), Fixes how to fix it.
	Filesystems int      `json:"filesystems"`
	Reason      *string  `json:"reason"`
	Fixes       []string `json:"fixes"`
}

// addableDoc is a dataset of CAN BE ADDED.
type addableDoc struct {
	Dataset string `json:"dataset"`
	// Status: ready, needs_special_small_blocks (dataset add sets it) or
	// not_ready.
	Status      string   `json:"status"`
	Filesystems int      `json:"filesystems"`
	Reason      *string  `json:"reason"`
	Fixes       []string `json:"fixes"`
}

// Values of addableDoc.Status.
var addableStatus = map[dsState]string{stateReady: "ready", stateSettable: "needs_special_small_blocks", stateHidden: "not_ready"}

// datasetDocOf is the dataset overview at now: cfg nil without a config.
func datasetDocOf(path string, cfg *config.Config, sc *poolScan, configured []string, now time.Time) datasetDoc {
	d := datasetDoc{Version: jsonVersion, Time: jsonTime(now), ConfigPath: path, ConfigExists: cfg != nil,
		Datasets: []configuredDoc{}, PoolFindings: findingDocs(sc.pool), CanBeAdded: []addableDoc{}}
	if cfg != nil {
		for _, ds := range cfg.Datasets {
			r := ds.Rules
			cd := configuredDoc{Dataset: ds.Name, Enabled: ds.IsEnabled(), SSDValue: uint64(ds.SSDValue),
				MinAge: jsonSeconds(time.Duration(r.MinAge)), MinSize: uint64(r.MinSize), MaxSize: uint64(r.MaxSize),
				Pinned: nonNil(slices.Clone(r.Pinned)), SnapshotShared: r.SnapshotShared, Fixes: []string{}}
			if t := sc.find(ds.Name); t != nil {
				cd.Filesystems = len(t.members)
			} else {
				reason, fixes := sc.whyNotAdd(ds.Name, cfg.Names())
				cd.Reason, cd.Fixes = optString(reason), nonNil(fixes)
			}
			d.Datasets = append(d.Datasets, cd)
		}
	}
	// In the order of the human list: ready and settable ones first.
	var rest []addableDoc
	for _, c := range sc.cands {
		if slices.Contains(configured, c.name) {
			continue
		}
		a := addableDoc{Dataset: c.name, Status: addableStatus[c.state], Filesystems: len(c.members), Fixes: []string{}}
		if c.state != stateReady {
			reason, fixes := c.whyNot()
			a.Reason, a.Fixes = optString(reason), nonNil(fixes)
		}
		if c.state == stateHidden {
			rest = append(rest, a)
		} else {
			d.CanBeAdded = append(d.CanBeAdded, a)
		}
	}
	d.CanBeAdded = append(d.CanBeAdded, rest...)
	return d
}

// configDoc is the document of config --json (guide/config.md). The
// options are null without a config.
type configDoc struct {
	Version      int              `json:"version"`
	Time         jsonTime         `json:"time"`
	Path         string           `json:"path"`
	Exists       bool             `json:"exists"`
	Schedule     *string          `json:"schedule"`
	Batch        *batchDoc        `json:"batch"`
	Emergency    *emergencyCfgDoc `json:"emergency"`
	RewriteFlags *rewriteDoc      `json:"rewrite_flags"`
	Hooks        *hooksDoc        `json:"hooks"`
	Metrics      *metricsDoc      `json:"metrics"`
	Datasets     []string         `json:"datasets"`
}

type batchDoc struct {
	MaxBytes     uint64  `json:"max_bytes"`
	MaxSeconds   int     `json:"max_seconds"`
	MaxOpenRatio float64 `json:"max_open_ratio"`
}

type emergencyCfgDoc struct {
	Enabled  bool    `json:"enabled"`
	StartAt  float64 `json:"start_at_percent"`
	StopAt   float64 `json:"stop_at_percent"`
	MinAge   int64   `json:"min_age_seconds"`
	Cooldown int64   `json:"cooldown_seconds"`
}

type rewriteDoc struct {
	Physical   string `json:"physical"`
	SkipCloned string `json:"skip_cloned"`
}

type hooksDoc struct {
	Before  *string `json:"before"`
	After   *string `json:"after"`
	Timeout int64   `json:"timeout_seconds"`
}

type metricsDoc struct {
	Listen *string `json:"listen"`
}

// configDocOf is the config overview at now; cfg nil: there is none.
func configDocOf(path string, cfg *config.Config, now time.Time) configDoc {
	d := configDoc{Version: jsonVersion, Time: jsonTime(now), Path: path, Exists: cfg != nil, Datasets: []string{}}
	if cfg == nil {
		return d
	}
	sec := func(p *config.Duration) int64 {
		if p == nil {
			return 0
		}
		return jsonSeconds(time.Duration(*p))
	}
	s := cfg.Schedule.String()
	b, e, h := cfg.Batch, cfg.Emergency, cfg.Hooks
	d.Schedule = &s
	d.Batch = &batchDoc{MaxBytes: uint64(b.MaxBytes), MaxSeconds: b.MaxSeconds, MaxOpenRatio: b.OpenRatio()}
	d.Emergency = &emergencyCfgDoc{Enabled: e.IsEnabled(), StartAt: float64(e.StartAt), StopAt: float64(e.StopAt),
		MinAge: sec(e.MinAge), Cooldown: sec(e.Cooldown)}
	d.RewriteFlags = &rewriteDoc{Physical: cfg.RewriteFlags.Physical, SkipCloned: cfg.RewriteFlags.SkipCloned}
	d.Hooks = &hooksDoc{Before: optString(h.Before), After: optString(h.After), Timeout: sec(h.Timeout)}
	d.Metrics = &metricsDoc{Listen: optString(cfg.Metrics.Listen)}
	d.Datasets = cfg.Names()
	return d
}

// writeDoc writes the document v to w; 1 if it cannot.
func writeDoc(log *slog.Logger, w io.Writer, v any) int {
	if err := writeJSON(w, v); err != nil {
		log.Error("cannot write the JSON document", "err", err)
		return 1
	}
	return 0
}
