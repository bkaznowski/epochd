//go:build linux && (amd64 || arm64)

package faketime

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestResetClearsOffset(t *testing.T) {
	s := NewSession(in2030)
	if err := s.Freeze(in2030); err != nil {
		t.Fatal(err)
	}
	if err := s.Reset(); err != nil {
		t.Fatal(err)
	}
	// Even a small offset would grow with the time spent waiting for opMu.
	if s.clock != (clock{}) {
		t.Errorf("Reset left clock %+v", s.clock)
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestWaitPIDReportsCopyError(t *testing.T) {
	needTool(t, "echo")
	s := NewTestSession(t, in2030, WithMode(ModePreload))
	cmd := exec.Command("echo", "output")
	cmd.Stdout = brokenWriter{}
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		status, err := s.WaitPID(cmd.Process.Pid)
		if status.ExitStatus() != 0 || !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("exit %v, error %v, want success and a copy error", status, err)
		}
	}
	if err := s.Stop(cmd, syscall.SIGTERM); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("Stop lost the copy error: %v", err)
	}
}

// A shared clock failure belongs to the session, not to individual processes.
func TestSharedClockFailureReportedOnce(t *testing.T) {
	s := NewSession(in2030)
	pre, err := s.sharedPreload()
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		s.handles = append(s.handles, newPreloadHandle(pre, os.Getpid(), s.clock))
	}
	if err := pre.Close(); err != nil {
		t.Fatal(err)
	}
	err = s.Advance(time.Hour)
	var missed *MissedError
	if err == nil || errors.As(err, &missed) {
		t.Fatalf("want one shared clock error, got %v", err)
	}
}
