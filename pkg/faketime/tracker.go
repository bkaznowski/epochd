//go:build linux && (amd64 || arm64)

package faketime

import (
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/procmem"
	"golang.org/x/sys/unix"
)

// ChildTracker watches a process for fork and vfork events and automatically
// injects fake time into each child process as it is created. Because fork
// copies the parent's address space, the child inherits the trampoline page and
// vDSO patch; no new injection is needed — only a Handle pointing to the
// child's copy of the state struct is created.
//
// Obtain a ChildTracker via StartWithTracking, StartFrozenWithTracking,
// AttachWithTracking, or AttachFrozenWithTracking.
//
// Deprecated: use a Session with WithTracking. It will be removed before v1.0.0.
type ChildTracker struct {
	// Handle is the parent process's fake-time handle.
	Handle *Handle

	mu           sync.Mutex
	tracer       *procmem.Tracer
	parentPID    int
	parentGone   bool            // set once the parent's exit has been observed
	parentExitWS unix.WaitStatus // valid once parentExitCh is closed
	parentExitCh chan struct{}   // closed once the parent's exit has been observed; see Wait
	children     map[int]*Handle // childPID → Handle
	threads      map[int]int     // attached threads other than main ones → the process each is in
	pendingStop  map[int]bool    // children and threads waiting for their initial ptrace stop
	early        map[int]bool    // those whose initial stop came before the event announcing them
	strays       map[int]bool    // children (also in children) found by sweepStrays, not ptrace-attached
	started      bool            // a Session started the parent, and did not attach to it
	holdThread   bool            // keep the tracer's OS thread until the parent exits; see cleanup
	done         chan struct{}
	closing      sync.Once // closes done
	wg           sync.WaitGroup
	loopErr      error

	mainThreadOnly bool // only the main thread of each process is attached to

	attached    bool          // and not started, so that there can be children from before
	swept       chan struct{} // closed after the first sweep
	log         atomic.Pointer[slog.Logger]
	strayFails  map[int]int  // how often each child could not be hooked; only the watch loop uses this and the next
	strayLogged map[int]bool // those that the log names

	// Guarded by the session's mu.
	pidReused bool // the parent has exited, and the session has started another program with its pid
	waitTaken bool // Stop took over waiting after Close detached the parent, guarded by Session.mu
	pruned    bool // Prune has counted the parent
}

// IsFrozen reports whether the tracker is currently in frozen mode.
// It delegates to the parent handle, which is the source of truth for the
// current injection mode shared across the tracked process tree.
func (c *ChildTracker) IsFrozen() bool { return c.Handle.IsFrozen() }

// PIDs returns the process IDs of the parent and all currently tracked
// children. The parent PID is always first.
func (c *ChildTracker) PIDs() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	pids := make([]int, 0, 1+len(c.children))
	pids = append(pids, c.parentPID)
	for pid := range c.children {
		pids = append(pids, pid)
	}
	return pids
}

// Children returns Handles for all child processes currently tracked.
func (c *ChildTracker) Children() []*Handle {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*Handle, 0, len(c.children))
	for _, h := range c.children {
		out = append(out, h)
	}
	return out
}

// Wait blocks until the tracked parent process exits and returns its final
// wait status, or returns an error if the tracker is closed first without
// having observed an exit.
//
// Callers must use this — not cmd.Wait() — to learn when a process started
// with tracking enabled has exited. ChildTracker's own background loop
// already reaps the parent's exit via wait4 as part of tracking fork/vfork/
// exec events; a second, external wait4/waitid call for the same pid (e.g.
// from cmd.Wait(), one goroutine per process is a common pattern in
// multi-service integration tests) races it for the same one-time kernel
// notification. Depending on which call the kernel happens to deliver it to,
// either cmd.Wait() blocks forever (having missed the exit, since the
// tracker's loop already reaped it) or the tracker's own bookkeeping misses
// it — and in between, the two calls can also race for other wait-reportable
// transitions on that pid (e.g. a stop from an unrelated signal delivery),
// which can make cmd.Wait() return an incorrect result for what was never
// actually process termination.
func (c *ChildTracker) Wait() (unix.WaitStatus, error) {
	if !c.waitParent() {
		return unix.WaitStatus(0), fmt.Errorf("faketime: ChildTracker.Wait: tracker closed before pid %d was observed to exit", c.parentPID)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.parentExitWS, nil
}

// waitParent waits for the parent to exit, or for the tracker to be closed, and reports
// whether the parent has exited.
func (c *ChildTracker) waitParent() bool {
	select {
	case <-c.parentExitCh:
		return true
	case <-c.done:
	}
	// Both can be true, and select then chooses at random.
	select {
	case <-c.parentExitCh:
		return true
	default:
		return false
	}
}

// parentDead reports whether the parent has exited, observed or not.
func (c *ChildTracker) parentDead() bool {
	c.mu.Lock()
	gone := c.parentGone
	c.mu.Unlock()
	return gone || !c.Handle.IsAlive()
}

// hasLiveChildren reports whether the tracker follows a child that is still running.
func (c *ChildTracker) hasLiveChildren() bool {
	select {
	case <-c.done:
		return false // closed: it follows nothing
	default:
	}
	return slices.ContainsFunc(c.Children(), (*Handle).IsAlive)
}

// handleOfLocked returns the handle of a process the tracker follows, or nil. The caller
// holds c.mu. Once the parent has exited, its pid can be that of a child.
func (c *ChildTracker) handleOfLocked(pid int) *Handle {
	if pid == c.parentPID && !c.parentGone {
		return c.Handle
	}
	return c.children[pid]
}

func (c *ChildTracker) handleOf(pid int) *Handle {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.handleOfLocked(pid)
}

// SetTime updates the parent and all tracked children to advancing mode at target.
func (c *ChildTracker) SetTime(target time.Time) error {
	_, err := c.applyToTree(clockAt(target, false))
	return err
}

// Freeze pins the parent and all tracked children at target.
func (c *ChildTracker) Freeze(target time.Time) error {
	_, err := c.applyToTree(clockAt(target, true))
	return err
}

// Advance shifts the parent's current fake time by d and applies the resulting
// target to all tracked children. Preserves the current mode of the parent.
func (c *ChildTracker) Advance(d time.Duration) error {
	_, err := c.changeTree(func(k clock) clock { return k.shifted(d) })
	return err
}

// Reset restores the parent and all tracked children to real time.
func (c *ChildTracker) Reset() error {
	_, err := c.applyToTree(clock{})
	return err
}

// Err returns the first error encountered by the background watch loop, if any.
func (c *ChildTracker) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loopErr
}

// Close stops the fork watcher, resets all tracked children to the real clock,
// and detaches ptrace from the parent and all children. The parent process
// continues running after Close returns. Closing a tracker again does nothing more.
func (c *ChildTracker) Close() error {
	c.closing.Do(func() { close(c.done) })
	c.wg.Wait()
	c.mu.Lock()
	err := c.loopErr
	c.mu.Unlock()
	return err
}

// AttachWithTracking attaches to an already-running process with advancing fake
// time and returns a ChildTracker that automatically injects fake time into any
// processes the target spawns via fork or vfork. Use the returned
// ChildTracker's Wait method to learn when pid exits — see ChildTracker.Wait's
// doc comment for why any other wait-family call for pid should be avoided.
// Requires CAP_SYS_PTRACE (or root), or, for a process of the same user, a
// kernel.yama.ptrace_scope of 0 (or no Yama).
//
// Deprecated: use a Session with WithTracking, and Session.Attach. It will be removed before v1.0.0.
func AttachWithTracking(pid int, target time.Time) (*ChildTracker, error) {
	return attachTracked("AttachWithTracking", pid, clockAt(target, false), false)
}

// AttachFrozenWithTracking attaches to an already-running process with the
// clock frozen at target and returns a ChildTracker for its descendants. Use
// the returned ChildTracker's Wait method to learn when pid exits — see
// ChildTracker.Wait's doc comment for why.
// Requires CAP_SYS_PTRACE (or root), or, for a process of the same user, a
// kernel.yama.ptrace_scope of 0 (or no Yama).
//
// Deprecated: use a Session with WithTracking, and call Session.Freeze before
// Session.Attach. It will be removed before v1.0.0.
func AttachFrozenWithTracking(pid int, target time.Time) (*ChildTracker, error) {
	return attachTracked("AttachFrozenWithTracking", pid, clockAt(target, true), false)
}

// StartWithTracking starts cmd with advancing fake time and returns a
// ChildTracker that automatically injects fake time into any processes spawned
// via fork or vfork. No elevated permissions required. The caller must not
// call cmd.Start() before calling StartWithTracking; see Start's doc comment
// for why. Likewise, do not call cmd.Wait() to learn when the process exits
// — use the returned ChildTracker's Wait method instead; see its doc comment
// for why.
//
// Deprecated: use a Session with WithTracking, and Session.Start. It will be removed before v1.0.0.
func StartWithTracking(cmd *exec.Cmd, target time.Time) (*ChildTracker, error) {
	return startTracked("StartWithTracking", cmd, clockAt(target, false), false)
}

// StartFrozenWithTracking starts cmd with the clock frozen at target and
// returns a ChildTracker that automatically injects fake time into any
// processes spawned via fork or vfork. The caller must not call cmd.Start()
// before calling StartFrozenWithTracking; see Start's doc comment for why.
// Likewise, do not call cmd.Wait() to learn when the process exits — use the
// returned ChildTracker's Wait method instead; see its doc comment for why.
//
// Deprecated: use a Session with WithTracking, and call Session.Freeze before
// Session.Start. It will be removed before v1.0.0.
func StartFrozenWithTracking(cmd *exec.Cmd, target time.Time) (*ChildTracker, error) {
	return startTracked("StartFrozenWithTracking", cmd, clockAt(target, true), false)
}

// attachTracked is AttachWithTracking and its variants; name is the one to blame in errors.
func attachTracked(name string, pid int, k clock, mainThreadOnly bool) (*ChildTracker, error) {
	if err := checkNotPreloaded(pid); err != nil {
		return nil, err
	}
	var ih *inject.Handle
	var tr *procmem.Tracer
	var threads []int
	var err error
	switch target := k.effectiveTime(); {
	case !mainThreadOnly:
		ih, tr, threads, err = inject.AttachFollowingAll(pid, target, k.frozen)
	case k.frozen:
		ih, tr, err = inject.InjectFrozenKeepTracer(pid, target)
	default:
		ih, tr, err = inject.InjectAtTimeKeepTracer(pid, target)
	}
	if err != nil {
		return nil, fmt.Errorf("faketime: %s pid %d: %w", name, pid, explainPtrace(err))
	}
	ct := newChildTracker(newHandle(ih, k), tr, pid, threads, true, false, mainThreadOnly)
	select {
	case <-ct.swept: // the children it has already are on the clock too
	case <-time.After(sweepTimeout):
	}
	return ct, nil
}

// sweepTimeout is how long Attach waits for the children that are there. One that cannot be
// stopped, because it waits for its vfork child, would hold it up for much longer. The
// tracker goes on with them in the background.
var sweepTimeout = 2 * time.Second

// startTracked is StartWithTracking and its variants; name is the one to blame in errors.
func startTracked(name string, cmd *exec.Cmd, k clock, mainThreadOnly bool) (*ChildTracker, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Ptrace = true
	scrubPreloadEnv(cmd)
	var ih *inject.Handle
	var tr *procmem.Tracer
	var err error
	switch target := k.effectiveTime(); {
	case !mainThreadOnly:
		ih, tr, err = inject.StartFollowingAll(cmd, target, k.frozen)
	case k.frozen:
		ih, tr, err = inject.InjectFrozenFollowChildKeepTracer(cmd, target)
	default:
		ih, tr, err = inject.InjectAtTimeFollowChildKeepTracer(cmd, target)
	}
	if err != nil {
		if cmd.Process != nil {
			cmd.Process.Kill() //nolint:errcheck
			cmd.Wait()         //nolint:errcheck
		}
		return nil, fmt.Errorf("faketime: %s: %w", name, explainPtrace(err))
	}
	return newChildTracker(newHandle(ih, k), tr, cmd.Process.Pid, nil, false, cmd.SysProcAttr.Pdeathsig != 0, mainThreadOnly), nil
}

// newChildTracker starts a tracker for parentPID. attached says that the parent was running
// already, so it can have children. forkedOnTracer says the parent was
// forked on the tracer's own thread and asked for a death signal (Pdeathsig): the
// thread must then outlive the tracker, see cleanup.
func newChildTracker(h *Handle, tr *procmem.Tracer, parentPID int, threads []int, attached, forkedOnTracer, mainThreadOnly bool) *ChildTracker {
	ct := &ChildTracker{
		Handle:       h,
		tracer:       tr,
		holdThread:   forkedOnTracer,
		parentPID:    parentPID,
		parentExitCh: make(chan struct{}),
		children:     make(map[int]*Handle),
		threads:      make(map[int]int),
		pendingStop:  make(map[int]bool),
		early:        make(map[int]bool),
		strays:       make(map[int]bool),
		done:         make(chan struct{}),

		attached:       attached,
		mainThreadOnly: mainThreadOnly,

		swept:       make(chan struct{}),
		strayFails:  make(map[int]int),
		strayLogged: make(map[int]bool),
	}
	for _, tid := range threads {
		ct.threads[tid] = parentPID
	}
	ct.wg.Add(1)
	go ct.watchLoop()
	return ct
}

// trackedPIDs returns a snapshot of every pid this tracker is currently
// responsible for observing: the parent (unless its exit has already been
// observed) plus every child discovered so far.
func (c *ChildTracker) trackedPIDs() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	pids := make([]int, 0, 1+len(c.children))
	if !c.parentGone {
		pids = append(pids, c.parentPID)
	}
	for pid := range c.children {
		pids = append(pids, pid)
	}
	return pids
}

func (c *ChildTracker) watchLoop() {
	defer c.wg.Done()
	defer c.cleanup()

	// Ring when SIGCHLD says a tracee stopped (see sigchld.go). Subscribed before the
	// first poll so that nothing that happens from here on is missed.
	wake, unsubscribe, reliable := hub.subscribe()
	defer unsubscribe()

	firstSweep := sync.OnceFunc(func() { close(c.swept) })
	defer firstSweep()

	var nextSweep time.Time // zero before the first
	for {
		select {
		case <-c.done:
			return
		default:
		}

		// Children that forked from a thread the tracer is not attached to
		// produce no event; find them here (see sweepStrays).
		if !time.Now().Before(nextSweep) {
			began := time.Now()
			c.sweepStrays(c.attached && nextSweep.IsZero())
			firstSweep()
			wait := 10 * time.Since(began)
			if wait < strayScanInterval {
				wait = strayScanInterval
			}
			nextSweep = time.Now().Add(wait)
		}

		pids := c.trackedPIDs()
		if len(pids) == 0 {
			// Parent and every discovered child have exited — nothing left
			// to observe.
			return
		}

		// One wait covers everything this tracker follows, however many threads that is.
		// It cannot take another tracker's events: WNOTHREAD limits it to what the
		// calling thread started or attached to, and each tracker does both on a thread
		// of its own, which had started nothing before.
		found := c.drain()
		next := nextSweep
		if c.tracer.HasPaused() {
			c.tracer.ContinuePaused()
			if soon := time.Now().Add(procmem.PauseInterval); soon.Before(next) {
				next = soon
			}
		}

		if !found {
			// Nothing pending: sleep until something stops (or the
			// next stray sweep is due) instead of polling on a timer.
			c.idle(wake, reliable, next)
		}
	}
}

// drain handles the events that are waiting, and reports whether there were any. It stops
// after a while even if there are more, so that a very busy program cannot keep the loop
// from sweeping or from being closed.
func (c *ChildTracker) drain() (found bool) {
	for range 256 {
		tid, ws, err := c.tracer.WaitAnyNonBlocking()
		if err != nil {
			// ECHILD: nothing is attached any more. Strays may still be tracked.
			if !errors.Is(err, syscall.ECHILD) && !errors.Is(err, syscall.EINTR) {
				c.mu.Lock()
				c.loopErr = err
				c.mu.Unlock()
			}
			return found
		}
		if tid == 0 {
			return found
		}
		found = true
		c.handleEvent(tid, ws)
	}
	return found
}

func (c *ChildTracker) handleEvent(tid int, ws unix.WaitStatus) {
	event := (int(ws) >> 16) & 0xFF
	sig := ws.StopSignal()

	// Everything new starts with a stop of its own: SIGSTOP, or PTRACE_EVENT_STOP if its
	// parent was attached to rather than started. A signal can arrive before it. If the
	// program is being paused at that moment, PTRACE_EVENT_STOP comes with that signal.
	if ws.Stopped() && (sig == syscall.SIGSTOP || event == unix.PTRACE_EVENT_STOP) {
		birth := event != 0 || c.tracer.IsBirthStop(tid)
		if c.firstStop(tid, birth) && birth && (event == 0 || sig == syscall.SIGTRAP) {
			c.tracer.ContPID(tid, 0) //nolint:errcheck
			return
		}
	}
	leave := c.tracer.JobControl(tid, ws)

	if ws.Exited() || ws.Signaled() {
		c.mu.Lock()
		if !c.strays[tid] {
			delete(c.children, tid)
		}
		delete(c.threads, tid)
		delete(c.pendingStop, tid)
		if tid == c.parentPID && !c.parentGone {
			// Parent exited — no more fork events to expect.
			//
			// Not an error: the process finishing is how a tracked process normally
			// ends, and Wait reports it. Err is for the loop itself failing (a
			// re-injection after exec, a wait that went wrong). Recording it here made
			// every Session.Close after a normal exit return an error.
			c.parentGone = true
			c.parentExitWS = ws
			close(c.parentExitCh)
		}
		c.mu.Unlock()
		return
	}
	if leave {
		return
	}

	if sig != syscall.SIGTRAP || event == 0 {
		c.tracer.ContPID(tid, int(sig)) //nolint:errcheck // a real signal: pass it on
		return
	}
	switch event {
	case unix.PTRACE_EVENT_FORK, unix.PTRACE_EVENT_VFORK, unix.PTRACE_EVENT_CLONE:
		if msg, err := c.tracer.GetEventMsgPID(tid); err == nil {
			c.announced(int(msg), tid) //nolint:gosec // a pid fits in int
		}
	case unix.PTRACE_EVENT_EXEC:
		// Whichever thread called exec, the process is left with one, whose id is the pid.
		c.mu.Lock()
		for t, pid := range c.threads {
			if pid == tid {
				delete(c.threads, t)
				delete(c.pendingStop, t)
			}
		}
		c.mu.Unlock()
		c.handleExec(tid)
		return
	}
	c.tracer.ContPID(tid, 0) //nolint:errcheck
}

// firstStop reports whether a stop of tid is its first, and if tid has not been announced
// yet, enters it in the books. birth is false for one that it did not begin life with: that
// one can still come.
func (c *ChildTracker) firstStop(tid int, birth bool) bool {
	c.mu.Lock()
	pending := c.pendingStop[tid]
	if birth {
		delete(c.pendingStop, tid)
	}
	_, thread := c.threads[tid]
	known := thread || (c.handleOfLocked(tid) != nil && !c.strays[tid])
	c.mu.Unlock()
	if pending || known {
		return pending
	}
	c.add(tid, parentOf(tid))
	c.mu.Lock()
	c.early[tid] = true
	if !birth {
		c.pendingStop[tid] = true
	}
	c.mu.Unlock()
	return true
}

// announced deals with thread by having started tid, a thread or a process.
func (c *ChildTracker) announced(tid, by int) {
	c.mu.Lock()
	early := c.early[tid]
	delete(c.early, tid)
	parent, ok := c.threads[by]
	if !ok {
		parent = by
	}
	if !early {
		c.pendingStop[tid] = true
	}
	c.mu.Unlock()
	if !early {
		c.add(tid, parent)
	}
}

// add enters the new thread or process tid, started by the process parent, in the books.
func (c *ChildTracker) add(tid, parent int) {
	if pid := procmem.ThreadGroup(tid); pid != tid {
		c.mu.Lock()
		c.threads[tid] = pid
		c.mu.Unlock()
		return
	}

	// The child inherits the trampoline via fork, so it only needs a Handle. That is
	// based on the Handle of the process that forked, not on the top-level parent's: a
	// fork copies the forking process's current address space, and once anything in the
	// chain has exec'd the trampoline is at a new address, which handleExec recorded on
	// that process's own Handle.
	//
	// The clock is read, and the child entered in the books, in one step: see apply.go.
	c.mu.Lock()
	parentH := c.handleOfLocked(parent)
	if parentH == nil {
		parentH = c.Handle
	}
	parentH.mu.Lock()
	childH := newHandle(inject.ChildHandle(parentH.h, tid), parentH.clock)
	childH.rehookErr = parentH.rehookErr
	parentH.mu.Unlock()
	c.children[tid] = childH
	delete(c.strays, tid) // attached from birth after all
	c.mu.Unlock()

	// It was born with the clock its parent had then, which may have changed since. It
	// does not run before this returns: it has not been resumed from its first stop.
	err := childH.sync()
	if errors.Is(err, inject.ErrHooksLost) {
		// Not where its parent's are. If the process that forked it was killed since, the
		// kernel names another as the parent.
		var ih *inject.Handle
		if ih, err = inject.Adopt(tid); err == nil {
			childH.mu.Lock()
			childH.h = ih
			err = childH.writeLocked(childH.clock)
			childH.mu.Unlock()
		}
	}
	if err != nil && !errors.Is(err, inject.ErrNotInjected) && childH.IsAlive() {
		c.fail(fmt.Errorf("faketime: set the clock of new process %d: %w", tid, err))
	}
}

// fail records the first error of the watch loop.
func (c *ChildTracker) fail(err error) {
	c.mu.Lock()
	if c.loopErr == nil {
		c.loopErr = err
	}
	c.mu.Unlock()
}

// testDuringRehook, if a test set it, runs while a process is stopped in exec: before the
// tracker reads the time to give it, and again once it is hooked but not yet recorded.
var testDuringRehook atomic.Pointer[func(pid int, hooked bool)]

// handleExec re-injects fake time into pid after it called exec(). pid must be
// stopped at a PTRACE_EVENT_EXEC ptrace-stop. Handles both self-exec
// (pid == c.parentPID, e.g. PEX bootstrap) and fork+exec (pid is a child).
func (c *ChildTracker) handleExec(pid int) {
	h := c.handleOf(pid)
	if h == nil {
		// Unknown PID — not tracked; just resume.
		c.tracer.ContPID(pid, 0) //nolint:errcheck
		return
	}
	if f := testDuringRehook.Load(); f != nil {
		(*f)(pid, false)
	}
	h.mu.Lock()
	k := h.clock
	h.mu.Unlock()

	// Re-inject into the fresh address space. The Tracer temporarily switches
	// its primary tracee to pid and restores it to c.parentPID on return.
	reinject := inject.ReInjectAtTimeAfterExec
	if k.frozen {
		reinject = inject.ReInjectFrozenAfterExec
	}
	newIH, err := reinject(c.tracer, c.parentPID, pid, k.effectiveTime())
	if f := testDuringRehook.Load(); f != nil {
		(*f)(pid, true)
	}
	if err == nil {
		// Swap the inject.Handle so future SetTime/Freeze calls write to the new
		// trampoline page in the exec'd address space.
		h.mu.Lock()
		h.h, h.rehookErr = newIH, nil
		if h.clock != k { // it changed since it was read above
			err = h.writeLocked(h.clock)
		}
		h.mu.Unlock()
	}
	if err != nil {
		// A process that was killed meanwhile is not a failure. If its exit was reported
		// to the injection, no wait of ours will see it.
		deaths := c.tracer.TakeDeaths()
		for _, d := range deaths {
			c.handleEvent(d.PID, d.Status)
		}
		if len(deaths) > 0 {
			return
		}
		// Were it alive it would still be stopped, and answer.
		if _, gone := c.tracer.GetEventMsgPID(pid); gone == nil {
			h.mu.Lock()
			h.rehookErr = err
			h.mu.Unlock()
			c.fail(fmt.Errorf("faketime: re-inject after exec pid %d: %w", pid, err))
		}
	}
	c.tracer.ContPID(pid, 0) //nolint:errcheck
}

func (c *ChildTracker) cleanup() {
	// From here on nothing follows the children, so take them out of the books first: a
	// change of the clock, now or later, must not put them back on fake time.
	c.mu.Lock()
	children := c.children
	c.children = make(map[int]*Handle)
	c.mu.Unlock()

	// Reset all child handles to the real clock (best effort).
	for _, h := range children {
		h.Reset() //nolint:errcheck
	}

	// Detach from children and threads, then the parent.
	c.mu.Lock()
	childPIDs := make([]int, 0, len(children)+len(c.threads))
	for tid := range c.threads {
		childPIDs = append(childPIDs, tid)
	}
	for pid := range children {
		if !c.strays[pid] { // strays were never attached
			childPIDs = append(childPIDs, pid)
		}
	}
	parentGone := c.parentGone
	c.mu.Unlock()

	c.tracer.DetachAll(childPIDs) //nolint:errcheck
	if parentGone {
		c.tracer.DetachUnannounced() //nolint:errcheck
	} else {
		c.tracer.InterruptDetach() //nolint:errcheck
	}
	// Nothing is attached any more; release the tracer's goroutine and the OS
	// thread it pins, which otherwise live for the rest of the process. The parent
	// was forked on that thread: if it asked for a death signal, the kernel sends it
	// when the thread exits, which would turn closing the session into killing the
	// process. So that thread is kept until the parent has gone.
	if c.holdThread {
		c.tracer.CloseWhenGone(c.parentPID)
		return
	}
	c.tracer.Close()
}
