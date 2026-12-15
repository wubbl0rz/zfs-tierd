package zfs

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// KstatDir is where the SPL publishes the per-pool kstats.
const KstatDir = "/proc/spl/kstat/zfs"

// SyncedTxg returns the last committed txg of pool from the txg history
// kstat (<dir>/<pool>/txgs; state "C"). Measured 2026-12-05, ZFS 2.4.4:
// the file lists the last zfs_txg_history (default 100) txgs, the last
// line is the open one ("O"); after `zpool sync` the newest "C" line is
// the txg just written, and every block written later is born in a
// higher txg. `zdb -u` is no alternative: it reads the uberblock from
// disk and lagged two txgs behind in the same test. ok is false if the
// history holds no committed txg (zfs_txg_history=0).
func SyncedTxg(dir, pool string) (txg uint64, ok bool, err error) {
	f, err := os.Open(filepath.Join(dir, pool, "txgs"))
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) < 3 || fs[2] != "C" {
			continue
		}
		n, err := strconv.ParseUint(fs[0], 10, 64)
		if err != nil {
			continue
		}
		if n > txg {
			txg, ok = n, true
		}
	}
	return txg, ok, sc.Err()
}

// PoolGUID returns the GUID of an imported pool.
func (c *Client) PoolGUID(ctx context.Context, pool string) (uint64, error) {
	out, err := c.R.Run(ctx, "zpool", "get", "-Hp", "-o", "value", "guid", pool)
	if err != nil {
		return 0, err
	}
	g, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("zpool get guid %s: %w", pool, err)
	}
	return g, nil
}

// Snapshot is one snapshot with what the shared-block rules need.
type Snapshot struct {
	Name      string // dataset@snap
	CreateTxg uint64
	Creation  time.Time
	// Clones are the datasets cloned from this snapshot.
	Clones []string
}

// Dataset returns the dataset the snapshot belongs to.
func (s Snapshot) Dataset() string {
	ds, _, _ := strings.Cut(s.Name, "@")
	return ds
}

// Snapshots lists the snapshots of root and all its descendants (one
// `zfs list -t snapshot -r`). A dataset without snapshots lists none.
func (c *Client) Snapshots(ctx context.Context, root string) ([]Snapshot, error) {
	out, err := c.R.Run(ctx, "zfs", "list", "-H", "-p", "-t", "snapshot", "-r", "-o", "name,createtxg,creation,clones", root)
	if err != nil {
		return nil, err
	}
	return ParseSnapshots(string(out))
}

// ParseSnapshots parses `zfs list -H -p -o name,createtxg,creation,clones`.
func ParseSnapshots(out string) ([]Snapshot, error) {
	var snaps []Snapshot
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			return nil, fmt.Errorf("zfs list -t snapshot: unexpected line %q", line)
		}
		txg, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("zfs list -t snapshot: createtxg of %s: %w", f[0], err)
		}
		cr, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("zfs list -t snapshot: creation of %s: %w", f[0], err)
		}
		s := Snapshot{Name: f[0], CreateTxg: txg, Creation: time.Unix(cr, 0)}
		if f[3] != "" && f[3] != "-" {
			s.Clones = strings.Split(f[3], ",")
		}
		snaps = append(snaps, s)
	}
	return snaps, nil
}

// CreateTxg returns the createtxg of a dataset or snapshot.
func (c *Client) CreateTxg(ctx context.Context, name string) (uint64, error) {
	p, err := c.DatasetProps(ctx, name, "createtxg")
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(p["createtxg"].Value, 10, 64)
}
