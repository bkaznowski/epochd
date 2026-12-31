//go:build linux && (amd64 || arm64)

package faketime

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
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

func TestTrackerConcurrentAdvances(t *testing.T) {
	// A departed parent keeps the tree clock but needs no process writes.
	c := &ChildTracker{Handle: &Handle{clock: clockAt(in2030, true)}, parentGone: true}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 1000 {
				if err := c.Advance(time.Second); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if got := c.Handle.EffectiveTime().Sub(in2030); got != 8000*time.Second {
		t.Errorf("advanced %v, want 8000s", got)
	}
}

func TestWithSessionSetupFailure(t *testing.T) {
	needTool(t, "sleep")
	if os.Getenv(helperEnv) != "setup-failure" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWithSessionSetupFailure$", "-test.v")
		cmd.Env = append(os.Environ(), helperEnv+"=setup-failure")
		out, err := cmd.CombinedOutput()
		if err == nil || !bytes.Contains(out, []byte("deliberate setup failure")) || !bytes.Contains(out, []byte("child reaped")) {
			t.Fatalf("helper: %v\n%s", err, out)
		}
		return
	}
	cmd := exec.Command("sleep", "60")
	t.Cleanup(func() {
		if cmd.ProcessState != nil {
			t.Log("child reaped")
		} else if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	WithSession(t, in2030, func(s *Session) error {
		if err := s.Start(cmd); err != nil {
			return err
		}
		return errors.New("deliberate setup failure")
	}, nil, WithMode(ModePreload))
}

// A shared clock failure belongs to the session, not to individual processes.
func TestSharedClockFailureReportedOnce(t *testing.T) {
	s := NewSession(in2030)
	pre, err := s.sharedPreload()
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		h := newPreloadHandle(pre, os.Getpid(), s.clock)
		h.shared = true
		s.handles = append(s.handles, h)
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

func TestForgetWait(t *testing.T) {
	needTool(t, "true")
	s := NewTestSession(t, in2030, WithMode(ModePreload))
	cmd := exec.Command("true")
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if s.ForgetWait(pid) {
		t.Fatal("forgot a command before waiting")
	}
	if _, err := s.WaitPID(pid); err != nil {
		t.Fatal(err)
	}
	s.Prune()
	if _, err := s.WaitPID(pid); err != nil {
		t.Fatalf("Prune discarded the result: %v", err)
	}
	if !s.ForgetWait(pid) || s.ForgetWait(pid) {
		t.Fatal("expected to forget the completed wait exactly once")
	}
	if _, err := s.WaitPID(pid); !errors.Is(err, errNotInSession) {
		t.Fatalf("WaitPID after ForgetWait: %v", err)
	}
}
