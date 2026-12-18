package runlog

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"time"

	"zfs-tierd/internal/fsx"
)

// ProblemsFile keeps the warnings and errors of the last run (night,
// manual, emergency) in the state directory: status shows them.
const ProblemsFile = "problems.json"

// DryRunProblemsFile keeps those of the last dry run apart: a dry run
// never hides the problems of a real run. status shows them only while
// no real run is recorded.
const DryRunProblemsFile = "problems-dry-run.json"

// MaxProblems is how many messages Problems keeps; the counts go on.
const MaxProblems = 20

// Problem is one WARN or ERROR line of a run.
type Problem struct {
	Level   string   `json:"level"` // warn or error
	Message string   `json:"message"`
	Err     string   `json:"err,omitempty"`
	Fixes   []string `json:"fixes,omitempty"` // every fix line, in order
}

// UnmarshalJSON also reads a record written before fixes became a
// list ("fix": one line).
func (p *Problem) UnmarshalJSON(b []byte) error {
	type plain Problem
	var v struct {
		plain
		Fix string `json:"fix"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*p = Problem(v.plain)
	if len(p.Fixes) == 0 && v.Fix != "" {
		p.Fixes = []string{v.Fix}
	}
	return nil
}

// Equal reports whether p and q are the same line.
func (p Problem) Equal(q Problem) bool {
	return p.Level == q.Level && p.Message == q.Message && p.Err == q.Err && slices.Equal(p.Fixes, q.Fixes)
}

// Text is the message with its error.
func (p Problem) Text() string {
	if p.Err == "" {
		return p.Message
	}
	return p.Message + ": " + p.Err
}

// Problems are the warnings and errors of one run.
type Problems struct {
	Kind     string    `json:"kind"` // a run's Kind or KindDryRun
	Started  time.Time `json:"started"`
	Warnings int       `json:"warnings"`
	Errors   int       `json:"errors"`
	// List holds the first MaxProblems messages, each once.
	List []Problem `json:"problems"`
}

// None reports whether the run logged no warning and no error.
func (p Problems) None() bool { return p.Warnings == 0 && p.Errors == 0 }

// problemsPath is the file of the problems of a run of kind.
func problemsPath(stateDir, kind string) string {
	if kind == KindDryRun {
		return filepath.Join(stateDir, DryRunProblemsFile)
	}
	return filepath.Join(stateDir, ProblemsFile)
}

// SaveProblems replaces the problems of p's kind of run in stateDir
// with p: those of a dry run or those of the other runs.
func SaveProblems(stateDir string, p Problems) error {
	if stateDir == "" {
		return nil
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := fsx.MkdirState(stateDir); err != nil {
		return err
	}
	return fsx.WriteAtomic(problemsPath(stateDir, p.Kind), append(b, '\n'), 0o600)
}

// LoadProblems reads the problems of the last real run in stateDir,
// those of the last dry run if no real run recorded any; nil if none
// are recorded.
func LoadProblems(stateDir string) (*Problems, error) {
	if stateDir == "" {
		return nil, nil
	}
	p, err := loadProblems(filepath.Join(stateDir, ProblemsFile))
	if p != nil || err != nil {
		return p, err
	}
	return loadProblems(filepath.Join(stateDir, DryRunProblemsFile))
}

// loadProblems reads the problems record at path; nil if there is none.
func loadProblems(path string) (*Problems, error) {
	f, err := openState(path)
	if f == nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var p Problems
	if err := json.Unmarshal(b, &p); err != nil || p.Started.IsZero() {
		return nil, fmt.Errorf("%s: not a problems record", path)
	}
	return &p, nil
}
