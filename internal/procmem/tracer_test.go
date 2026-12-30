//go:build linux

package procmem

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// Requests that only the tests make.

// Attach calls PTRACE_ATTACH and waits for the tracee to stop.
func (t *Tracer) Attach(pid int) error {
	return t.do(func() error {
		if e := unix.PtraceAttach(pid); e != nil {
			return fmt.Errorf("procmem: PTRACE_ATTACH pid %d: %w", pid, e)
		}
		var ws unix.WaitStatus
		if _, e := unix.Wait4(pid, &ws, 0, nil); e != nil {
			return fmt.Errorf("procmem: wait after PTRACE_ATTACH pid %d: %w", pid, e)
		}
		if !ws.Stopped() {
			return fmt.Errorf("procmem: pid %d exited while attaching: %w", pid, unix.ESRCH)
		}
		t.pid = pid
		t.tgid = pid
		t.threads = nil
		dbg(pid, "attached (PTRACE_ATTACH)")
		return nil
	})
}

// Threads returns the thread ids the Tracer currently has stopped for its
// primary tracee's thread group, the primary tracee first.
func (t *Tracer) Threads() []int {
	var out []int
	t.run(func() { out = t.stoppedLocked() })
	return out
}

// GetRegsPID reads the general-purpose registers of an arbitrary stopped
// thread, such as one of the threads Seize stopped, without changing the
// primary tracee.
func (t *Tracer) GetRegsPID(tid int) (*unix.PtraceRegs, error) {
	var regs unix.PtraceRegs
	err := t.do(func() error {
		if e := unix.PtraceGetRegs(tid, &regs); e != nil {
			return fmt.Errorf("procmem: PTRACE_GETREGS pid %d: %w", tid, e)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &regs, nil
}

// SingleStep resumes the tracee for exactly one instruction, then stops it again.
func (t *Tracer) SingleStep() error {
	return t.do(func() error {
		if e := unix.PtraceSingleStep(t.pid); e != nil {
			return fmt.Errorf("procmem: PTRACE_SINGLESTEP: %w", e)
		}
		return nil
	})
}

// Wait blocks until the tracee stops or exits and returns its wait status.
func (t *Tracer) Wait() (unix.WaitStatus, error) {
	var ws unix.WaitStatus
	err := t.do(func() error {
		if _, e := unix.Wait4(t.pid, &ws, 0, nil); e != nil {
			return fmt.Errorf("procmem: wait4 pid %d: %w", t.pid, e)
		}
		return nil
	})
	return ws, err
}

// SetOptionsPID sets PTRACE_O_* options on an arbitrary ptrace-stopped PID
// without changing the Tracer's primary tracee (t.pid).
func (t *Tracer) SetOptionsPID(pid, opts int) error {
	return t.do(func() error {
		if e := unix.PtraceSetOptions(pid, opts); e != nil {
			return fmt.Errorf("procmem: PTRACE_SETOPTIONS pid %d: %w", pid, e)
		}
		return nil
	})
}

// WaitPIDNonBlocking checks for a stop or exit event on one specific,
// already-known pid without blocking. ok is false if no event is pending for
// pid right now.
func (t *Tracer) WaitPIDNonBlocking(pid int) (unix.WaitStatus, bool, error) {
	var ws unix.WaitStatus
	var ok bool
	err := t.do(func() error {
		p, e := unix.Wait4(pid, &ws, unix.WNOHANG|unix.WUNTRACED|unix.WCONTINUED|unix.WALL, nil)
		if e != nil {
			return fmt.Errorf("procmem: wait4(%d, WNOHANG): %w", pid, e)
		}
		ok = p == pid
		return nil
	})
	return ws, ok, err
}
