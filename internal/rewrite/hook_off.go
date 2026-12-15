//go:build !testhook

package rewrite

// hookProgram: release builds never run a test hook, whatever the
// environment says (it would run a program as root).
func hookProgram() string { return "" }

const hookEnabled = false
