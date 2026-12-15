package zfs

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Prop is one property value with its raw source.
type Prop struct {
	Value  string
	Source string
}

// DatasetProps fetches several properties of one dataset in one call
// (parsable values, -p; JSON, see getjson.go). Missing user properties
// come back as "-".
func (c *Client) DatasetProps(ctx context.Context, dataset string, props ...string) (map[string]Prop, error) {
	out, err := c.R.Run(ctx, "zfs", "get", "-j", "-p", strings.Join(props, ","), dataset)
	if err != nil {
		return nil, err
	}
	names, all, err := parseGetJSON(out)
	if err != nil {
		return nil, fmt.Errorf("zfs get %s: %w", dataset, err)
	}
	if len(names) != 1 || names[0] != dataset {
		return nil, fmt.Errorf("zfs get %s: unexpected datasets %q", dataset, names)
	}
	m := all[dataset]
	for _, p := range props {
		if _, ok := m[p]; !ok {
			return nil, fmt.Errorf("zfs get %s: property %s missing", dataset, p)
		}
	}
	return m, nil
}

// PoolFeature returns the state of a pool feature: disabled, enabled or
// active. ok is false if this ZFS does not know the feature.
func (c *Client) PoolFeature(ctx context.Context, pool, feature string) (state string, ok bool, err error) {
	// An unknown feature yields empty output and exit 0 (ZFS 2.4.1).
	out, err := c.R.Run(ctx, "zpool", "get", "-H", "-o", "value", "feature@"+feature, pool)
	if err != nil {
		return "", false, err
	}
	v := strings.TrimSpace(string(out))
	switch v {
	case "disabled", "enabled", "active":
		return v, true, nil
	case "", "-":
		return "", false, nil
	}
	return "", false, fmt.Errorf("zpool get feature@%s %s: unexpected value %q", feature, pool, v)
}

// PoolExists reports whether the pool is imported.
func (c *Client) PoolExists(ctx context.Context, pool string) (bool, error) {
	_, err := c.R.Run(ctx, "zpool", "list", "-H", "-o", "name", pool)
	if err == nil {
		return true, nil
	}
	if ce, ok := err.(*CmdError); ok && strings.Contains(ce.Stderr, "no such pool") {
		return false, nil
	}
	return false, err
}

// IsNotExist reports whether err says a dataset or pool does not exist.
func IsNotExist(err error) bool {
	ce, ok := err.(*CmdError)
	return ok && (strings.Contains(ce.Stderr, "dataset does not exist") || strings.Contains(ce.Stderr, "no such pool"))
}

// Sync forces all pending writes of the pool to disk (`zpool sync`).
func (c *Client) Sync(ctx context.Context, pool string) error {
	_, err := c.R.Run(ctx, "zpool", "sync", pool)
	return err
}

// Pools lists the imported pools.
func (c *Client) Pools(ctx context.Context) ([]string, error) {
	out, err := c.R.Run(ctx, "zpool", "list", "-H", "-o", "name")
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// FilesystemProps fetches properties of all filesystems in pool (the
// root included) in one call. names keeps the order of zfs get (parents
// before children).
func (c *Client) FilesystemProps(ctx context.Context, pool string, props ...string) (names []string, m map[string]map[string]Prop, err error) {
	return c.RecursiveProps(ctx, pool, "filesystem", props...)
}

// RecursiveProps fetches properties of dataset and all its descendants of
// the given types ("filesystem", "filesystem,volume") in one call (JSON,
// see getjson.go). names keeps the order of zfs get (parents before
// children).
func (c *Client) RecursiveProps(ctx context.Context, dataset, types string, props ...string) (names []string, m map[string]map[string]Prop, err error) {
	out, err := c.R.Run(ctx, "zfs", "get", "-j", "-p", "-r", "-t", types, strings.Join(props, ","), dataset)
	if err != nil {
		return nil, nil, err
	}
	names, m, err = parseGetJSON(out)
	if err != nil {
		return nil, nil, fmt.Errorf("zfs get -r %s: %w", dataset, err)
	}
	for _, n := range names {
		if n != dataset && !strings.HasPrefix(n, dataset+"/") {
			return nil, nil, fmt.Errorf("zfs get -r %s: unexpected dataset %s", dataset, n)
		}
		for _, p := range props {
			if _, ok := m[n][p]; !ok {
				return nil, nil, fmt.Errorf("zfs get -r %s: property %s of %s missing", dataset, p, n)
			}
		}
	}
	return names, m, nil
}

// SetProp sets one property of a dataset (`zfs set prop=value dataset`).
func (c *Client) SetProp(ctx context.Context, dataset, prop, value string) error {
	_, err := c.R.Run(ctx, "zfs", "set", prop+"="+value, dataset)
	return err
}

// QuotaUse is a user or group at or over its block quota on one dataset
// (userquota@, groupquota@ or the defaults): zfs rewrite fails on its
// files with EDQUOT (zfs_id_overblockquota).
type QuotaUse struct {
	Group       bool // a group, else a user
	ID          uint32
	Used, Quota uint64
}

func (q QuotaUse) String() string {
	kind := "user"
	if q.Group {
		kind = "group"
	}
	return fmt.Sprintf("%s %d (%s of %s)", kind, q.ID, sizeIEC(q.Used), sizeIEC(q.Quota))
}

// sizeIEC formats n bytes with binary units ("1.5M").
func sizeIEC(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%c", float64(n)/float64(div), "KMGTP"[exp])
}

// OverQuota lists the users and groups of dataset whose used space has
// reached their block quota (`zfs userspace`/`zfs groupspace` with
// numeric IDs; the quota column includes defaultuserquota and
// defaultgroupquota, measured 2026-12-05, ZFS 2.4.4). Like ZFS, it
// counts used >= quota. SMB SIDs (no numeric ID) are left out.
func (c *Client) OverQuota(ctx context.Context, dataset string) ([]QuotaUse, error) {
	var out []QuotaUse
	for _, kind := range []string{"userspace", "groupspace"} {
		b, err := c.R.Run(ctx, "zfs", kind, "-H", "-n", "-p", "-o", "name,used,quota", dataset)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(b), "\n") {
			if line == "" {
				continue
			}
			f := strings.Split(line, "\t")
			if len(f) != 3 {
				return nil, fmt.Errorf("zfs %s %s: unexpected line %q", kind, dataset, line)
			}
			id, err1 := strconv.ParseUint(f[0], 10, 32)
			used, err2 := strconv.ParseUint(f[1], 10, 64)
			quota, err3 := strconv.ParseUint(f[2], 10, 64)
			if err1 != nil {
				continue
			}
			if err2 != nil || err3 != nil {
				return nil, fmt.Errorf("zfs %s %s: unexpected line %q", kind, dataset, line)
			}
			if quota > 0 && used >= quota {
				out = append(out, QuotaUse{Group: kind == "groupspace", ID: uint32(id), Used: used, Quota: quota})
			}
		}
	}
	return out, nil
}
