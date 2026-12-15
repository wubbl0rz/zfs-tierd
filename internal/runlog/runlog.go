// Package runlog keeps a short history of the mover runs (nightly,
// emergency and manual runs) in the state directory, for status: one
// JSON object per line in runs.jsonl, at most MaxRuns runs of the last
// Keep. The file is rewritten atomically at the end of every run; a
// line that is no run (a broken disk block, an edit) is skipped.
package runlog

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/fsx"
)

// FileName is the history file in the state directory.
const FileName = "runs.jsonl"

// The history keeps at most MaxRuns runs, none older than Keep.
const (
	MaxRuns = 200
	Keep    = 90 * 24 * time.Hour
)

// Kinds of runs.
const (
	KindNight     = "night"     // the daemon's run in the schedule window
	KindEmergency = "emergency" // an emergency run (daemon or run-once --emergency)
	KindManual    = "manual"    // run-once
)

// Results of a run.
const (
	ResultOK      = "ok"
	ResultPartial = "partial" // errors, but files were moved
	ResultFailed  = "failed"  // errors and nothing moved
	ResultStopped = "stopped" // a signal or the end of the window cut it short
)

// Run is the summary of one mover run.
type Run struct {
	Kind string `json:"kind"`
	// Pool is the pool of an emergency run, empty otherwise.
	Pool    string    `json:"pool,omitempty"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	Result  string    `json:"result"`
	Files   int       `json:"moved_files"`
	Bytes   uint64    `json:"moved_bytes"`
	Skipped int       `json:"skipped"`
	// Errors counts the failed datasets and the files whose rewrite
	// failed.
	Errors int `json:"errors"`
}

// Duration is how long the run took.
func (r Run) Duration() time.Duration { return r.Ended.Sub(r.Started) }

// ResultOf is the result of a run with exit code code that moved files,
// had errors and was cut short (stopped).
func ResultOf(code, files, errors int, stopped bool) string {
	switch {
	case code != 0 || errors > 0:
		if files > 0 {
			return ResultPartial
		}
		return ResultFailed
	case stopped:
		return ResultStopped
	}
	return ResultOK
}

// Path returns the history file in stateDir, "" if stateDir is empty.
func Path(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, FileName)
}

// Load reads the history in stateDir, oldest first. A missing file is
// an empty history; lines that are no run are skipped. It never follows
// a symlink and refuses anything but a regular file.
func Load(stateDir string) ([]Run, error) {
	path := Path(stateDir)
	if path == "" {
		return nil, nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil {
		return nil, err
	} else if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	var runs []Run
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 1024*1024)
	for sc.Scan() {
		var r Run
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.Kind == "" || r.Started.IsZero() {
			continue
		}
		runs = append(runs, r)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return runs, nil
}

// Append adds r to the history in stateDir and drops what is older than
// Keep before now and beyond MaxRuns. An unreadable file is replaced:
// it is history, not safety state.
func Append(stateDir string, r Run, now time.Time) error {
	path := Path(stateDir)
	if path == "" {
		return nil
	}
	runs, _ := Load(stateDir)
	runs = trim(append(runs, r), now)
	var b bytes.Buffer
	for _, x := range runs {
		j, err := json.Marshal(x)
		if err != nil {
			return err
		}
		b.Write(j)
		b.WriteByte('\n')
	}
	if err := fsx.MkdirState(stateDir); err != nil {
		return err
	}
	return fsx.WriteAtomic(path, b.Bytes(), 0o600)
}

// trim drops the runs that started more than Keep before now and the
// oldest beyond MaxRuns.
func trim(runs []Run, now time.Time) []Run {
	cut := now.Add(-Keep)
	keep := runs[:0]
	for _, r := range runs {
		if r.Started.After(cut) {
			keep = append(keep, r)
		}
	}
	if len(keep) > MaxRuns {
		keep = keep[len(keep)-MaxRuns:]
	}
	return keep
}

// Since returns the runs that started at or after t, oldest first.
func Since(runs []Run, t time.Time) []Run {
	var out []Run
	for _, r := range runs {
		if !r.Started.Before(t) {
			out = append(out, r)
		}
	}
	return out
}
