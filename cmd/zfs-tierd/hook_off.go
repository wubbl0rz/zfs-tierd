//go:build !testhook

package main

import "time"

// emergencyInterval: release builds always check every
// DefaultEmergencyInterval.
func emergencyInterval() time.Duration { return DefaultEmergencyInterval }

// configPoll: release builds look at the config file every
// DefaultConfigPoll and load a change after DefaultConfigSettle.
func configPoll() (poll, settle time.Duration) { return DefaultConfigPoll, DefaultConfigSettle }
