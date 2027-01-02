//go:build linux && (amd64 || arm64)

package faketime

import (
	"sync"

	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/preload"
)

// handle is the fake clock of a single process.
//
// It is backed by one of two mechanisms. The default is a ptrace-injected vDSO trampoline
// (h is set). Processes started in a preload mode use the LD_PRELOAD library instead (pre
// is set): they and every descendant that keeps its environment share the session's one
// preload clock.
type handle struct {
	h   *inject.Handle  // vDSO backend; nil for preload handles
	pre *preload.Handle // preload backend; nil for vDSO handles
	pid int             // preload handles only: inject.Handle carries its own PID

	// path is the executable the session was asked to start, for error messages
	// (what /proc/<pid>/exe shows after an exec is a different program).
	path string
	// warned is set once the log has a warning about this process's children, see
	// warnAboutChildren. Guarded by the session's opMu.
	warned bool

	// mu is held while the clock is written to the process as well, so that the last write
	// is always of the clock recorded here. Lock order: childTracker.mu, then this.
	mu    sync.Mutex
	clock // what the process is on, or is about to be put on; guarded by mu
	// rehookErr is why the tracker could not hook the process again after an exec. Guarded
	// by mu.
	rehookErr error
}

func newHandle(ih *inject.Handle, k clock) *handle {
	return &handle{h: ih, clock: k}
}

func newPreloadHandle(pre *preload.Handle, pid int, k clock) *handle {
	return &handle{pre: pre, pid: pid, clock: k}
}

// backend returns the vDSO injection handle currently behind h. Exec
// re-injection (childTracker) swaps it for a fresh one under h.mu, so every
// reader must go through here rather than touching h.h directly.
func (h *handle) backend() *inject.Handle {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.h
}

// PID returns the process ID.
func (h *handle) PID() int {
	if h.pre != nil {
		return h.pid
	}
	return h.backend().PID
}

// IsAlive reports whether the process is still running. A process that has
// exited but not yet been waited for (a zombie) is not: nothing can be written
// to it and it will never read the clock again. It sends signal 0 and reads the
// process state.
func (h *handle) IsAlive() bool { return processRunning(h.PID()) }

// program names the program behind h for an error message: the path it was started with if
// known, otherwise what the process is running now, or nothing if that is not known either.
func (h *handle) program() string {
	if h.path != "" {
		return h.path
	}
	return readBinaryPath(h.PID())
}
