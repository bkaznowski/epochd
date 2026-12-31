//go:build linux && (amd64 || arm64)

package faketime

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// cmdWaiter caches a single cmd.Wait() call's result behind a sync.Once, so
// WaitPID is safe to call concurrently or more than once for the same
// untracked pid — matching the tracked path's ergonomics, where Wait reads
// from an already-closed channel and so has the same property for free.
type cmdWaiter struct {
	once sync.Once
	ws   unix.WaitStatus
	err  error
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
	s.mu.Lock()
	if ct := s.trackerOfLocked(pid); ct != nil {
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
	s.mu.Unlock()

	cw.once.Do(func() {
		waitErr := cmd.Wait()
		if cmd.ProcessState == nil {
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
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			cw.err = waitErr
		}
	})
	if cmd != nil {
		s.forgetCmd(pid, cmd)
	}
	return cw.ws, cw.err
}

// ForgetWait releases the cached WaitPID result for an untracked command.
// Call it after WaitPID returns when the session runs many short-lived commands
// and no caller needs the result again. Later waits for this pid fail until a
// new command uses it. Waits already in progress keep their result.
//
// It returns false if there is no completed result to forget. Tracked commands
// keep their status in the tracker, which Prune releases.
func (s *Session) ForgetWait(pid int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	// WaitPID removes the command only after the shared wait has finished.
	if s.cmds[pid] != nil || s.cmdWaiters[pid] == nil {
		return false
	}
	delete(s.cmdWaiters, pid)
	return true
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
