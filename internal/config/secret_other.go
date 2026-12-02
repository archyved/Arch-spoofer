//go:build !windows

package config

import "strings"

// Non-Windows builds (development/tests) store keys as plain text in a 0600 file.
func protect(s string) string {
	if s == "" {
		return ""
	}
	return "plain:" + s
}

func unprotect(s string) string { return strings.TrimPrefix(s, "plain:") }
