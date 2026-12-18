// Package night keeps the state of a pool's tiering night in the state
// directory: the txg before its first window, the datasets that opened
// windows, the files the mover rewrote onto the HDDs and which datasets
// finished their correction run. After a crash the next start finds the
// entry and runs the correction first.
//
// One file per pool, night-<pool>.jsonl, written append-only (one JSON
// object per line, fsync after each): the moved files of a batch are
// appended before its window opens, so the file grows with the work
// instead of being rewritten after every batch. A torn line (crash while
// appending; the next append starts a new line) is ignored: the batch it
// described had not started.
// The file is removed when every dataset in it finished its correction.
package night

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"zfs-tierd/internal/fsx"
)

// prefix and suffix of the state files.
const (
	prefix = "night-"
	suffix = ".jsonl"
)

// Night is the state of one pool's unfinished night.
type Night struct {
	Pool string
	GUID uint64
	// Txg is the last committed txg before the first window opened:
	// blocks born after it were written during or after the windows.
	Txg uint64
	// Started is when the first window opened (wall clock), for the
	// ctime filter of the correction run.
	Started time.Time
	// Datasets maps every dataset that opened a window to its state.
	Datasets map[string]*Dataset
}

// Dataset is the state of one dataset of the night.
type Dataset struct {
	// Corrected: its correction run finished.
	Corrected bool
	// GUID is the dataset GUID (0: unknown): after a zpool reguid it
	// tells that the pool is still the same.
	GUID uint64
	// Moved holds, per tree member, the inodes the mover rewrote (or
	// was about to rewrite) onto the HDDs: never pulled back.
	Moved map[string]map[uint64]bool
}

// Pending reports whether a dataset still needs its correction run.
func (n *Night) Pending() []string {
	var out []string
	for name, d := range n.Datasets {
		if !d.Corrected {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// line is one record of the file; exactly one field is set.
type line struct {
	Night       *header `json:"night,omitempty"`
	Dataset     string  `json:"dataset,omitempty"`
	DatasetGUID string  `json:"dataset_guid,omitempty"`
	// Reguid is the pool's new GUID (zpool reguid).
	Reguid    string `json:"reguid,omitempty"`
	Moved     *moved `json:"moved,omitempty"`
	Corrected string `json:"corrected,omitempty"`
}

type header struct {
	Pool    string    `json:"pool"`
	GUID    string    `json:"guid"`
	Txg     uint64    `json:"txg"`
	Started time.Time `json:"started"`
}

type moved struct {
	Dataset string   `json:"dataset"`
	Member  string   `json:"member"`
	Inodes  []uint64 `json:"inodes"`
}

// Store reads and writes the state files of one directory. The zero
// value (Dir "") keeps nothing: Begin returns a night that lives only in
// memory (dry runs, unit tests without a config file).
type Store struct {
	Dir string
}

func (s Store) path(pool string) string {
	return filepath.Join(s.Dir, prefix+pool+suffix)
}

// Load reads the unfinished night of pool, nil if there is none.
func (s Store) Load(pool string) (*Night, error) {
	if s.Dir == "" {
		return nil, nil
	}
	f, err := os.Open(s.path(pool))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parse(f, s.path(pool))
}

// parse reads a state file. Records before the header and a missing
// header are errors; a line that is no JSON record (torn by a crash) is
// skipped.
func parse(f *os.File, name string) (*Night, error) {
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	var n *Night
	no := 0
	for sc.Scan() {
		no++
		var l line
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			continue
		}
		if l.Night != nil {
			if n != nil {
				return nil, fmt.Errorf("%s line %d: second header", name, no)
			}
			var guid uint64
			if _, err := fmt.Sscan(l.Night.GUID, &guid); err != nil {
				return nil, fmt.Errorf("%s line %d: guid: %w", name, no, err)
			}
			n = &Night{Pool: l.Night.Pool, GUID: guid, Txg: l.Night.Txg, Started: l.Night.Started, Datasets: map[string]*Dataset{}}
			continue
		}
		if n == nil {
			return nil, fmt.Errorf("%s line %d: record before the header", name, no)
		}
		switch {
		case l.Dataset != "":
			d := n.dataset(l.Dataset)
			d.Corrected = false
			if l.DatasetGUID != "" {
				if _, err := fmt.Sscan(l.DatasetGUID, &d.GUID); err != nil {
					return nil, fmt.Errorf("%s line %d: dataset_guid: %w", name, no, err)
				}
			}
		case l.Reguid != "":
			if _, err := fmt.Sscan(l.Reguid, &n.GUID); err != nil {
				return nil, fmt.Errorf("%s line %d: reguid: %w", name, no, err)
			}
		case l.Moved != nil:
			d := n.dataset(l.Moved.Dataset)
			m := d.Moved[l.Moved.Member]
			if m == nil {
				m = map[uint64]bool{}
				d.Moved[l.Moved.Member] = m
			}
			for _, ino := range l.Moved.Inodes {
				m[ino] = true
			}
		case l.Corrected != "":
			n.dataset(l.Corrected).Corrected = true
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if n == nil {
		return nil, fmt.Errorf("%s: no header", name)
	}
	return n, nil
}

func (n *Night) dataset(name string) *Dataset {
	d := n.Datasets[name]
	if d == nil {
		d = &Dataset{Moved: map[string]map[uint64]bool{}}
		n.Datasets[name] = d
	}
	return d
}

// All returns the unfinished nights of every pool in the directory,
// sorted by pool. Unreadable files are returned as errors by pool.
func (s Store) All() ([]*Night, map[string]error, error) {
	if s.Dir == "" {
		return nil, nil, nil
	}
	ents, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil, nil, err
	}
	var out []*Night
	bad := map[string]error{}
	for _, e := range ents {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}
		pool := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
		n, err := s.Load(pool)
		if err != nil {
			bad[pool] = err
			continue
		}
		if n != nil {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Pool < out[j].Pool })
	return out, bad, nil
}

// Owned returns the dataset GUIDs of the unfinished nights: datasets
// whose windows zfs-tierd opened, also after a rename or an import
// under another pool name (zfs.Scope.Owned). Unreadable files are left
// out.
func (s Store) Owned() map[uint64]bool {
	nights, _, _ := s.All()
	m := map[uint64]bool{}
	for _, n := range nights {
		for _, d := range n.Datasets {
			if d.GUID != 0 {
				m[d.GUID] = true
			}
		}
	}
	return m
}

// Begin records that dataset opens its first window tonight. If pool
// has no entry yet, one is created with guid, txg and started. An
// unfinished entry (an earlier night whose correction did not finish)
// is kept and extended: its older txg and start cover both nights, and
// its moved files stay protected. An entry of another pool with the
// same name (other GUID) is replaced. dsGUID is the dataset's GUID (0:
// unknown). It returns the night in force.
func (s Store) Begin(pool string, guid, txg uint64, started time.Time, dataset string, dsGUID uint64) (*Night, error) {
	n, err := s.Load(pool)
	if err != nil || n != nil && n.GUID != guid {
		// Unreadable or a recreated pool: start over.
		n = nil
		if s.Dir != "" {
			if rerr := os.Remove(s.path(pool)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return nil, rerr
			}
		}
	}
	var recs []line
	if n == nil {
		n = &Night{Pool: pool, GUID: guid, Txg: txg, Started: started, Datasets: map[string]*Dataset{}}
		recs = append(recs, line{Night: &header{Pool: pool, GUID: fmt.Sprint(guid), Txg: txg, Started: started}})
	}
	d := n.dataset(dataset)
	d.Corrected = false
	rec := line{Dataset: dataset}
	if dsGUID != 0 {
		d.GUID = dsGUID
		rec.DatasetGUID = fmt.Sprint(dsGUID)
	}
	recs = append(recs, rec)
	return n, s.append(pool, recs...)
}

// Reguid records that the pool of n has a new GUID (zpool reguid): the
// txg of the night still counts.
func (s Store) Reguid(n *Night, guid uint64) error {
	n.GUID = guid
	return s.append(n.Pool, line{Reguid: fmt.Sprint(guid)})
}

// Moved records files of dataset's member that are about to be
// rewritten onto the HDDs.
func (s Store) Moved(n *Night, dataset, member string, inodes []uint64) error {
	if len(inodes) == 0 {
		return nil
	}
	d := n.dataset(dataset)
	m := d.Moved[member]
	if m == nil {
		m = map[uint64]bool{}
		d.Moved[member] = m
	}
	var fresh []uint64
	for _, ino := range inodes {
		if !m[ino] {
			m[ino] = true
			fresh = append(fresh, ino)
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	slices.Sort(fresh)
	return s.append(n.Pool, line{Moved: &moved{Dataset: dataset, Member: member, Inodes: fresh}})
}

// Corrected records that dataset finished its correction run. When no
// dataset of the night is pending any more, the entry is removed; done
// reports that.
func (s Store) Corrected(n *Night, dataset string) (done bool, err error) {
	n.dataset(dataset).Corrected = true
	if len(n.Pending()) > 0 {
		return false, s.append(n.Pool, line{Corrected: dataset})
	}
	return true, s.Remove(n.Pool)
}

// Remove deletes the entry of pool.
func (s Store) Remove(pool string) error {
	if s.Dir == "" {
		return nil
	}
	err := os.Remove(s.path(pool))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// append writes records to the file of pool and syncs it.
func (s Store) append(pool string, recs ...line) error {
	if s.Dir == "" {
		return nil
	}
	var b []byte
	for _, r := range recs {
		j, err := json.Marshal(r)
		if err != nil {
			return err
		}
		b = append(append(b, j...), '\n')
	}
	if err := fsx.MkdirState(s.Dir); err != nil {
		return err
	}
	f, err := fsx.OpenAppend(s.path(pool))
	if err != nil {
		return err
	}
	// A torn line from a crash: start a new one.
	if st, err := f.Stat(); err == nil && st.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, st.Size()-1); err == nil && last[0] != '\n' {
			b = append([]byte{'\n'}, b...)
		}
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
