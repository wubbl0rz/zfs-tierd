package zfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"zfs-tierd/internal/shell"
)

// zdbPool is how zdb opens an imported pool. zdb without -e finds a pool
// only through its cachefile, which cachefile=none lacks (Proxmox
// imports its pools so on every boot). With -e zdb reads the labels of
// the devices it is given instead; it only reads, the live pool is not
// touched. Only the pool's own leaf vdevs are given, so no other disk is
// read (or woken), and the pool is named by its GUID, so a stale or
// foreign pool of the same name on those devices cannot be opened.
type zdbPool struct {
	GUID   uint64
	Leaves []string
	// LeafGUIDs are the vdev GUIDs of the leaves, by path.
	LeafGUIDs map[string]uint64
}

// args returns the zdb arguments: -e, -p for every leaf, opts, the pool
// GUID and then after (an object number, say).
func (z zdbPool) args(opts []string, after ...string) []string {
	a := []string{"-e"}
	for _, l := range z.Leaves {
		a = append(a, "-p", l)
	}
	a = append(a, opts...)
	a = append(a, strconv.FormatUint(z.GUID, 10))
	return append(a, after...)
}

// zdbPoolOf takes the pool GUID and the paths of the leaf vdevs zdb
// needs to assemble the pool (data, special, dedup and log vdevs; cache
// and spare devices hold no pool config) from `zpool status -j
// --json-int <pool>`.
func zdbPoolOf(data []byte, pool string) (zdbPool, error) {
	var st statusJSON
	if err := json.Unmarshal(data, &st); err != nil {
		return zdbPool{}, fmt.Errorf("zpool status -j: %w", err)
	}
	p, ok := st.Pools[pool]
	if !ok {
		return zdbPool{}, fmt.Errorf("zpool status -j: pool %q missing", pool)
	}
	if p.PoolGUID == 0 {
		return zdbPool{}, fmt.Errorf("zpool status -j: no pool_guid for %q", pool)
	}
	z := zdbPool{GUID: p.PoolGUID, LeafGUIDs: map[string]uint64{}}
	for _, m := range []map[string]vdevJSON{p.Vdevs[pool].Vdevs, p.Special, p.Dedup, p.Logs} {
		for _, v := range m {
			z.Leaves = append(z.Leaves, v.leaves()...)
			v.leafGUIDs(z.LeafGUIDs)
		}
	}
	slices.Sort(z.Leaves)
	z.Leaves = slices.Compact(z.Leaves)
	if len(z.Leaves) == 0 {
		return zdbPool{}, fmt.Errorf("zpool status -j: no vdev paths for %q", pool)
	}
	return z, nil
}

// zdbPool reads how zdb opens pool (zdbPool) and returns the status
// it came from.
func (c *Client) zdbPool(ctx context.Context, pool string) (zdbPool, []byte, error) {
	js, err := c.R.Run(ctx, "zpool", "status", "-j", "--json-int", pool)
	if err != nil {
		return zdbPool{}, nil, err
	}
	z, err := zdbPoolOf(js, pool)
	return z, js, err
}

// ByIDDir is where the fix of a missing leaf imports the pool from.
const ByIDDir = "/dev/disk/by-id"

// leafStat is os.Stat; unit tests replace it.
var leafStat = os.Stat

// missing returns the leaves of z whose path does not exist.
func (z zdbPool) missing() []string {
	var out []string
	for _, l := range z.Leaves {
		if _, err := leafStat(l); errors.Is(err, fs.ErrNotExist) {
			out = append(out, l)
		}
	}
	return out
}

// Where udev's records of the block devices are; unit tests replace
// them.
var (
	sysBlockDir = "/sys/class/block"
	udevDataDir = "/run/udev/data"
	devDir      = "/dev"
)

// udevMembers finds the block devices that udev's blkid probe recorded
// as leaf vdevs of pool guid (ID_FS_TYPE=zfs_member, ID_FS_UUID the pool
// GUID, ID_FS_UUID_SUB the vdev GUID, both decimal) and returns their
// paths by vdev GUID. Only sysfs and udev's database are read: no disk
// is opened, none is woken.
func udevMembers(guid uint64) map[uint64]string {
	ents, err := os.ReadDir(sysBlockDir)
	if err != nil {
		return nil
	}
	out := map[uint64]string{}
	for _, e := range ents {
		dev, err := os.ReadFile(filepath.Join(sysBlockDir, e.Name(), "dev"))
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(udevDataDir, "b"+strings.TrimSpace(string(dev))))
		if err != nil {
			continue
		}
		var typ, pool, vdev string
		for _, line := range strings.Split(string(data), "\n") {
			k, v, _ := strings.Cut(strings.TrimPrefix(line, "E:"), "=")
			switch {
			case !strings.HasPrefix(line, "E:"):
			case k == "ID_FS_TYPE":
				typ = v
			case k == "ID_FS_UUID":
				pool = v
			case k == "ID_FS_UUID_SUB":
				vdev = v
			}
		}
		g, err := strconv.ParseUint(vdev, 10, 64)
		if typ != "zfs_member" || pool != strconv.FormatUint(guid, 10) || err != nil {
			continue
		}
		// sysfs writes a "/" in a device name as "!".
		out[g] = filepath.Join(devDir, strings.ReplaceAll(e.Name(), "!", "/"))
	}
	return out
}

// relocate returns z with the leaves gone replaced by the devices udev
// recorded with their vdev GUIDs (udevMembers); notFound lists the gone
// leaves udev knows nothing of.
func (z zdbPool) relocate(gone []string) (moved zdbPool, found map[string]string, notFound []string) {
	byGUID := udevMembers(z.GUID)
	found = map[string]string{}
	moved = zdbPool{GUID: z.GUID, LeafGUIDs: map[string]uint64{}}
	for _, l := range z.Leaves {
		g := z.LeafGUIDs[l]
		if slices.Contains(gone, l) {
			dev := byGUID[g]
			if g == 0 || dev == "" {
				notFound = append(notFound, l)
				continue
			}
			found[l] = dev
			l = dev
		}
		moved.Leaves = append(moved.Leaves, l)
		moved.LeafGUIDs[l] = g
	}
	slices.Sort(moved.Leaves)
	moved.Leaves = slices.Compact(moved.Leaves)
	return moved, found, notFound
}

// noSuchFile is how zdb reports that it found no label of the pool
// (strerror(ENOENT)).
const noSuchFile = "No such file or directory"

// LeafMissingError: zdb cannot open the pool because a leaf path from
// zpool status no longer exists, and udev knows no device with its vdev
// GUID (or zdb failed with those too).
type LeafMissingError struct {
	Pool    string
	Missing []string
	Err     error
}

func (e *LeafMissingError) Error() string {
	return fmt.Sprintf("leaf vdev paths of pool %s are gone (device renamed after the import?): %s: %v",
		e.Pool, strings.Join(e.Missing, ", "), e.Err)
}

func (e *LeafMissingError) Unwrap() error { return e.Err }

// LeafFix refreshes the device paths of pool (an export stops its use
// for a moment).
func LeafFix(pool string) string {
	p := shell.Quote(pool)
	return "zpool export " + p + " && zpool import -d " + ByIDDir + " " + p + "   # file vdevs: -d <their dir>"
}

// LeafMissingMsg is the warning when zdb opened the pool only with the
// devices udev recorded for the missing leaves.
const LeafMissingMsg = "leaf vdev paths of the pool are gone (device renamed after the import?); zdb opened the pool with the devices udev records for their vdev GUIDs"

// ErrLayoutChanged: the pool got new leaf vdevs while zdb read it twice.
var ErrLayoutChanged = errors.New("pool layout changed while zdb read it (zpool add, attach or replace?); the next run reads it again")

// leafWarned limits LeafMissingMsg to one per pool and leaf set an hour.
var leafWarned sync.Map

// zdbOpen runs one zdb call on pool: run gets the leaves of a fresh
// zpool status (and that status) and reports whether its output reached
// a reader (no retry then).
//
// zdb -e assembles a pool from the given leaves even if a whole
// top-level vdev is missing, as long as the metadata it needs is
// readable, so a leaf list that went stale is not noticed by zdb: the
// leaves are read again after a successful call, and if a leaf was added
// meanwhile (removed ones do no harm) the call is repeated once with the
// new list. A leaf path that no longer exists makes zdb fail with ENOENT:
// the call is repeated once with the devices udev recorded for those
// leaves' vdev GUIDs (relocate); directories are never searched, that
// would read (and wake) every disk in them.
func (c *Client) zdbOpen(ctx context.Context, pool string, run func(z zdbPool, status []byte) (delivered bool, err error)) error {
	for try := 0; ; try++ {
		z, js, err := c.zdbPool(ctx, pool)
		if err != nil {
			return err
		}
		delivered, err := run(z, js)
		if err != nil {
			if delivered || ctx.Err() != nil || !strings.Contains(err.Error(), noSuchFile) {
				return err
			}
			gone := z.missing()
			if len(gone) == 0 {
				return err
			}
			moved, found, notFound := z.relocate(gone)
			if len(notFound) > 0 {
				return &LeafMissingError{Pool: pool, Missing: gone, Err: err}
			}
			if _, rerr := run(moved, js); rerr != nil {
				return &LeafMissingError{Pool: pool, Missing: gone, Err: rerr}
			}
			k := pool + "\x00" + strings.Join(gone, "\x00")
			if last, ok := leafWarned.Load(k); !ok || time.Since(last.(time.Time)) > time.Hour {
				leafWarned.Store(k, time.Now())
				c.logger().Warn(LeafMissingMsg, "pool", pool, "missing", gone, "found", found, "fix", LeafFix(pool))
			}
			return nil
		}
		after, _, err := c.zdbPool(ctx, pool)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(after.Leaves, func(l string) bool { return !slices.Contains(z.Leaves, l) }) {
			return nil
		}
		if try > 0 {
			return fmt.Errorf("pool %s: %w", pool, ErrLayoutChanged)
		}
		c.logger().Debug("pool got new leaf vdevs while zdb read it, reading again", "pool", pool,
			"before", z.Leaves, "after", after.Leaves)
	}
}

// zdbRun runs zdb with opts on pool (zdbOpen); after follows the GUID.
func (c *Client) zdbRun(ctx context.Context, pool string, opts []string, after ...string) ([]byte, error) {
	var out []byte
	err := c.zdbOpen(ctx, pool, func(z zdbPool, _ []byte) (bool, error) {
		var err error
		out, err = c.R.Run(ctx, "zdb", z.args(opts, after...)...)
		return false, err
	})
	return out, err
}

// zdbStream is zdbRun with the output handed to fn while zdb runs; fn
// may be called again (zdbOpen) and must start over then.
func (c *Client) zdbStream(ctx context.Context, pool string, fn func(io.Reader) error, opts ...string) error {
	return c.zdbOpen(ctx, pool, func(z zdbPool, _ []byte) (bool, error) {
		var n countReader
		err := c.R.Stream(ctx, func(r io.Reader) error {
			n.r = r
			return fn(&n)
		}, "zdb", z.args(opts)...)
		return n.n > 0, err
	})
}

// countReader counts the bytes read through it.
type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
