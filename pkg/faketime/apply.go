//go:build linux && (amd64 || arm64)

package faketime

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/preload"
	"golang.org/x/sys/unix"
)

// How a change of the clock reaches the processes.
//
// A fork copies the clock of the process that forked, and the tracker hears of the child
// some time later. So a change can reach the parent but not a child that nobody knows of
// yet. To leave no gap, a change is recorded first and written second:
//
//   - A change records the new clock on the handles of the whole tree in one step, under
//     ChildTracker.mu, and only then writes it to each process.
//   - A child is entered in the books, with the clock its parent's handle has, under the
//     same lock (see add). So either it is there for the change, or it gets the new clock.
//     It is written to the child before the child runs.
//   - Whoever writes, writes what the handle says at that moment, and holds the handle's
//     lock meanwhile. So it does not matter who comes last.
//
// A process in the middle of an exec cannot be written to. It is stopped until handleExec
// has hooked it again, which gives it the clock that its handle has by then.
//
// Nor can a process whose main thread has ended be written to by its pid, though its other
// threads run on. A C program can end it on purpose, and the kernel ends it at the start of
// an exec that another thread calls. The write then goes through one of the other threads.

// record notes the clock that h is to be put on; sync writes it.
func (h *Handle) record(k clock) {
	h.mu.Lock()
	h.clock = k
	h.mu.Unlock()
}

// sync writes the recorded clock to the process.
func (h *Handle) sync() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.writeLocked(h.clock)
}

// writeLocked writes k to the process. The caller holds h.mu. An error that wraps ESRCH
// means that no thread of the process is left.
func (h *Handle) writeLocked(k clock) error {
	if h.pre != nil {
		if k.frozen {
			return h.pre.Freeze(k.effectiveTime())
		}
		return h.pre.SetTime(k.effectiveTime())
	}
	err := writeTo(h.h, k)
	// The thread found here can end before it is used. When the kernel ends them all, for an
	// exec, that happens again and again, but only once for each.
	for range maxThreads {
		if !errors.Is(err, unix.ESRCH) {
			return err
		}
		tid := liveThread(h.h.PID)
		if tid == 0 {
			return err
		}
		err = writeTo(inject.ChildHandle(h.h, tid), k) // the threads share their memory
	}
	return err
}

func writeTo(ih *inject.Handle, k clock) error {
	if k.frozen {
		return ih.Freeze(k.effectiveTime())
	}
	return ih.SetTime(k.effectiveTime())
}

// set puts one process on clock k. If that fails, the handle keeps the clock it had.
func (h *Handle) set(k clock) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.setLocked(k)
}

func (h *Handle) setLocked(k clock) error {
	if err := h.writeLocked(k); err != nil {
		return err
	}
	h.clock = k
	return nil
}

// apply is set for a process of a session that no tracker follows. One that has exited is
// reported as gone, and not as an error. That is decided by looking at the process, not
// only at the error, because what a write to a dead process reports depends on whether it
// is a zombie waiting to be reaped, a recycled pid or already gone.
func (h *Handle) apply(k clock) (gone bool, err error) {
	switch err := h.set(k); {
	case err == nil:
		return false, nil
	case errors.Is(err, unix.ESRCH) || !h.IsAlive():
		return true, nil
	default:
		return false, h.blame(err)
	}
}

// blame adds the process to an error.
func (h *Handle) blame(err error) error {
	return &processError{MissedProcess{h.PID(), h.program(), err}}
}

// applyToTree puts the parent and every child the tracker follows on clock k, all at once.
// parentGone says that the parent has exited, which is not an error, nor is it for a child.
func (c *ChildTracker) applyToTree(k clock) (parentGone bool, err error) {
	return c.changeTree(func(clock) clock { return k })
}

// Compute and record a relative change in the same critical section. Otherwise
// concurrent advances can both read the same starting time.
func (c *ChildTracker) changeTree(next func(clock) clock) (parentGone bool, err error) {
	c.mu.Lock()
	c.Handle.mu.Lock()
	k := next(c.Handle.clock)
	c.Handle.clock = k
	c.Handle.mu.Unlock()
	parentGone = c.parentGone
	handles := make([]*Handle, 0, 1+len(c.children))
	if !parentGone { // its pid may be another process's by now
		handles = append(handles, c.Handle)
	}
	for _, h := range c.children {
		h.record(k)
		handles = append(handles, h)
	}
	c.mu.Unlock()

	errs := make([]error, len(handles))
	var wg sync.WaitGroup
	for i, h := range handles {
		wg.Go(func() { errs[i] = h.sync() })
	}
	wg.Wait()

	for i, h := range handles {
		if errs[i] == nil {
			continue
		}
		lost := errors.Is(errs[i], inject.ErrHooksLost)
		switch {
		case errors.Is(errs[i], unix.ESRCH) || !h.IsAlive():
			errs[i] = nil
			switch {
			case c.awaitsExit(h):
				// The tracker will be told if it has gone. Should it be in the middle of an
				// exec after all, it must stay in the books to be hooked again.
			case h == c.Handle:
				parentGone = true
			default:
				c.forgetChild(h)
			}
		case lost && c.forgetStray(h):
			// It has exec'd, and as it was never ptrace-attached, no event says so. The
			// next sweep finds it afresh.
			errs[i] = nil
		case lost && c.rehooks(h):
			errs[i] = nil // in the middle of an exec, see above
		default:
			errs[i] = h.blame(errs[i])
		}
	}
	return parentGone, errors.Join(errs...)
}

// awaitsExit reports whether h's process still has its pid, and the tracker will get an
// event when it exits: it is attached to all of its threads.
func (c *ChildTracker) awaitsExit(h *Handle) bool {
	select {
	case <-c.done:
		return false
	default:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	pid := h.PID()
	return !c.mainThreadOnly && c.handleOfLocked(pid) == h && !c.strays[pid] && unix.Kill(pid, 0) == nil
}

// rehooks reports whether the tracker hooks h's process again after an exec. It does not
// once it is closed, or if it has tried and failed.
func (c *ChildTracker) rehooks(h *Handle) bool {
	select {
	case <-c.done:
		return false
	default:
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rehookErr == nil
}

// applyLocked puts the session and everything in it on clock k: every process, those their
// trackers follow, and the session's shared preload clock. The session's clock changes
// whether or not every process was reached.
//
// A process that has gone is not an error: its handle is dropped and the update goes on
// without it. Every other error is joined and returned, naming the pid and the program.
// The caller holds opMu.
func (s *Session) applyLocked(k clock) error {
	// The session's own clock is committed even if some process cannot be reached. It has
	// to agree with the shared preload clock and with every process that is reached, or
	// the next Advance or Start would build on a time nothing is on. The error says who was
	// missed. It is committed in the same step as the preload clock is looked up, so that
	// one created meanwhile starts on the new time (see sharedPreload).
	s.mu.Lock()
	s.clock = k
	s.gen++
	pre := s.pre
	handles := slices.Clone(s.handles)
	trackers := slices.Clone(s.trackers)
	s.mu.Unlock()

	handles = individualUpdates(handles, trackers, pre, k)
	errs := make([]error, len(handles)+len(trackers)+1)
	gone := make([]*Handle, len(errs)) // nil for one that is still there
	var wg sync.WaitGroup
	reach := func(i int, h *Handle, apply func(clock) (bool, error)) {
		wg.Go(func() {
			dead, err := apply(k)
			if dead {
				gone[i] = h
			}
			errs[i] = err
		})
	}
	for i, h := range handles {
		reach(i, h, h.apply)
	}
	for i, ct := range trackers {
		reach(len(handles)+i, ct.Handle, ct.applyToTree)
	}
	// The preload clock belongs to the session, not to any one process: write it even when
	// every process that used it has gone, since descendants of those processes still
	// read it.
	if pre != nil {
		if err := newPreloadHandle(pre, 0, k).sync(); err != nil {
			errs[len(errs)-1] = fmt.Errorf("preload clock: %w", err)
		}
	}
	wg.Wait()

	s.dropGone(gone)
	if err := errors.Join(errs...); err != nil {
		return withMissed(fmt.Errorf("faketime: applyAll: %w", err))
	}
	return nil
}

// individualUpdates filters the snapshot to processes needing their own writes.
func individualUpdates(handles []*Handle, trackers []*ChildTracker, pre *preload.Handle, k clock) []*Handle {
	// Those of trackers are reached through the tracker, which may outlive its handle here.
	tracked := make(map[*Handle]bool, len(trackers))
	for _, ct := range trackers {
		tracked[ct.Handle] = true
	}
	return slices.DeleteFunc(handles, func(h *Handle) bool {
		// The session writes the active shared clock once. Handles from a
		// previous Close still need the usual dead-process check.
		if h.shared && h.pre == pre {
			h.record(k)
			return true
		}
		return tracked[h]
	})
}

func (s *Session) dropGone(gone []*Handle) {
	dropped := make(map[*Handle]bool)
	for _, h := range gone {
		if h != nil {
			dropped[h] = true
		}
	}
	if len(dropped) > 0 {
		s.mu.Lock()
		s.handles = slices.DeleteFunc(s.handles, func(h *Handle) bool { return dropped[h] })
		s.mu.Unlock()
	}
}
