//go:build linux && (amd64 || arm64)

package faketime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"
)

// Close stops all child tracker goroutines, resets tracked children to the
// real clock, and detaches ptrace from every tracked process. It is a no-op
// for sessions without trackers or a preload clock. The parent processes continue running after Close —
// call Reset before Close if you want to snap them back to the real clock.
//
// If the session started any process in a preload mode it also releases the
// session's preload clock, the shared state and the temporary copy of the
// library, and is required for that reason. Call it after the processes (and
// their descendants) have exited; the fake clock is gone once it returns, so
// call Reset first if you still want the processes on real time.
//
// A Start or Attach that is under way in another goroutine is waited for, and released with
// the rest. One that begins while Close runs returns an error. Afterwards the session can be
// used again, and then has to be closed again. Otherwise a second Close does nothing more.
func (s *Session) Close() error {
	s.openMu.Lock()
	defer s.openMu.Unlock()
	s.mu.Lock()
	trackers := make([]*childTracker, len(s.trackers))
	copy(trackers, s.trackers)
	pre := s.pre
	s.pre = nil
	s.mu.Unlock()

	var preErrs []error
	if pre != nil {
		preErrs = append(preErrs, pre.Close())
	}
	if len(trackers) == 0 {
		return errors.Join(preErrs...)
	}
	errs := make([]error, len(trackers))
	var wg sync.WaitGroup
	for i, ct := range trackers {
		wg.Add(1)
		go func(i int, ct *childTracker) {
			defer wg.Done()
			errs[i] = ct.Close()
		}(i, ct)
	}
	wg.Wait()
	return errors.Join(append(errs, preErrs...)...)
}

// exitSeenTimeout is how long Prune waits for trackers to notice that their programs have
// exited. They need a moment. One that follows only the main thread may never notice.
var exitSeenTimeout = time.Second

// forgetWaitedLocked releases commands reaped directly by cmd.Wait. Signal(0)
// checks the Go process handle without racing a write to cmd.ProcessState.
// A zombie still needs WaitPID, and a session wait may still be copying output.
// The caller holds s.mu.
func (s *Session) forgetWaitedLocked(pid int, cmd *exec.Cmd) bool {
	if cw := s.cmdWaiters[pid]; cw != nil && cw.started {
		return false
	}
	if !errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
		return false
	}
	delete(s.cmds, pid)
	delete(s.cmdWaiters, pid)
	return true
}

// Prune removes handles for processes that are no longer alive and returns the
// number of handles removed. For sessions created with WithTracking, trackers
// whose parent process has exited are also closed and removed, unless they still
// follow child processes that it left behind: those stay on the session's clock, and
// their tracker goes with the first Prune after they have exited. A preload handle
// process that has exited is dropped like any other: the clock belongs to the
// session, so descendants it left behind stay on it and still follow SetTime.
// Prune also releases commands waited for directly with cmd.Wait.
func (s *Session) Prune() int {
	s.mu.Lock()
	var kept, done []*childTracker
	parentGone := make(map[*handle]bool, len(s.trackers))
	n := 0
	for _, ct := range s.trackers {
		gone := ct.parentDead()
		parentGone[ct.parent] = gone
		if gone && !ct.pruned {
			ct.pruned = true
			n++
		}
		if gone && !ct.hasLiveChildren() {
			done = append(done, ct)
		} else {
			kept = append(kept, ct)
		}
	}
	s.trackers = kept
	for pid, cmd := range s.cmds {
		s.forgetWaitedLocked(pid, cmd)
	}
	s.handles = slices.DeleteFunc(s.handles, func(h *handle) bool {
		if gone, tracked := parentGone[h]; tracked {
			return gone // counted above
		}
		if h.IsAlive() {
			return false
		}
		n++
		return true
	})
	s.mu.Unlock()

	// Close the trackers outside the lock — Close waits for the watchLoop goroutine. The
	// tracker may not have collected the exit status of its program yet, which a WaitPID in
	// another goroutine can be waiting for.
	ctx, cancel := context.WithTimeout(context.Background(), exitSeenTimeout)
	defer cancel()
	for _, ct := range done {
		select {
		case <-ct.parentExitCh:
		case <-ct.done:
		case <-ctx.Done():
		}
		ct.Close() //nolint:errcheck
	}
	return n
}
