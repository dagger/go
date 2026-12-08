package main

import "testing"

// A custom base's execs are run as root only when its user isn't: a root
// base keeps its execs' keys.
func TestIsRoot(t *testing.T) {
	for user, want := range map[string]bool{
		"":          true,
		"root":      true,
		"0":         true,
		"0:0":       true,
		"root:root": true,
		"0:1000":    true,
		"runner":    false,
		"1001":      false,
		"1001:1001": false,
		"nobody":    false,
		"rootless":  false,
	} {
		if got := isRoot(user); got != want {
			t.Errorf("isRoot(%q) = %v, want %v", user, got, want)
		}
	}
}
