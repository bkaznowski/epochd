//go:build linux && (amd64 || arm64)

package faketime_test

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/faketime"
)

// These examples are compiled but not executed by go test. In a real test, t comes from the
// testing framework.

// The usual way to use the package in a test: one clock for all the programs that the test
// needs, and nothing to clean up.
func ExampleNewTestSession() {
	var t *testing.T // replaced by the real *testing.T in your test function

	s := faketime.NewTestSession(t, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	for _, cmd := range []*exec.Cmd{exec.Command("./database"), exec.Command("./service")} {
		if err := s.Start(cmd); err != nil {
			t.Fatal(err)
		}
	}
	// ... start a 14-day trial ...
	if err := s.Advance(15 * 24 * time.Hour); err != nil {
		t.Fatal(err)
	}
	// ... check that it has expired ...
}

// Outside a test, or to share a session between tests, clean up yourself. WithTracking
// keeps the processes that a program starts on the same clock.
func ExampleNewSession() {
	s := faketime.NewSession(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), faketime.WithTracking())
	defer s.Close() //nolint:errcheck

	service := exec.Command("./my-service")
	if err := s.Start(service); err != nil {
		panic(err)
	}
	// Not cmd.Wait: the session waits for the program itself.
	defer s.Stop(service, syscall.SIGTERM) //nolint:errcheck

	if err := s.Advance(365 * 24 * time.Hour); err != nil {
		panic(err)
	}
}

// Stop the clock before starting a program, so that the program never sees it move.
func ExampleSession_Freeze() {
	var t *testing.T // replaced by the real *testing.T in your test function

	deadline := time.Date(2030, 6, 30, 23, 59, 59, 0, time.UTC)
	s := faketime.NewTestSession(t, deadline)
	if err := s.Freeze(deadline); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(exec.Command("./my-service")); err != nil {
		t.Fatal(err)
	}

	// Advance keeps the clock stopped, one second later.
	if err := s.Advance(time.Second); err != nil {
		t.Fatal(err)
	}
	fmt.Println("at:", s.EffectiveTime(), "frozen:", s.IsFrozen())

	// SetTime starts it again.
	if err := s.SetTime(deadline); err != nil {
		t.Fatal(err)
	}
}

// Change the clock of a program that is already running. This needs root or CAP_SYS_PTRACE.
// When the test ends, the program goes back to the real clock and keeps running.
func ExampleSession_Attach() {
	var t *testing.T // replaced by the real *testing.T in your test function
	pid := 1234

	s := faketime.NewTestSession(t, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	if err := s.Attach(pid); err != nil {
		t.Fatal(err)
	}
}

// A session can fake some processes with LD_PRELOAD and others with ptrace and
// the vDSO, and one clock still drives them all. This filter uses preload for
// PostgreSQL, and the vDSO for the rest, such as Go and statically linked binaries, which
// LD_PRELOAD cannot affect. WithAutoMode chooses by looking at the binary instead.
// This example is compiled but not executed by go test.
func ExampleWithModeFilter() {
	target := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)

	s := faketime.NewSession(target, faketime.WithModeFilter(func(path string) faketime.Mode {
		if filepath.Base(path) == "postgres" {
			return faketime.ModePreload
		}
		return faketime.ModeVDSO
	}))
	defer s.Close() // releases the preload processes' state; call after they exit

	_ = s.Start(exec.Command("postgres", "-D", "/tmp/pgdata")) // preload: forks inherit the clock
	_ = s.Start(exec.Command("./my-go-service"))               // vdso: the Go runtime reads the vDSO directly

	// To decide for one process regardless of any filter:
	_ = s.StartMode(exec.Command("./launcher.sh"), faketime.ModeVDSO)

	// One call moves every process, in both modes.
	if err := s.Freeze(target.Add(24 * time.Hour)); err != nil {
		panic(err)
	}
	fmt.Println(len(s.PIDs()), "processes on one clock")
}
