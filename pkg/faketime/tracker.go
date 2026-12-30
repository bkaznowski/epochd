//go:build linux && (amd64 || arm64)

package faketime

import (
	"errors"
	"fmt"
	"os/exec"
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
	wg           sync.WaitGroup
	loopErr      error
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
	select {
	case <-c.parentExitCh:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.parentExitWS, nil
	case <-c.done:
		return unix.WaitStatus(0), fmt.Errorf("faketime: ChildTracker.Wait: tracker closed before pid %d was observed to exit", c.parentPID)
	}
}

// How often, and how long apart, a change is tried again on a process in the middle of an
// exec. Hooking it again normally takes a few milliseconds.
const (
	execRetries   = 10
	execRetryWait = 20 * time.Millisecond
)

// applyEach calls fn on all the handles at once and returns what each call did.
//
// A process that a tracker follows can be caught between its exec and the tracker's watch
// loop hooking it again. The hooks are verified before every write, so the write is
// refused rather than landing in the new program's memory. Where rehooked says that a loop
// will put the hooks back, the write is tried again for a while. For a process that nobody
// tracks, hooks lost to an exec are gone for good.
func applyEach(handles []*Handle, fn func(*Handle) error, rehooked func(i int) bool) []error {
	errs := make([]error, len(handles))
	var wg sync.WaitGroup
	for i, h := range handles {
		wg.Go(func() {
			errs[i] = fn(h)
			for try := 0; try < execRetries && rehooked(i) && errors.Is(errs[i], inject.ErrHooksLost); try++ {
				time.Sleep(execRetryWait)
				errs[i] = fn(h)
			}
		})
	}
	wg.Wait()
	return errs
}

// catchUp puts a process on clock k that is still in the middle of an exec, so that a
// change could not be written to it. Whichever comes second does the work: this, if the
// process is hooked by now, or else handleExec, which looks at the clock again before it
// lets the process run.
func (h *Handle) catchUp(k clock) error {
	h.mu.Lock()
	h.clock = k
	h.mu.Unlock()
	return h.bring(k.effectiveTime(), k.frozen)
}

// applyAll calls fn on the parent handle and all currently tracked children
// concurrently. Children that have exited (ESRCH) are silently removed from
// the tracked set. ESRCH on the parent is also cleared — calling Reset or
// SetTime on an already-dead parent is not an error.
func (c *ChildTracker) applyAll(fn func(*Handle) error) error {
	c.mu.Lock()
	handles := make([]*Handle, 0, 1+len(c.children))
	handles = append(handles, c.Handle)
	childPIDs := make([]int, 0, len(c.children))
	stray := []bool{false} // parallel to handles
	for pid, h := range c.children {
		handles = append(handles, h)
		childPIDs = append(childPIDs, pid)
		stray = append(stray, c.strays[pid])
	}
	c.mu.Unlock()

	// A stray is not re-hooked by an event, so it is dropped below and picked up by
	// the next sweep.
	errs := applyEach(handles, fn, func(i int) bool { return !stray[i] })

	// Clear ESRCH on the parent and prune dead children.
	c.mu.Lock()
	if errors.Is(errs[0], unix.ESRCH) {
		errs[0] = nil
	}
	for i, pid := range childPIDs {
		switch {
		case errors.Is(errs[i+1], unix.ESRCH):
			delete(c.children, pid)
			delete(c.strays, pid)
			errs[i+1] = nil
		case errors.Is(errs[i+1], inject.ErrHooksLost) && c.strays[pid]:
			// A stray that exec'd. It was never ptrace-attached, so nothing
			// re-hooked it; forget it and let the next sweep inject it afresh.
			delete(c.children, pid)
			delete(c.strays, pid)
			errs[i+1] = nil
		}
	}
	c.mu.Unlock()

	return errors.Join(errs...)
}

// SetTime updates the parent and all tracked children to advancing mode at target.
func (c *ChildTracker) SetTime(target time.Time) error {
	return c.applyAll(func(h *Handle) error { return h.SetTime(target) })
}

// Freeze pins the parent and all tracked children at target.
func (c *ChildTracker) Freeze(target time.Time) error {
	return c.applyAll(func(h *Handle) error { return h.Freeze(target) })
}

// Advance shifts the parent's current fake time by d and applies the resulting
// target to all tracked children. Preserves the current mode of the parent.
func (c *ChildTracker) Advance(d time.Duration) error {
	c.Handle.mu.Lock()
	frozen := c.Handle.frozen
	target := c.Handle.effectiveTime().Add(d)
	c.Handle.mu.Unlock()
	if frozen {
		return c.Freeze(target)
	}
	return c.SetTime(target)
}

// Reset restores the parent and all tracked children to real time.
func (c *ChildTracker) Reset() error {
	return c.applyAll(func(h *Handle) error { return h.Reset() })
}

// Err returns the first error encountered by the background watch loop, if any.
func (c *ChildTracker) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loopErr
}

// Close stops the fork watcher, resets all tracked children to the real clock,
// and detaches ptrace from the parent and all children. The parent process
// continues running after Close returns.
func (c *ChildTracker) Close() error {
	close(c.done)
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
// Requires CAP_SYS_PTRACE and ptrace_scope <= 1.
//
// Deprecated: use a Session with WithTracking, and Session.Attach. It will be removed before v1.0.0.
func AttachWithTracking(pid int, target time.Time) (*ChildTracker, error) {
	return attachTracked("AttachWithTracking", pid, target, false, false)
}

// AttachFrozenWithTracking attaches to an already-running process with the
// clock frozen at target and returns a ChildTracker for its descendants. Use
// the returned ChildTracker's Wait method to learn when pid exits — see
// ChildTracker.Wait's doc comment for why.
// Requires CAP_SYS_PTRACE and ptrace_scope <= 1.
//
// Deprecated: use a Session with WithTracking, and call Session.Freeze before
// Session.Attach. It will be removed before v1.0.0.
func AttachFrozenWithTracking(pid int, target time.Time) (*ChildTracker, error) {
	return attachTracked("AttachFrozenWithTracking", pid, target, true, false)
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
	return startTracked("StartWithTracking", cmd, target, false, false)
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
	return startTracked("StartFrozenWithTracking", cmd, target, true, false)
}

// attachTracked is AttachWithTracking and its variants; name is the one to blame in errors.
func attachTracked(name string, pid int, target time.Time, frozen, mainThreadOnly bool) (*ChildTracker, error) {
	if err := checkNotPreloaded(pid); err != nil {
		return nil, err
	}
	var ih *inject.Handle
	var tr *procmem.Tracer
	var threads []int
	var err error
	switch {
	case !mainThreadOnly:
		ih, tr, threads, err = inject.AttachFollowingAll(pid, target, frozen)
	case frozen:
		ih, tr, err = inject.InjectFrozenKeepTracer(pid, target)
	default:
		ih, tr, err = inject.InjectAtTimeKeepTracer(pid, target)
	}
	if err != nil {
		return nil, fmt.Errorf("faketime: %s pid %d: %w", name, pid, explainPtrace(err))
	}
	return newChildTracker(newHandle(ih, target, frozen), tr, pid, threads, false), nil
}

// startTracked is StartWithTracking and its variants; name is the one to blame in errors.
func startTracked(name string, cmd *exec.Cmd, target time.Time, frozen, mainThreadOnly bool) (*ChildTracker, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Ptrace = true
	scrubPreloadEnv(cmd)
	var ih *inject.Handle
	var tr *procmem.Tracer
	var err error
	switch {
	case !mainThreadOnly:
		ih, tr, err = inject.StartFollowingAll(cmd, target, frozen)
	case frozen:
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
	return newChildTracker(newHandle(ih, target, frozen), tr, cmd.Process.Pid, nil, cmd.SysProcAttr.Pdeathsig != 0), nil
}

func newHandle(ih *inject.Handle, target time.Time, frozen bool) *Handle {
	if frozen {
		return newFrozenHandle(ih, target)
	}
	return newAdvancingHandle(ih, target)
}

// newChildTracker starts a tracker for parentPID. forkedOnTracer says the parent was
// forked on the tracer's own thread and asked for a death signal (Pdeathsig): the
// thread must then outlive the tracker, see cleanup.
func newChildTracker(h *Handle, tr *procmem.Tracer, parentPID int, threads []int, forkedOnTracer bool) *ChildTracker {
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

	var nextSweep time.Time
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
			c.sweepStrays()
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

		if !found {
			// Nothing pending: sleep until something stops (or the
			// next stray sweep is due) instead of polling on a timer.
			c.idle(wake, reliable, nextSweep)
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
	if ws.Exited() || ws.Signaled() {
		c.mu.Lock()
		if !c.strays[tid] {
			delete(c.children, tid)
		}
		delete(c.threads, tid)
		delete(c.pendingStop, tid)
		if tid == c.parentPID {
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
	if !ws.Stopped() {
		return
	}

	event := (int(ws) >> 16) & 0xFF
	sig := ws.StopSignal()

	// Everything new starts with a stop of its own: SIGSTOP, or PTRACE_EVENT_STOP if its
	// parent was attached to rather than started. A signal can arrive before it.
	if sig == syscall.SIGSTOP || event == unix.PTRACE_EVENT_STOP {
		if c.firstStop(tid) {
			c.tracer.ContPID(tid, 0) //nolint:errcheck
			return
		}
	}

	if sig != syscall.SIGTRAP {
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

// firstStop reports whether a stop of tid is the one it began life with, and if tid has
// not been announced yet, enters it in the books.
func (c *ChildTracker) firstStop(tid int) bool {
	c.mu.Lock()
	pending := c.pendingStop[tid]
	delete(c.pendingStop, tid)
	_, thread := c.threads[tid]
	_, child := c.children[tid]
	known := tid == c.parentPID || thread || (child && !c.strays[tid])
	c.mu.Unlock()
	if pending || known {
		return pending
	}
	c.add(tid, parentOf(tid))
	c.mu.Lock()
	c.early[tid] = true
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
	parentH := c.Handle
	if parent != c.parentPID {
		c.mu.Lock()
		if h, ok := c.children[parent]; ok {
			parentH = h
		}
		c.mu.Unlock()
	}
	parentH.mu.Lock()
	childIH := inject.ChildHandle(parentH.h, tid)
	target := parentH.effectiveTime()
	if parentH.frozen {
		target = parentH.frozenAt
	}
	childH := newHandle(childIH, target, parentH.frozen)
	parentH.mu.Unlock()

	c.mu.Lock()
	c.children[tid] = childH
	delete(c.strays, tid) // attached from birth after all
	c.mu.Unlock()
}

// testDuringRehook, if a test set it, runs while a process is stopped in exec: before the
// tracker reads the time to give it, and again once it is hooked but not yet recorded.
var testDuringRehook atomic.Pointer[func(pid int, hooked bool)]

// handleExec re-injects fake time into pid after it called exec(). pid must be
// stopped at a PTRACE_EVENT_EXEC ptrace-stop. Handles both self-exec
// (pid == c.parentPID, e.g. PEX bootstrap) and fork+exec (pid is a child).
func (c *ChildTracker) handleExec(pid int) {
	h := c.Handle
	if pid != c.parentPID {
		c.mu.Lock()
		child, ok := c.children[pid]
		c.mu.Unlock()
		if !ok {
			// Unknown PID — not tracked; just resume.
			c.tracer.ContPID(pid, 0) //nolint:errcheck
			return
		}
		h = child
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
		h.h = newIH
		if h.clock != k {
			// The clock changed since it was read above (see catchUp).
			if h.frozen {
				err = newIH.Freeze(h.frozenAt)
			} else {
				err = newIH.SetTime(h.effectiveTime())
			}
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
			c.mu.Lock()
			if c.loopErr == nil {
				c.loopErr = fmt.Errorf("faketime: re-inject after exec pid %d: %w", pid, err)
			}
			c.mu.Unlock()
		}
	}
	c.tracer.ContPID(pid, 0) //nolint:errcheck
}

func (c *ChildTracker) cleanup() {
	// Reset all child handles to the real clock (best effort).
	for _, h := range c.Children() {
		h.Reset() //nolint:errcheck
	}

	// Detach from children and threads, then the parent.
	c.mu.Lock()
	childPIDs := make([]int, 0, len(c.children)+len(c.threads))
	for tid := range c.threads {
		childPIDs = append(childPIDs, tid)
	}
	for pid := range c.children {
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
