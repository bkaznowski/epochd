//go:build linux

// Package ptracetest decides what a test does when it cannot attach to a process.
package ptracetest

import (
	"errors"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// RequireEnv, when set, says that ptrace is permitted here, so that a test which finds
// that it is not fails, instead of being skipped where nobody notices. CI sets it.
const RequireEnv = "EPOCHD_REQUIRE_PTRACE"

// Check ends the test unless err, from attaching to a process that the test started, is
// nil. It skips the test if the system does not permit ptrace. Any other error is a bug.
func Check(t testing.TB, err error) {
	t.Helper()
	switch {
	case err == nil:
	case !notPermitted(err):
		t.Fatalf("cannot attach: %v", err)
	case os.Getenv(RequireEnv) != "":
		t.Fatalf("ptrace not permitted here, but %s is set: %v", RequireEnv, err)
	default:
		t.Skipf("ptrace not permitted here: %v", err)
	}
}

// notPermitted also looks at the text, as an error from the agent went through gRPC, which
// keeps nothing else.
func notPermitted(err error) bool {
	return errors.Is(err, unix.EPERM) || strings.Contains(err.Error(), unix.EPERM.Error())
}
