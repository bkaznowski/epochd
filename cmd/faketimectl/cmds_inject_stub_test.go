//go:build !linux

package main

import (
	"strings"
	"testing"
)

// Outside Linux faketimectl is a client for the controller, and the commands that
// act on local processes have to say so.
func TestLocalCommandsAreLinuxOnly(t *testing.T) {
	for _, command := range []string{"inject", "reset", "run"} {
		if err := run([]string{command}); err == nil || !strings.Contains(err.Error(), "only supported on Linux") {
			t.Errorf("%s = %v, want a Linux-only error", command, err)
		}
	}
}
