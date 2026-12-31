//go:build linux && (amd64 || arm64)

package faketime

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/ptracetest"
)

// stopModes are the ways a session can hold a program.
var stopModes = map[string][]SessionOption{
	"vdso":        nil,
	"tracking":    {WithTracking()},
	"main thread": {WithMainThreadTracking()},
	"preload":     {WithMode(ModePreload)},
}

// startShell starts a shell script in the session and waits until it says "ready".
func startShell(t *testing.T, s *Session, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() }) //nolint:errcheck
	if _, err := out.Read(make([]byte, 100)); err != nil {
		t.Fatalf("waiting for the program: %v", err)
	}
	return cmd
}

func isRunning(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestSessionStop(t *testing.T) {
	for name, opts := range stopModes {
		t.Run(name, func(t *testing.T) {
			s := NewSession(time.Now().Add(24*time.Hour), opts...)
			defer s.Close() //nolint:errcheck
			// Exits with a status of its own, which shows that the signal arrived.
			cmd := startShell(t, s, `trap "exit 7" TERM; echo ready; while :; do sleep 0.01; done`)
			pid := cmd.Process.Pid

			if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			if isRunning(pid) {
				t.Error("the program is still running")
			}
			if ws, err := s.WaitPID(pid); err != nil || ws.ExitStatus() != 7 {
				t.Errorf("WaitPID = %v, %v, want exit status 7", ws.ExitStatus(), err)
			}
			if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
				t.Errorf("a second Stop: %v", err)
			}
			s.Prune()
			if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
				t.Errorf("Stop after Prune: %v", err)
			}
		})
	}
}

func TestSessionStopAfterClose(t *testing.T) {
	for name, opts := range stopModes {
		t.Run(name, func(t *testing.T) {
			s := NewSession(time.Now().Add(24*time.Hour), opts...)
			cmd := startShell(t, s, `echo ready; exec sleep 60`)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			}
			if isRunning(cmd.Process.Pid) {
				t.Error("the program is still running")
			}
		})
	}
}

func TestSessionStopKills(t *testing.T) {
	defer func(d time.Duration) { stopTimeout = d }(stopTimeout)
	stopTimeout = 300 * time.Millisecond
	for name, opts := range stopModes {
		t.Run(name, func(t *testing.T) {
			s := NewSession(time.Now().Add(24*time.Hour), opts...)
			defer s.Close() //nolint:errcheck
			cmd := startShell(t, s, `trap "" TERM; echo ready; while :; do sleep 0.01; done`)
			err := s.Stop(cmd, syscall.SIGTERM)
			if err == nil || !strings.Contains(err.Error(), "was killed") {
				t.Errorf("Stop = %v, want an error that says it was killed", err)
			}
			if isRunning(cmd.Process.Pid) {
				t.Error("the program is still running")
			}
		})
	}
}

func TestSessionStopOtherPrograms(t *testing.T) {
	s := NewSession(time.Now())
	defer s.Close() //nolint:errcheck
	if err := s.Stop(nil, syscall.SIGTERM); err != nil {
		t.Errorf("no cmd: %v", err)
	}
	if err := s.Stop(exec.Command("true"), syscall.SIGTERM); err != nil {
		t.Errorf("a cmd that was never started: %v", err)
	}
	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		other.Process.Kill() //nolint:errcheck
		other.Wait()         //nolint:errcheck
	}()
	if err := s.Stop(other, syscall.SIGTERM); err == nil {
		t.Error("Stop accepted a program that the session did not start")
	}
	if !isRunning(other.Process.Pid) {
		t.Error("Stop signalled a program that the session did not start")
	}
}

// The session lets go of a tracked program shortly after it has exited. Until then it can
// look as if there is something to wait for.
func TestSessionStopBeforeTheSessionForgets(t *testing.T) {
	s := NewSession(time.Now().Add(24*time.Hour), WithTracking())
	defer s.Close() //nolint:errcheck
	cmd := startShell(t, s, `echo ready; exec sleep 60`)
	if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	s.Prune()
	s.mu.Lock()
	if s.cmds == nil {
		s.cmds = map[int]*exec.Cmd{}
	}
	s.cmds[cmd.Process.Pid] = cmd
	s.mu.Unlock()
	if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
		t.Errorf("Stop of a program that has exited: %v", err)
	}

	// It can also let go just after Stop has looked, before Stop waits.
	s.mu.Lock()
	delete(s.cmds, cmd.Process.Pid)
	delete(s.cmdWaiters, cmd.Process.Pid)
	s.mu.Unlock()
	if err := s.waitStopped(cmd, nil); err != nil {
		t.Errorf("waiting for a program that the session has let go of: %v", err)
	}
}

// A session lets go of a command once it is known to have exited, and only then: each
// one it keeps holds a file descriptor.
func TestSessionForgetsStoppedCommands(t *testing.T) {
	for name, opts := range stopModes {
		t.Run(name, func(t *testing.T) {
			s := NewSession(time.Now().Add(24*time.Hour), opts...)
			defer s.Close() //nolint:errcheck
			stopped, running := startShell(t, s, "echo ready; exec sleep 60"), startShell(t, s, "echo ready; exec sleep 60")
			if err := s.Stop(stopped, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			held := func(cmd *exec.Cmd) bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.cmds[cmd.Process.Pid] == cmd
			}
			for deadline := time.Now().Add(5 * time.Second); held(stopped); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the session still holds a command that has exited")
				}
			}
			if !isRunning(running.Process.Pid) {
				t.Fatal("the other program has exited")
			}
			if !held(running) {
				t.Error("the session let go of a command that is still running")
			}
		})
	}
}

// A program can be killed while the tracker puts the clock into what it has just
// replaced itself with. Its exit then reaches the code that does so, which used to lose
// it: Stop and WaitPID waited for good.
func TestStopDuringExec(t *testing.T) {
	for name, opts := range stopModes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
				s := NewSession(time.Now().Add(24*time.Hour), opts...)
				cmd := startShell(t, s, "echo ready; exec sleep 60") // killed about when it execs
				done := make(chan error, 1)
				go func() { done <- s.Stop(cmd, syscall.SIGKILL) }()
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("Stop does not return; pid %d is running: %v", cmd.Process.Pid, isRunning(cmd.Process.Pid))
				}
				if err := s.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
			}
		})
	}
}

// Close detaches a running program. Concurrent cleanup must still wait only once.
func TestSessionStopDetached(t *testing.T) {
	s := NewSession(in2030, WithTracking())
	cmd := startShell(t, s, "echo ready; exec sleep 60")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	for range 2 {
		go func() { done <- s.Stop(cmd, syscall.SIGTERM) }()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	pid := cmd.Process.Pid
	if ws, err := s.WaitPID(pid); err != nil || ws.Signal() != syscall.SIGTERM {
		t.Errorf("WaitPID returned %v, %v, want SIGTERM", ws, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmds[pid] != nil {
		t.Error("session still holds the detached command")
	}
}

func TestSessionStopDetachedAttach(t *testing.T) {
	needTool(t, "sh", "sleep")
	s := NewSession(in2030, WithTracking())
	defer s.Close() //nolint:errcheck
	cmd := exec.Command("sh", "-c", `trap 'sleep 0.5; exit 0' TERM; echo ready; while :; do :; done`)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }() //nolint:errcheck
	if _, err := out.Read(make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	ptracetest.Check(t, s.Attach(cmd.Process.Pid))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if isRunning(cmd.Process.Pid) {
		t.Error("Stop returned before the attached program exited")
	}
}

func TestSessionStopDetachedDirectWait(t *testing.T) {
	s := NewSession(in2030, WithTracking())
	cmd := startShell(t, s, `trap 'exit 0' TERM; echo ready; while :; do :; done`)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSessionStopDetachedCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := NewSession(in2030, WithTracking())
	defer s.Close() //nolint:errcheck
	cmd := exec.CommandContext(ctx, "sh", "-c", `trap 'exit 0' TERM; echo ready; while :; do :; done`)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	lines := startReading(t, s, cmd)
	defer cmd.Process.Kill() //nolint:errcheck
	if !lines.Scan() {
		t.Fatal("program did not become ready")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	cancel()
	eventually(t, "program to exit", func() bool { return !processRunning(cmd.Process.Pid) })
	if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
		t.Error(err)
	}
	if ws, err := s.WaitPID(cmd.Process.Pid); ws.ExitStatus() != 0 || !errors.Is(err, context.Canceled) {
		t.Errorf("WaitPID returned %v, %v", ws, err)
	}
}

// A writer can return the same error as a canceled command, even with a live context.
func TestSessionStopDetachedWriter(t *testing.T) {
	s := NewSession(in2030, WithTracking())
	defer s.Close() //nolint:errcheck
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `trap 'echo output >&2; exit 0' TERM; echo ready; while :; do :; done`)
	cmd.Stderr = failedOutput{context.Canceled}
	lines := startReading(t, s, cmd)
	defer cmd.Process.Kill() //nolint:errcheck
	if !lines.Scan() {
		t.Fatal("program did not become ready")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(cmd, syscall.SIGTERM); !errors.Is(err, context.Canceled) {
		t.Errorf("Stop returned %v, want the writer error", err)
	}
}
