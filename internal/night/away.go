package night

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"zfs-tierd/internal/fsx"
)

// AwayFile is the record of the tree members that were away when a
// night closed. It, not the zfs-tierd:pending property, says which
// members get a marker correction: anyone allowed to set user
// properties can write the property, only root can write the state
// directory.
const AwayFile = "pending.json"

// Away is a tree member that was away (not mounted, key not loaded,
// lost during the run) when a night's correction run finished: what was
// written into it during the windows is corrected once it is back. It
// is found again by its dataset GUID, which a rename and a zpool reguid
// keep.
type Away struct {
	// Pool and Dataset are the names when it was recorded.
	Pool     string `json:"pool"`
	PoolGUID uint64 `json:"pool_guid,string"`
	Dataset  string `json:"dataset"`
	GUID     uint64 `json:"guid,string"`
	// Txg and Started are those of the oldest night it covers.
	Txg     uint64    `json:"txg"`
	Started time.Time `json:"started"`
	// Moved are the inodes the mover rewrote onto the HDDs in the
	// member during a night it was lost in: never pulled back.
	Moved []uint64 `json:"moved,omitempty"`
}

// Covers reports whether a (same member) already covers the night of o
// with everything o protects.
func (a Away) Covers(o Away) bool {
	if a.Txg > o.Txg || a.Started.After(o.Started) {
		return false
	}
	for _, ino := range o.Moved {
		if _, ok := slices.BinarySearch(a.Moved, ino); !ok {
			return false
		}
	}
	return true
}

// merge returns a covering both (same member): the older night, the
// newer names and pool GUID, the moved files of both.
func (a Away) merge(o Away) Away {
	a.Pool, a.PoolGUID, a.Dataset = o.Pool, o.PoolGUID, o.Dataset
	a.Txg = min(a.Txg, o.Txg)
	if o.Started.Before(a.Started) {
		a.Started = o.Started
	}
	a.Moved = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(a.Moved), o.Moved...))))
	return a
}

// AwayStore reads and writes AwayFile in a state directory. The zero
// value (Dir "") keeps nothing.
type AwayStore struct {
	Dir string
}

// Path is the file of the store.
func (s AwayStore) Path() string { return filepath.Join(s.Dir, AwayFile) }

// Load returns the recorded members, sorted by dataset name.
func (s AwayStore) Load() ([]Away, error) {
	if s.Dir == "" {
		return nil, nil
	}
	b, err := os.ReadFile(s.Path())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var as []Away
	if err := json.Unmarshal(b, &as); err != nil {
		return nil, &UnreadableError{Path: s.Path(), Err: err}
	}
	for _, a := range as {
		if a.GUID == 0 || a.PoolGUID == 0 || a.Txg == 0 {
			return nil, &UnreadableError{Path: s.Path(), Err: fmt.Errorf("incomplete entry for %q", a.Dataset)}
		}
	}
	return as, nil
}

// UnreadableError: the file is there but its content is not a list of
// entries.
type UnreadableError struct {
	Path string
	Err  error
}

func (e *UnreadableError) Error() string { return e.Path + ": " + e.Err.Error() }
func (e *UnreadableError) Unwrap() error { return e.Err }

// save writes as (none: removes the file).
func (s AwayStore) save(as []Away) error {
	if s.Dir == "" {
		return nil
	}
	if len(as) == 0 {
		return s.Remove()
	}
	sort.Slice(as, func(i, j int) bool { return as[i].Dataset < as[j].Dataset })
	b, err := json.MarshalIndent(as, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.MkdirState(s.Dir); err != nil {
		return err
	}
	return fsx.WriteAtomic(s.Path(), append(b, '\n'), 0o600)
}

// Remove deletes the file.
func (s AwayStore) Remove() error {
	if s.Dir == "" {
		return nil
	}
	err := os.Remove(s.Path())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Mark records adds (merged with an entry of the same dataset GUID) and
// returns the entries in force for those that changed. An unreadable
// file is replaced: its members cannot be trusted any more.
func (s AwayStore) Mark(adds []Away) (changed []Away, err error) {
	cur, lerr := s.Load()
	var ue *UnreadableError
	if lerr != nil && !errors.As(lerr, &ue) {
		return nil, lerr
	}
	for _, a := range adds {
		slices.Sort(a.Moved)
		i := slices.IndexFunc(cur, func(c Away) bool { return c.GUID == a.GUID })
		if i < 0 {
			cur = append(cur, a)
			changed = append(changed, a)
			continue
		}
		if cur[i].Covers(a) && cur[i].Dataset == a.Dataset && cur[i].PoolGUID == a.PoolGUID {
			continue
		}
		cur[i] = cur[i].merge(a)
		changed = append(changed, cur[i])
	}
	if len(changed) == 0 {
		return nil, nil
	}
	return changed, s.save(cur)
}

// Update replaces the entries of the same dataset GUIDs as ups.
func (s AwayStore) Update(ups []Away) error {
	cur, err := s.Load()
	if err != nil {
		return err
	}
	for _, u := range ups {
		if i := slices.IndexFunc(cur, func(c Away) bool { return c.GUID == u.GUID }); i >= 0 {
			cur[i] = u
		}
	}
	return s.save(cur)
}

// Drop removes the entries of the dataset GUIDs guids.
func (s AwayStore) Drop(guids []uint64) error {
	if len(guids) == 0 {
		return nil
	}
	cur, err := s.Load()
	if err != nil {
		return err
	}
	n := len(cur)
	cur = slices.DeleteFunc(cur, func(c Away) bool { return slices.Contains(guids, c.GUID) })
	if len(cur) == n {
		return nil
	}
	return s.save(cur)
}
