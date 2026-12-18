package metrics

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/fsx"
)

// TotalsFile keeps the running totals in the state directory. The run
// history (runs.jsonl) drops old runs and has no move runs; the totals
// only grow, so the counters stay monotonic across restarts.
const TotalsFile = "metrics-totals.json"

// Totals are what the mover runs (night, emergency, manual, move) add
// up to. Each run adds its numbers when it ends, under the mover lock.
type Totals struct {
	Moved []Moved `json:"moved,omitempty"`
	// EmergencyRuns counts the emergency runs by pool.
	EmergencyRuns map[string]uint64 `json:"emergency_runs,omitempty"`
	// Last is the last run of each kind.
	Last map[string]Last `json:"last,omitempty"`
	// Skipped are the skipped files of the last run.
	Skipped *Skipped `json:"skipped,omitempty"`
}

// Moved is what the runs moved on one pool in one direction.
type Moved struct {
	Pool      string `json:"pool"`
	Direction string `json:"direction"` // ToHDD or ToSSD
	Files     uint64 `json:"files"`
	Bytes     uint64 `json:"bytes"`
}

// Last is the end of a run.
type Last struct {
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	Result  string    `json:"result"`
}

// Skipped are the skipped files of one run, by pool and reason (Label
// form).
type Skipped struct {
	Kind    string                    `json:"kind"`
	Started time.Time                 `json:"started"`
	Pools   map[string]map[string]int `json:"pools,omitempty"`
}

// Add counts files and bytes moved on pool in direction.
func (t *Totals) Add(pool, direction string, files, bytes uint64) {
	if files == 0 && bytes == 0 {
		return
	}
	for i := range t.Moved {
		if m := &t.Moved[i]; m.Pool == pool && m.Direction == direction {
			m.Files += files
			m.Bytes += bytes
			return
		}
	}
	t.Moved = append(t.Moved, Moved{Pool: pool, Direction: direction, Files: files, Bytes: bytes})
}

// sortedMoved is Moved by pool, then direction.
func (t *Totals) sortedMoved() []Moved {
	m := slices.Clone(t.Moved)
	slices.SortFunc(m, compareMoved)
	return m
}

func compareMoved(a, b Moved) int {
	return cmp.Or(cmp.Compare(a.Pool, b.Pool), cmp.Compare(a.Direction, b.Direction))
}

// TotalsPath is the totals file in stateDir, "" for no state directory.
func TotalsPath(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, TotalsFile)
}

// LoadTotals reads the totals in stateDir; a missing file is empty
// totals. It never follows a symlink and refuses anything but a regular
// file; a broken file is empty totals with the error.
func LoadTotals(stateDir string) (*Totals, error) {
	t := &Totals{}
	path := TotalsPath(stateDir)
	if path == "" {
		return t, nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return t, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil {
		return t, err
	} else if !st.Mode().IsRegular() {
		return t, fmt.Errorf("%s: not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return t, fmt.Errorf("%s: %w", path, err)
	}
	if err := json.Unmarshal(b, t); err != nil {
		return &Totals{}, fmt.Errorf("%s: %w", path, err)
	}
	return t, nil
}

// UpdateTotals loads the totals in stateDir, applies fn and writes
// them back atomically. A broken file starts again from zero: the
// counters reset, which Prometheus handles; a file that cannot be read
// (EIO, EACCES) is left alone and is the error.
func UpdateTotals(stateDir string, fn func(*Totals)) error {
	path := TotalsPath(stateDir)
	if path == "" {
		return nil
	}
	t, err := LoadTotals(stateDir)
	var se *json.SyntaxError
	var te *json.UnmarshalTypeError
	if err != nil && !errors.As(err, &se) && !errors.As(err, &te) {
		return err
	}
	fn(t)
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if err := fsx.MkdirState(stateDir); err != nil {
		return err
	}
	return fsx.WriteAtomic(path, append(b, '\n'), 0o600)
}
