//go:build !testhook

package zfs

// OtherPoolSeen reports whether the windows on pool, a pool outside the
// config, are reported: always outside of tests.
func OtherPoolSeen(string) bool { return true }
