package main

import (
	"cmp"
	"path/filepath"
	"slices"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
)

// explainDoc is the document of explain --json (guide/explain.md): one
// entry per path, in the order given. Its methods on nil do nothing.
type explainDoc struct {
	Version int      `json:"version"`
	Time    jsonTime `json:"time"`
	Paths   []any    `json:"paths"`
}

func newExplainDoc(now time.Time) *explainDoc {
	return &explainDoc{Version: jsonVersion, Time: jsonTime(now), Paths: []any{}}
}

func (d *explainDoc) add(e any) {
	if d != nil {
		d.Paths = append(d.Paths, e)
	}
}

func (d *explainDoc) len() int {
	if d == nil {
		return 0
	}
	return len(d.Paths)
}

// explainErrorDoc is a path that could not be explained; the error is
// logged.
type explainErrorDoc struct {
	Path string `json:"path"`
	Kind string `json:"kind"` // "error"
}

// explainOutsideDoc is a path the mover never looks at.
type explainOutsideDoc struct {
	Path    string  `json:"path"`
	Kind    string  `json:"kind"` // "never_moved", "not_now"
	Reason  string  `json:"reason"`
	Detail  string  `json:"detail"`
	Dataset *string `json:"dataset"`
	Fix     *string `json:"fix"`
}

// explainFileDoc is the verdict on one file.
type explainFileDoc struct {
	Path             string   `json:"path"`
	Kind             string   `json:"kind"` // "file"
	Dataset          string   `json:"dataset"`
	Member           string   `json:"member"`
	SizeBytes        int64    `json:"size_bytes"`
	SSDBytes         uint64   `json:"ssd_bytes"`
	HDDBytes         uint64   `json:"hdd_bytes"`
	RemovedVdevBytes uint64   `json:"removed_vdev_bytes"`
	Changed          jsonTime `json:"changed"`
	Age              jsonTime `json:"age"`
	AgeFrom          string   `json:"age_from"`
	AgeFuture        bool     `json:"age_future"`
	Action           string   `json:"action"`
	Reason           *string  `json:"reason"`
	MoveBytes        uint64   `json:"move_bytes"`
	Partial          bool     `json:"partial"`
	NextRun          bool     `json:"next_run"`
	MovesAt          jsonTime `json:"moves_at"`
	Pinned           *string  `json:"pinned"`
	KeptPath         *string  `json:"kept_path"`
	KeptUntil        jsonTime `json:"kept_until"`
	SharedBytes      uint64   `json:"shared_bytes"`
	SharedReason     *string  `json:"shared_reason"`
	SharedWith       *string  `json:"shared_with"`
	ToSSDBytes       uint64   `json:"to_ssd_bytes"`
	NewWrites        *string  `json:"new_writes"`
	NewWritesReason  *string  `json:"new_writes_reason"`
}

// explainDirDoc is the summary of a directory or a whole filesystem.
type explainDirDoc struct {
	Path             string       `json:"path"`
	Kind             string       `json:"kind"` // "directory"
	Dataset          string       `json:"dataset"`
	Member           string       `json:"member"`
	Filesystems      int          `json:"filesystems"`
	Files            int          `json:"files"`
	SizeBytes        uint64       `json:"size_bytes"`
	SSDBytes         uint64       `json:"ssd_bytes"`
	HDDBytes         uint64       `json:"hdd_bytes"`
	RemovedVdevBytes uint64       `json:"removed_vdev_bytes"`
	MoveFiles        int          `json:"move_files"`
	MoveBytes        uint64       `json:"move_bytes"`
	NextRun          jsonTime     `json:"next_run"`
	ToSSDFiles       int          `json:"to_ssd_files"`
	ToSSDBytes       uint64       `json:"to_ssd_bytes"`
	Stays            []stayDoc    `json:"stays"`
	NewWrites        *string      `json:"new_writes"`
	NewWritesReason  *string      `json:"new_writes_reason"`
	FileList         []dirFileDoc `json:"file_list"`
}

// stayDoc is the files of a directory that stay on the SSD for one
// reason.
type stayDoc struct {
	Reason       mover.Reason `json:"reason"`
	Files        int          `json:"files"`
	SSDBytes     uint64       `json:"ssd_bytes"`
	FirstMovesAt jsonTime     `json:"first_moves_at"`
	LastMovesAt  jsonTime     `json:"last_moves_at"`
}

// dirFileDoc is one file of a directory (-v).
type dirFileDoc struct {
	Path     string   `json:"path"`
	SSDBytes uint64   `json:"ssd_bytes"`
	HDDBytes uint64   `json:"hdd_bytes"`
	Action   string   `json:"action"`
	Reason   *string  `json:"reason"`
	MovesAt  jsonTime `json:"moves_at"`
}

// writesDoc is where new writes go: "ssd" or "hdd" and why the HDDs;
// both null if unknown.
func writesDoc(nw newWrites, block uint64) (to, why *string) {
	w, ok := nw.dest(block)
	switch {
	case !ok:
		return nil, nil
	case w == "":
		return optString("ssd"), nil
	}
	return optString("hdd"), optString(w)
}

// actionKey is the action of a verdict: move, skip or none.
func actionKey(a mover.Action) string { return cmp.Or(string(a), "none") }

func fileDocOf(arg string, d config.Dataset, v verdictOf, nw newWrites) explainFileDoc {
	e := v.e
	age, from := e.File.Age()
	doc := explainFileDoc{Path: arg, Kind: "file", Dataset: d.Name, Member: e.Member.Name, SizeBytes: e.File.Size,
		SSDBytes: e.SSD, HDDBytes: e.HDD, RemovedVdevBytes: e.Unknown, Changed: jsonTime(e.File.Ctime),
		Age: jsonTime(age), AgeFrom: string(from), AgeFuture: v.future,
		Action: actionKey(e.Action), Reason: optString(string(e.Reason)), NextRun: v.next, MovesAt: jsonTime(v.at),
		Pinned: optString(e.Pinned), ToSSDBytes: e.ToSSD}
	if e.Action == mover.ActMove {
		doc.MoveBytes, doc.Partial = e.Move, e.Partial
	}
	if e.Kept != nil {
		doc.KeptPath, doc.KeptUntil = optString(e.Kept.Path), jsonTime(e.Kept.Until) // null for a pin
	}
	if e.Shared > 0 {
		doc.SharedBytes, doc.SharedReason, doc.SharedWith = e.Shared, optString(string(e.SharedWhy)), optString(e.SharedWith)
	}
	doc.NewWrites, doc.NewWritesReason = writesDoc(nw, uint64(e.File.Blksize))
	return doc
}

func dirDocOf(arg string, it mover.TargetItem, d config.Dataset, s *dirSum, nw newWrites, next time.Time) explainDirDoc {
	doc := explainDirDoc{Path: arg, Kind: "directory", Dataset: d.Name, Member: it.Member, Filesystems: len(s.members),
		Files: s.files, SizeBytes: s.size, SSDBytes: s.ssd, HDDBytes: s.hdd, RemovedVdevBytes: s.unknown,
		MoveFiles: s.move.Files, MoveBytes: s.move.Bytes, NextRun: jsonTime(next),
		ToSSDFiles: s.toSSD.Files, ToSSDBytes: s.toSSD.Bytes, Stays: []stayDoc{}, FileList: []dirFileDoc{}}
	for _, k := range s.stayOrder() {
		g := s.stays[k]
		doc.Stays = append(doc.Stays, stayDoc{Reason: g.reason, Files: g.files, SSDBytes: g.bytes,
			FirstMovesAt: jsonTime(g.at), LastMovesAt: jsonTime(g.last)})
	}
	doc.NewWrites, doc.NewWritesReason = writesDoc(nw, 0)
	for _, v := range s.list {
		doc.FileList = append(doc.FileList, dirFileDoc{Path: filepath.Join(v.e.Member.Mountpoint, v.e.File.Paths[0]),
			SSDBytes: v.e.SSD, HDDBytes: v.e.HDD, Action: actionKey(v.e.Action), Reason: optString(string(v.e.Reason)),
			MovesAt: jsonTime(v.at)})
	}
	slices.SortFunc(doc.FileList, func(a, b dirFileDoc) int { return cmp.Compare(a.Path, b.Path) })
	return doc
}
