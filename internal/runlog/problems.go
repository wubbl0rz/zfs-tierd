package runlog

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"zfs-tierd/internal/fsx"
)

// ProblemsFile keeps the warnings and errors of the last run, dry runs
// included, in the state directory: status shows them.
const ProblemsFile = "problems.json"

// MaxProblems is how many messages Problems keeps; the counts go on.
const MaxProblems = 20

// Problem is one WARN or ERROR line of a run.
type Problem struct {
	Level   string `json:"level"` // warn or error
	Message string `json:"message"`
	Err     string `json:"err,omitempty"`
	Fix     string `json:"fix,omitempty"`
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

// SaveProblems replaces the problems in stateDir with p.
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
	return fsx.WriteAtomic(filepath.Join(stateDir, ProblemsFile), append(b, '\n'), 0o600)
}

// LoadProblems reads the problems in stateDir; nil if none are recorded.
func LoadProblems(stateDir string) (*Problems, error) {
	if stateDir == "" {
		return nil, nil
	}
	path := filepath.Join(stateDir, ProblemsFile)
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
