//go:build !testhook

package main

import "time"

// emergencyInterval: release builds always check every
// DefaultEmergencyInterval.
func emergencyInterval() time.Duration { return DefaultEmergencyInterval }
