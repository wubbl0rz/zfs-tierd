package main

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/zfs"
)

// dryDoc is the document of run-once --dry-run --json
// (guide/run-once.md). Its methods on nil do nothing.
type dryDoc struct {
	Version  int      `json:"version"`
	Time     jsonTime `json:"time"`
	MinAge   *int64   `json:"min_age_override_seconds"`
	Datasets []dsDoc  `json:"datasets"`
	Total    dryTotal `json:"total"`
	verbose  bool     // list the files of each dataset
	planned  bool     // the plan ran: the document is the answer
}

// dryTotal sums the datasets.
type dryTotal struct {
	MoveFiles    int    `json:"move_files"`
	MoveBytes    uint64 `json:"move_bytes"`
	CorrectFiles int    `json:"correct_files"`
	SkippedFiles int    `json:"skipped_files"`
}

// dsDoc is one dataset: a row of the table of run-once --dry-run.
type dsDoc struct {
	Dataset string `json:"dataset"`
	// Status is the first word of the STATUS cell: ok, ready, disabled,
	// failed, stopped, or the status of a skipped dataset (skipped,
	// unmounted, locked, readonly, ...); Detail is the rest, the
	// human-readable reason.
	Status         string       `json:"status"`
	Detail         *string      `json:"detail"`
	MoveFiles      int          `json:"move_files"`
	MoveBytes      uint64       `json:"move_bytes"`
	CorrectFiles   int          `json:"correct_files"`
	SkippedFiles   int          `json:"skipped_files"`
	Skipped        []skipDoc    `json:"skipped"`
	Filesystems    int          `json:"filesystems"`
	SkippedMembers []memberDoc  `json:"skipped_members"`
	Files          []outcomeDoc `json:"files"`
}

// skipDoc is the files skipped for one reason.
type skipDoc struct {
	Reason   mover.Reason `json:"reason"`
	Files    int          `json:"files"`
	SSDBytes uint64       `json:"ssd_bytes"`
}

// memberDoc is a filesystem of the tree the plan left out.
type memberDoc struct {
	Name   string  `json:"name"`
	Status string  `json:"status"`
	Detail string  `json:"detail"`
	Fix    *string `json:"fix"`
}

// outcomeDoc is one file of the -v table.
type outcomeDoc struct {
	Path      string       `json:"path"`
	Action    mover.Action `json:"action"`
	Reason    *string      `json:"reason"`
	SizeBytes int64        `json:"size_bytes"`
	SSDBytes  uint64       `json:"ssd_bytes"`
}

// cmdDryRunJSON is run-once --dry-run --json: the plan as one JSON
// document on w. minAge is --min-age (nil: none).
func cmdDryRunJSON(ctx context.Context, log *slog.Logger, w io.Writer, c *zfs.Client, cfg *config.Config, lockPath string,
	verbose bool, minAge *config.Duration) int {
	js := newDryDoc(time.Now(), verbose, minAge)
	overrideMinAge(log, nil, cfg, minAge)
	code := dryRunTo(ctx, log, nil, c, cfg, lockPath, js)
	if !js.planned || ctx.Err() != nil {
		return code
	}
	if err := writeJSON(w, js); err != nil {
		log.Error("cannot write the JSON document", "err", err)
		return 1
	}
	return code
}

func newDryDoc(now time.Time, verbose bool, minAge *config.Duration) *dryDoc {
	d := &dryDoc{Version: jsonVersion, Time: jsonTime(now), Datasets: []dsDoc{}, verbose: verbose}
	if minAge != nil {
		s := jsonSeconds(time.Duration(*minAge))
		d.MinAge = &s
	}
	return d
}

// add adds the row of a dataset; sel is its plan's selection (nil if it
// was not planned), detail the reason of a skipped dataset that its
// status leaves out.
func (d *dryDoc) add(row dsRow, sel *mover.Selection, detail string) {
	if d == nil {
		return
	}
	status, rest, _ := strings.Cut(row.Status, ": ")
	ds := dsDoc{Dataset: row.Name, Status: status, Detail: optString(cmp.Or(rest, detail)),
		Skipped: []skipDoc{}, SkippedMembers: []memberDoc{}, Files: []outcomeDoc{}}
	if row.Numbers {
		ds.MoveFiles, ds.MoveBytes, ds.CorrectFiles, ds.SkippedFiles = row.Files, row.Bytes, row.Correct, row.Skipped
		ds.Filesystems = row.Filesystems
		d.Total.MoveFiles += row.Files
		d.Total.MoveBytes += row.Bytes
		d.Total.CorrectFiles += row.Correct
		d.Total.SkippedFiles += row.Skipped
	}
	if sel != nil {
		for r, t := range sel.Skipped {
			if t.Files > 0 {
				ds.Skipped = append(ds.Skipped, skipDoc{Reason: r, Files: t.Files, SSDBytes: t.Bytes})
			}
		}
		slices.SortFunc(ds.Skipped, func(a, b skipDoc) int {
			return cmp.Or(cmp.Compare(b.Files, a.Files), cmp.Compare(a.Reason, b.Reason))
		})
	}
	for _, m := range row.SkippedMembers {
		ds.SkippedMembers = append(ds.SkippedMembers, memberDoc{Name: m.Name, Status: m.Status, Detail: m.Reason, Fix: optString(m.Fix)})
	}
	for _, o := range row.Outcomes {
		od := outcomeDoc{Path: o.Rel, Action: o.Action, SizeBytes: o.Size, SSDBytes: o.SSD}
		if o.Reason != "" {
			r := string(mover.ReasonOf(o.Reason))
			od.Reason = &r
		}
		ds.Files = append(ds.Files, od)
	}
	slices.SortStableFunc(ds.Files, func(a, b outcomeDoc) int {
		return cmp.Or(cmp.Compare(actionOrder[a.Action], actionOrder[b.Action]), cmp.Compare(a.Path, b.Path))
	})
	d.Datasets = append(d.Datasets, ds)
}

// skipReason is the reason of a SkipError in err ("" if none).
func skipReason(err error) string {
	var s *mover.SkipError
	if errors.As(err, &s) {
		return s.Reason
	}
	return ""
}
