//go:build linux && (amd64 || arm64)

package faketime

import (
	"sync"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/preload"
)

// Handle holds an active time injection for a single process.
//
// A Handle is backed by one of two mechanisms. The default is a ptrace-injected
// vDSO trampoline (h is set). Handles from StartPreload, StartFrozenPreload and
// Sessions created with WithMode(ModePreload) use an LD_PRELOAD library instead
// (pre is set); the process and every descendant that keeps its environment
// share that one clock. All the methods below behave the same either way.
//
// Deprecated: use a Session. It will be removed before v1.0.0.
type Handle struct {
	h   *inject.Handle  // vDSO backend; nil for preload handles
	pre *preload.Handle // preload backend; nil for vDSO handles
	pid int             // preload handles only: inject.Handle carries its own PID

	// shared marks a preload clock owned by a Session and used by all its preload
	// processes; Close leaves it to the session.
	shared bool
	// path is the executable the session was asked to start, for error messages
	// (what /proc/<pid>/exe shows after an exec is a different program).
	path string
	// warned is set once the log has a warning about this process's children, see
	// warnAboutChildren. Guarded by the session's opMu.
	warned bool

	// mu is held while the clock is written to the process as well, so that the last write
	// is always of the clock recorded here. Lock order: ChildTracker.mu, then this.
	mu    sync.Mutex
	clock // what the process is on, or is about to be put on; guarded by mu
	// rehookErr is why the tracker could not hook the process again after an exec. Guarded
	// by mu.
	rehookErr error
}

func newHandle(ih *inject.Handle, k clock) *Handle {
	return &Handle{h: ih, clock: k}
}

func newPreloadHandle(pre *preload.Handle, pid int, k clock) *Handle {
	return &Handle{pre: pre, pid: pid, clock: k}
}

// backend returns the vDSO injection handle currently behind h. Exec
// re-injection (ChildTracker) swaps it for a fresh one under h.mu, so every
// reader must go through here rather than touching h.h directly.
func (h *Handle) backend() *inject.Handle {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.h
}

// PID returns the OS process ID of the process this Handle controls.
func (h *Handle) PID() int {
	if h.pre != nil {
		return h.pid
	}
	return h.backend().PID
}

// IsFrozen reports whether the handle is currently in frozen mode.
func (h *Handle) IsFrozen() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.frozen
}

// IsAlive reports whether the process is still running. A process that has
// exited but not yet been waited for (a zombie) is not: nothing can be written
// to it and it will never read the clock again. It sends signal 0 and reads the
// process state.
func (h *Handle) IsAlive() bool { return processRunning(h.PID()) }

// EffectiveTime returns the fake time the process currently sees. For advancing
// mode this is time.Now() plus the stored offset; for frozen mode it is the
// pinned instant.
func (h *Handle) EffectiveTime() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.effectiveTime()
}

// Close releases the resources behind a preload Handle (its shared state and
// the temporary copy of the library). Call it only after the process and all
// its descendants have exited: children that exec later load the library by
// path. It is a no-op for vDSO handles, which hold nothing to release, and for
// a handle that belongs to a Session, whose clock the session releases in
// Session.Close.
func (h *Handle) Close() error {
	if h.pre == nil || h.shared {
		return nil
	}
	return h.pre.Close()
}

// PreloadAttached reports how many processes have loaded the preload library for
// this handle's clock. ok is false for a vDSO handle, which has no such library.
// A count of zero once the command has run means LD_PRELOAD never took effect for
// it, as for a Go or static binary, and it saw real time. A process that runs as another
// user is an exception: it can have the clock, but is not counted.
func (h *Handle) PreloadAttached() (n int, ok bool) {
	if h.pre == nil {
		return 0, false
	}
	return h.pre.Attached(), true
}

// SetTime updates the fake time without stopping the process (process_vm_writev
// for the vDSO backend, a shared-memory write for the preload backend).
func (h *Handle) SetTime(target time.Time) error {
	return h.set(clockAt(target, false))
}

// Freeze freezes the process's clock at target. Every subsequent call to
// clock_gettime in the target process returns exactly target.
func (h *Handle) Freeze(target time.Time) error {
	return h.set(clockAt(target, true))
}

// Advance shifts the current fake time by d (may be negative to rewind).
// For advancing handles the stored offset grows by d; for frozen handles the
// frozen point shifts by d. The clock mode (advancing or frozen) is preserved.
func (h *Handle) Advance(d time.Duration) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.setLocked(h.shifted(d))
}

// Reset snaps the process back to the real clock. Equivalent to SetTime(time.Now()).
func (h *Handle) Reset() error {
	return h.set(clock{})
}

// program names the program behind h for an error message: the path it was started with if
// known, otherwise what the process is running now, or nothing if that is not known either.
func (h *Handle) program() string {
	if h.path != "" {
		return h.path
	}
	return readBinaryPath(h.PID())
}
