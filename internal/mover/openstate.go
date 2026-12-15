package mover

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"zfs-tierd/internal/fsx"
)

// Large files open for writing at every plan: a VM disk
// image on a Proxmox "Directory" storage inside the tree is held open by
// QEMU for as long as the guest runs, so it is skipped as open every
// night and fills the SSD. The plan of run-once and the daemon counts,
// per dataset, the consecutive nights each file of at least
// OpenLargeSize was skipped as open (OpenStateFile in the state
// directory); from OpenNights on every plan (dry-run too, without
// saving) and check warn, naming the files.

// OpenStateFile is the state file in the state directory.
const OpenStateFile = "open-files.json"

// OpenNights is the number of consecutive nights after which a large
// file open for writing is reported.
const OpenNights = 3

// OpenLongMsg is the warning about such files.
const OpenLongMsg = "large files were open for writing at every run for nights and are never moved: " +
	"likely VM or container disk images on a directory storage"

// OpenLongFix is the suggestion for OpenLongMsg.
const OpenLongFix = "keep guest disks out of the tiered tree: a zvol (Proxmox: a ZFS storage instead of a directory storage) " +
	"or an untiered dataset; or pin them (rules.pinned) to silence this"

// openState is the content of OpenStateFile: per dataset, per file
// ("<member>:<inode>").
type openState struct {
	Datasets map[string]map[string]openEntry `json:"datasets"`
}

type openEntry struct {
	Path   string `json:"path"` // as shown
	Size   int64  `json:"size"`
	Nights int    `json:"nights"`
	Last   string `json:"last"` // night (nightOf) of the last plan that saw it open
}

// nightOf names the night of t: the date 12 hours earlier, so a run at
// 23:00 and one at 03:00 count as the same night.
func nightOf(t time.Time) string {
	return t.Add(-12 * time.Hour).Format(time.DateOnly)
}

// loadOpenState reads OpenStateFile in dir; missing: empty.
func loadOpenState(dir string) (*openState, error) {
	st := &openState{Datasets: map[string]map[string]openEntry{}}
	b, err := os.ReadFile(filepath.Join(dir, OpenStateFile))
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, st); err != nil {
		return &openState{Datasets: map[string]map[string]openEntry{}}, fmt.Errorf("%s: %w", OpenStateFile, err)
	}
	if st.Datasets == nil {
		st.Datasets = map[string]map[string]openEntry{}
	}
	return st, nil
}

// save writes the state atomically.
func (st *openState) save(dir string) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.MkdirState(dir); err != nil {
		return err
	}
	return fsx.WriteAtomic(filepath.Join(dir, OpenStateFile), append(b, '\n'), 0o600)
}

// OpenLong is a large file open for writing for Nights nights in a row.
type OpenLong struct {
	Path   string
	Size   int64
	Nights int
}

// OpenLongAttrs are the log attributes of the warning about files of
// dataset.
func OpenLongAttrs(dataset string, files []OpenLong) []any {
	var first []string
	for _, f := range files[:min(len(files), 5)] {
		first = append(first, fmt.Sprintf("%s (%s, %d nights)", f.Path, HumanBytes(uint64(f.Size)), f.Nights))
	}
	return []any{"dataset", dataset, "files", len(files), "first", first, "fix", OpenLongFix}
}

// trackOpen updates the nights of the large files of p skipped as open
// (Selection.OpenLarge): files open again in a new night count one more,
// files no longer open are dropped. It saves the state with
// Env.SaveOpen and warns about the files open for OpenNights or more.
func (e *Env) trackOpen(p *Plan) {
	if e.StateDir == "" {
		return
	}
	st, err := loadOpenState(e.StateDir)
	if err != nil {
		e.Log.Warn("open files state unreadable, counting the nights again", "err", err)
	}
	tonight := nightOf(e.Now())
	old := st.Datasets[p.Dataset.Name]
	cur := map[string]openEntry{}
	for _, f := range p.Selection.OpenLarge {
		k := p.Members[f.Member].Name + ":" + strconv.FormatUint(f.Ino, 10)
		en := openEntry{Path: f.Path, Size: f.Size, Nights: 1, Last: tonight}
		if o, ok := old[k]; ok {
			en.Nights = o.Nights
			if o.Last != tonight {
				en.Nights++
			}
		}
		cur[k] = en
	}
	if len(cur) == 0 {
		delete(st.Datasets, p.Dataset.Name)
	} else {
		st.Datasets[p.Dataset.Name] = cur
	}
	if e.SaveOpen && (len(cur) > 0 || len(old) > 0) {
		if err := st.save(e.StateDir); err != nil {
			e.Log.Warn("cannot save the open files state", "err", err)
		}
	}
	if long := openLong(cur); len(long) > 0 {
		e.Log.Warn(OpenLongMsg, OpenLongAttrs(p.Dataset.Name, long)...)
	}
}

// openLong returns the entries open for OpenNights or more, by path.
func openLong(m map[string]openEntry) []OpenLong {
	var out []OpenLong
	for _, en := range m {
		if en.Nights >= OpenNights {
			out = append(out, OpenLong{Path: en.Path, Size: en.Size, Nights: en.Nights})
		}
	}
	slices.SortFunc(out, func(a, b OpenLong) int {
		switch {
		case a.Path < b.Path:
			return -1
		case a.Path > b.Path:
			return 1
		}
		return 0
	})
	return out
}

// OpenLongFiles returns, per dataset, the files the state in stateDir
// lists as open for OpenNights or more (check reads it without a scan).
func OpenLongFiles(stateDir string) (map[string][]OpenLong, error) {
	if stateDir == "" {
		return nil, nil
	}
	st, err := loadOpenState(stateDir)
	if err != nil {
		return nil, err
	}
	out := map[string][]OpenLong{}
	for ds, m := range st.Datasets {
		if l := openLong(m); len(l) > 0 {
			out[ds] = l
		}
	}
	return out, nil
}
