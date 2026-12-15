//go:build testhook

package rewrite

import "os"

// hookProgram returns the test hook (HookEnv). Only binaries built with
// the testhook tag (test/run-integration.sh) read it.
func hookProgram() string { return os.Getenv(HookEnv) }

const hookEnabled = true
