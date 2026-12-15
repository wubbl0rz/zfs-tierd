// Package health decides whether the mover may work on a pool and keeps
// the error counters of the last successful start in a small state file.
package health

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/zfs"
)

// FileName is the state file in the state directory.
const FileName = "pool-health.json"

// Path returns the state file in stateDir, "" if stateDir is empty (no
// persistence: every run is a first run).
func Path(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, FileName)
}

// State is the content of the state file: the error counters per pool,
// saved when a run started work on the pool.
type State struct {
	Pools map[string]zfs.HealthCounters `json:"pools"`
}

// Load reads the state file; a missing file (or path "") is an empty
// state.
func Load(path string) (*State, error) {
	s := &State{Pools: map[string]zfs.HealthCounters{}}
	if path == "" {
		return s, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, s); err != nil {
		return &State{Pools: map[string]zfs.HealthCounters{}}, fmt.Errorf("%s: %w", path, err)
	}
	if s.Pools == nil {
		s.Pools = map[string]zfs.HealthCounters{}
	}
	return s, nil
}

// Save writes the state file atomically (nothing for path "").
func (s *State) Save(path string) error {
	if path == "" {
		return nil
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	// The state directory may not exist yet (first run, --state-dir).
	if err := fsx.MkdirState(filepath.Dir(path)); err != nil {
		return err
	}
	return fsx.WriteAtomic(path, append(b, '\n'), 0o600)
}

// Baseline returns the stored counters of pool, nil if there are none.
func (s *State) Baseline(pool string) *zfs.PoolHealth {
	c, ok := s.Pools[pool]
	if !ok {
		return nil
	}
	return c.Baseline()
}

// Verdict is the decision for one pool.
type Verdict struct {
	// Reason is empty if the mover may work on the pool, else a short
	// text for status columns: "pool DEGRADED", "scrub running",
	// "resilver running", "device removal running", "raidz expansion
	// running", "pool checkpoint exists", "new pool errors".
	Reason string
	// Details lists the counters that went up (Reason "new pool
	// errors").
	Details []string
}

// NewErrorsReason is the Reason for increased error counters.
const NewErrorsReason = "new pool errors"

// Gate decides whether the mover may start work on a pool: it must be
// ONLINE, without a running scrub, resilver, device removal or RAIDZ
// expansion (a paused scrub is fine: it does no I/O), without a
// checkpoint (zfs.PoolHealth.Problem), and its error counters must not have gone up since
// base (the counters of the last successful start; nil: first run, the
// current counters become the baseline). Between two batches the mover
// asks the same with the counters at the start of the run as base.
func Gate(h *zfs.PoolHealth, base *zfs.PoolHealth) Verdict {
	if p := h.Problem(); p != "" {
		return Verdict{Reason: p}
	}
	if d := h.NewErrors(base); len(d) > 0 {
		return Verdict{Reason: NewErrorsReason, Details: d}
	}
	return Verdict{}
}

// Fix returns the suggested commands for a verdict.
func Fix(pool string, v Verdict) []string {
	switch {
	case v.Reason == "":
		return nil
	case v.Reason == zfs.CheckpointExists:
		// While it exists, nothing moved frees SSD space.
		return []string{fmt.Sprintf("zpool checkpoint -d %s   # discard it (often forgotten after an upgrade); the mover skips the pool until then", shell.Quote(pool))}
	case strings.HasSuffix(v.Reason, " running"):
		return []string{fmt.Sprintf("zpool status %s   # the mover waits for the next night after it is done", shell.Quote(pool))}
	case v.Reason == NewErrorsReason:
		return []string{
			"zpool status -v " + shell.Quote(pool),
			fmt.Sprintf("zpool clear %s   # once the cause is dealt with; resets the counters, the next run goes on", shell.Quote(pool)),
		}
	}
	return []string{"zpool status -v " + shell.Quote(pool)}
}
