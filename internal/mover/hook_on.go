//go:build testhook

package mover

import (
	"os"
	"time"
)

// windowHook returns the window test hook (WindowHookEnv); only binaries
// built with the testhook tag read it.
func windowHook() string { return os.Getenv(WindowHookEnv) }

// markHook returns the mark test hook (MarkHookEnv).
func markHook() string { return os.Getenv(MarkHookEnv) }

// The timing knobs of the integration tests (CtimeToleranceEnv,
// WatchdogGraceEnv); an unset or invalid value keeps the default.
func init() {
	for env, v := range map[string]*time.Duration{CtimeToleranceEnv: &ctimeTolerance, WatchdogGraceEnv: &watchdogGrace} {
		if d, err := time.ParseDuration(os.Getenv(env)); err == nil && d >= 0 {
			*v = d
		}
	}
}
