//go:build linux && (amd64 || arm64)

package main

import (
	"testing"

	"github.com/bkaznowski/epochd/pkg/faketime"
)

// PostgreSQL and the service both in vDSO mode. Use it if PostgreSQL cannot be preloaded.
//
// PostgreSQL starts a process for each connection. In vDSO mode each process has a clock of
// its own, so the session has to follow them: that is what WithTracking is for. Without it,
// connections do not notice when the clock is changed.
func TestPostgresVDSO(t *testing.T) {
	s := newStack(t, faketime.NewSession(start, faketime.WithTracking()))
	if err := s.startDatabase(faketime.ModeVDSO); err != nil {
		t.Fatal(err)
	}
	if err := s.startService(faketime.ModeVDSO); err != nil {
		t.Fatal(err)
	}
	s.testTrial(t)
}
