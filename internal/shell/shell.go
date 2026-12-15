// Package shell quotes words for the commands the tool prints (fix lines,
// config's output): dataset names may contain spaces and ':', paths
// anything.
package shell

import "strings"

// Quote returns s as one POSIX shell word: unchanged if it is one
// already (letters, digits and _-.:/@%+=,), else in single quotes.
func Quote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-.:/@%+=,") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
