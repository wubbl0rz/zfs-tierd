//go:build testhook

package main

import (
	"os"
	"time"
)

// EmergencyIntervalEnv shortens the daemon's emergency check interval in
// testhook builds (integration tests).
const EmergencyIntervalEnv = "ZFS_TIERD_TEST_EMERGENCY_INTERVAL"

// emergencyInterval: the test hook's value if set and valid.
func emergencyInterval() time.Duration {
	if d, err := time.ParseDuration(os.Getenv(EmergencyIntervalEnv)); err == nil && d > 0 {
		return d
	}
	return DefaultEmergencyInterval
}
