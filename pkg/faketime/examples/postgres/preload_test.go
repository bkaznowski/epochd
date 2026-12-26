//go:build linux && (amd64 || arm64)

package main

import (
	"testing"

	"github.com/bkaznowski/epochd/pkg/faketime"
)

// PostgreSQL in preload mode, the service in vDSO mode. This is the one to start with.
//
// PostgreSQL starts a process for each connection. Preload mode puts those on the fake
// clock without any further options. It needs a program that uses the system's C library,
// which PostgreSQL does and most Go programs do not. That is why the service is in vDSO
// mode.
func TestPostgresPreload(t *testing.T) {
	s := newStack(t, faketime.NewSession(start))
	if err := s.startDatabase(faketime.ModePreload); err != nil {
		t.Fatal(err)
	}
	if err := s.startService(faketime.ModeVDSO); err != nil {
		t.Fatal(err)
	}
	s.testTrial(t)
}
