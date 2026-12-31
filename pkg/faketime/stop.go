//go:build linux && (amd64 || arm64)

package faketime

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// stopTimeout is how long Stop waits for a program before it kills it.
var stopTimeout = 10 * time.Second

// Stop sends sig to a program that this session started, and waits for it to exit. It
// works whether or not the session tracks the program. With tracking, signalling the
// program and then calling cmd.Wait does not: that can swallow the signal, so that the
// program is never told to stop.
//
// The program's exit status is not an error, as it was asked to stop. Use WaitPID to get it,
// before or after. A program that is still running after 10 seconds is killed, and then
// Stop returns an error.
//
// If Stop waits for output from an untracked program or one detached by Close,
// it reports errors copying output or waiting for pipes, including exec.ErrWaitDelay.
// Otherwise Stop returns nil for a program that has exited already, and for a cmd that is nil or was
// never started, so cleanup code can call it for everything it may have started. It can be
// called before or after Close, but not at the same time. It stops only the program itself,
// and not the ones that the program started. A program that is paused is continued, as it
// would not act on sig otherwise.
//
// If exec.CommandContext made cmd, call cmd.Wait once Stop has returned, and ignore its
// error. With tracking nothing else does, and Go then keeps a goroutine that waits for the
// context.
//
// Choose the signal that makes the program exit soon. PostgreSQL, for one, waits on SIGTERM
// until every client has disconnected. Use syscall.SIGINT for it, which does not wait.
func (s *Session) Stop(cmd *exec.Cmd, sig os.Signal) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	s.mu.Lock()
	ct := s.trackerOfLocked(pid)
	if ct == nil && s.cmds[pid] == cmd && s.forgetWaitedLocked(pid, cmd) {
		s.mu.Unlock()
		return nil
	}
	cw := s.cmdWaiters[pid]
	waited := cw != nil && cw.started
	ours := ct != nil || waited || s.cmds[pid] == cmd
	s.mu.Unlock()
	if !ours {
		// The session forgets a tracked program some time after it has exited.
		if errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
			return nil
		}
		return fmt.Errorf("faketime: Session.Stop: pid %d was not started by this session", pid)
	}

	paused := isPaused(pid)
	if err := cmd.Process.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("faketime: Session.Stop: pid %d: %w", pid, err)
	}
	if paused {
		cmd.Process.Signal(syscall.SIGCONT) //nolint:errcheck // it may have ended
	}
	done := make(chan error, 1)
	go func() { done <- s.waitStopped(cmd, ct) }()

	select {
	case err := <-done:
		return err
	case <-time.After(stopTimeout):
	}
	cmd.Process.Kill() //nolint:errcheck
	err := fmt.Errorf("faketime: Session.Stop: pid %d was still running %v after %v, and was killed", pid, stopTimeout, sig)
	select {
	case e := <-done:
		return errors.Join(err, e)
	case <-time.After(stopTimeout):
		return fmt.Errorf("faketime: Session.Stop: pid %d has not finished %v after %v and SIGKILL (does something else still hold its output open?)", pid, 2*stopTimeout, sig)
	}
}

// waitStopped waits for cmd to exit. ct is its tracker, if it has one.
func (s *Session) waitStopped(cmd *exec.Cmd, ct *ChildTracker) error {
	if ct == nil || !s.waitTracked(cmd, ct) {
		// The session lets go of a tracked program some time after it has exited. Before
		// that there is no child left to wait for, and after it the pid is unknown.
		_, err := s.waitPID(cmd.Process.Pid, true)
		if errors.Is(err, syscall.ECHILD) || errors.Is(err, errNotInSession) {
			return nil
		}
		return err
	}
	return nil
}

// waitTracked reports whether the tracker or a direct cmd.Wait collected the exit status.
func (s *Session) waitTracked(cmd *exec.Cmd, ct *ChildTracker) bool {
	if ct.waitParent() {
		return true
	}
	// Once the tracker has detached, Stop and WaitPID share the ordinary
	// command waiter, even if the closed tracker is still in the session.
	ct.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	pid := ct.parentPID
	if !ct.started && !ct.waitTaken && s.cmds[pid] != cmd {
		// Attach only received a PID. Stop supplies the command for the first time.
		if s.cmds == nil {
			s.cmds = make(map[int]*exec.Cmd)
		}
		s.cmds[pid] = cmd
		delete(s.cmdWaiters, pid) // a previous program may have had this PID
	}
	if s.forgetWaitedLocked(pid, cmd) {
		return true
	}
	ct.waitTaken = true
	return false
}

// isPaused reports whether pid is paused, by SIGSTOP for one. It can also report true for a
// tracked process that is stopped for a moment to report something else.
func isPaused(pid int) bool {
	stat, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)) // it may have ended
	_, rest, _ := bytes.Cut(stat[bytes.LastIndexByte(stat, ')')+1:], []byte(" "))
	return len(rest) > 0 && (rest[0] == 'T' || rest[0] == 't')
}
