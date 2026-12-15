//go:build testhook

package zfs

import (
	"os"
	"slices"
	"strings"
)

// OtherPoolSeen reports whether the windows on pool, a pool outside the
// config, are reported (OtherPoolsEnv); only binaries built with the
// testhook tag read it.
func OtherPoolSeen(pool string) bool {
	v, ok := os.LookupEnv(OtherPoolsEnv)
	return !ok || slices.Contains(strings.Split(v, ","), pool)
}
