//go:build !testhook

package mover

// windowHook: release builds never run a test hook.
func windowHook() string { return "" }

// markHook: release builds never run a test hook.
func markHook() string { return "" }
