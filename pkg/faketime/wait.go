//go:build linux && (amd64 || arm64)

package faketime

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

// cmdWaiter caches a single cmd.Wait() call's result behind a sync.Once, so
// WaitPID is safe to call concurrently or more than once for the same
// untracked pid — matching the tracked path's ergonomics, where Wait reads
// from an already-closed channel and so has the same property for free.
type cmdWaiter struct {
	started  bool // guarded by Session.mu
	noChild  bool // Wait itself failed with ECHILD, rather than an output writer
	canceled atomic.Bool
	once     sync.Once
	ws       unix.WaitStatus
	err      error
}

// errNotInSession is what WaitPID says of a pid the session does not know, or no longer does.
var errNotInSession = errors.New("not found in this session")

// WaitPID blocks until pid — the top-level pid from a previous call to
// Start (not a forked descendant) — exits, and returns its final wait
// status. Works the same way regardless of whether tracking is enabled for
// pid, so callers do not need to know or care which applies: it delegates
// to the ChildTracker's own Wait if pid is tracked (see ChildTracker.Wait
// for why that matters — calling cmd.Wait() yourself instead races the
// tracker's internal wait4-based bookkeeping for the same pid and can
// misbehave); otherwise it safely wraps cmd.Wait() itself, caching the
// result behind a sync.Once so it's just as safe to call concurrently or
// more than once for the same pid as the tracked path is.
//
// For untracked commands, a successful exit can come with an error copying
// output or waiting for pipes. A nonzero exit is reported in the status.
//
// Either way, callers should use WaitPID instead of calling cmd.Wait()
// directly on a cmd added to this Session via Start.
//
// There is one difference. If cmd.Stdout or cmd.Stderr is a buffer, or anything else that
// is not an *os.File, a goroutine copies the output to it, and only cmd.Wait waits for
// that goroutine. For a tracked process WaitPID does not, so call cmd.Wait before reading
// the buffer, once WaitPID has returned:
//
//	ws, err := s.WaitPID(cmd.Process.Pid)
//	_ = cmd.Wait() // waits for the output; ws has the exit status, so ignore the error
//
// WaitPID leaves this to the caller because cmd.Wait also waits for every child process
// that still has the output open, and closes what cmd.StdoutPipe returned.
//
// One resource note for tracked processes. Go keeps a process descriptor (a pidfd)
// for every command it starts, and releases it in cmd.Wait. A tracked process is
// reaped by its tracker and never goes through cmd.Wait, so its descriptor is held
// until the garbage collector finalises the os.Process. The session itself lets go of
// a command as soon as its process has exited (or WaitPID has returned for it), so the
// descriptor is bounded by what the caller still references; a program that starts
// thousands of tracked processes without allocating much can nevertheless run into its
// descriptor limit, and calling cmd.Process.Release() after WaitPID returns gives the
// descriptor back at once (and, as Release always does, sets cmd.Process.Pid to -1).
// For a command that exec.CommandContext made, Go also keeps a goroutine, which ends only
// when cmd.Wait is called.
//
// Returns an error if pid was never added to this session via Start (or was,
// but its cmd/tracker can no longer be found — e.g. after Prune).
func (s *Session) WaitPID(pid int) (unix.WaitStatus, error) {
	return s.waitPID(pid, false)
}

func (s *Session) waitPID(pid int, stopping bool) (unix.WaitStatus, error) {
	s.mu.Lock()
	// Stop can take over waiting after Close detaches a live program.
	// Its waiter then owns the result even while the closed tracker remains.
	if ct := s.trackerOfLocked(pid); ct != nil && !ct.waitTaken {
		s.mu.Unlock()
		return ct.Wait()
	}

	// A wait already started or finished keeps its result here, after the command itself
	// has been let go.
	cw, ok := s.cmdWaiters[pid]
	cmd := s.cmds[pid]
	if !ok {
		if cmd == nil {
			s.mu.Unlock()
			return unix.WaitStatus(0), fmt.Errorf("faketime: Session.WaitPID: pid %d %w", pid, errNotInSession)
		}
		if s.cmdWaiters == nil {
			s.cmdWaiters = make(map[int]*cmdWaiter)
		}
		cw = &cmdWaiter{}
		s.cmdWaiters[pid] = cw
	}
	cw.started = true
	s.mu.Unlock()

	cw.once.Do(func() {
		waitErr := cmd.Wait()
		if cmd.ProcessState == nil {
			cw.noChild = errors.Is(waitErr, syscall.ECHILD)
			cw.err = fmt.Errorf("faketime: Session.WaitPID: pid %d: wait did not produce a process state: %w", pid, waitErr)
			return
		}
		sysWS, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
		if !ok {
			cw.err = fmt.Errorf("faketime: Session.WaitPID: pid %d: unexpected process state type %T", pid, cmd.ProcessState.Sys())
			return
		}
		cw.ws = unix.WaitStatus(sysWS)
		// The status already describes a nonzero exit. Preserve other failures,
		// including errors copying output and exec.ErrWaitDelay.
		// A writer may itself return an ExitError from another command.
		if cmd.ProcessState.Success() {
			cw.err = waitErr
		}
	})
	if cmd != nil {
		s.forgetCmd(pid, cmd)
	}
	if stopping && cw.noChild {
		return cw.ws, nil
	}
	// Stop accepts a successful cancellation. Keep the original error for
	// WaitPID, and never suppress a timeout from a writer.
	if stopping && cw.canceled.Load() && (cw.err == context.Canceled || cw.err == context.DeadlineExceeded) {
		return cw.ws, nil
	}
	return cw.ws, cw.err
}

// trackerOfLocked returns the tracker of a process the session started or attached to, or
// nil if it has none. The caller holds mu.
func (s *Session) trackerOfLocked(pid int) *ChildTracker {
	for _, ct := range slices.Backward(s.trackers) {
		if ct.parentPID == pid && !ct.pidReused {
			return ct
		}
	}
	return nil
}

// A writer can return the very same context error as os/exec. Observe
// whether CommandContext actually canceled the program before Wait returned.
func observeCancel(cmd *exec.Cmd) *cmdWaiter {
	cancel := cmd.Cancel
	if cancel == nil {
		return nil
	}
	cw := new(cmdWaiter)
	cmd.Cancel = func() error {
		err := cancel()
		if err == nil {
			cw.canceled.Store(true)
		}
		return err
	}
	return cw
}

func (s *Session) recordStartLocked(cmd *exec.Cmd, cw *cmdWaiter) {
	s.addCmdLocked(cmd)
	if cw != nil {
		if s.cmdWaiters == nil {
			s.cmdWaiters = make(map[int]*cmdWaiter)
		}
		s.cmdWaiters[cmd.Process.Pid] = cw
	}
}

// addCmdLocked records a command the session started, by pid. What the session still has
// of an earlier process with the same pid is not this one's. That process has gone, so its
// handle and the result cached for it are dropped. Its tracker stays, for the child
// processes that it may still follow. Call it before adding the new process's own handle
// and tracker.
func (s *Session) addCmdLocked(cmd *exec.Cmd) {
	if s.cmds == nil {
		s.cmds = make(map[int]*exec.Cmd)
	}
	pid := cmd.Process.Pid
	s.cmds[pid] = cmd
	delete(s.cmdWaiters, pid)
	for _, ct := range s.trackers {
		if ct.parentPID == pid {
			ct.pidReused = true
		}
	}
	s.handles = slices.DeleteFunc(s.handles, func(h *Handle) bool { return h.PID() == pid })
}

// forgetCmd stops the session holding cmd. The session keeps every command it starts
// for WaitPID, and a command holds the process descriptor Go opened for it, so a
// session that kept them all would pin one descriptor per process it ever started.
func (s *Session) forgetCmd(pid int, cmd *exec.Cmd) {
	s.mu.Lock()
	if s.cmds[pid] == cmd {
		delete(s.cmds, pid)
		// A tracker that reaped the command never needed the cancellation observer.
		if cw := s.cmdWaiters[pid]; cw != nil && !cw.started {
			delete(s.cmdWaiters, pid)
		}
	}
	s.mu.Unlock()
}

// forgetCmdWhenGone calls forgetCmd once the tracked process has exited. WaitPID for a
// tracked process is answered by the tracker, not cmd. If the tracker is closed first the
// process is still running, detached, and stays on the list so that it can still be
// found and cleaned up.
func (s *Session) forgetCmdWhenGone(ct *ChildTracker, pid int, cmd *exec.Cmd) {
	if !ct.waitParent() {
		return
	}
	s.forgetCmd(pid, cmd)
}
