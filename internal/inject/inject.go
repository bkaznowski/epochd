//go:build linux

// Package inject ties vDSO discovery, ptrace, and the trampoline payload into
// the public injection API.
package inject

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bkaznowski/epochd/internal/procmem"
	"github.com/bkaznowski/epochd/internal/trampoline"
	"github.com/bkaznowski/epochd/internal/vdso"
	"golang.org/x/sys/unix"
)

// ErrUninstalled is returned by a Handle's methods after Uninstall removed its
// hooks.
var ErrUninstalled = errors.New("inject: the hooks were uninstalled from this process")

// ErrHooksLost is returned when a Handle finds that the trampoline is no longer
// at the address it recorded, or that the vDSO no longer jumps to it. The usual
// cause is that the process called exec, which replaced its address space: the old
// state address now means nothing, and writing to it would corrupt whatever the new
// program mapped there. The other is an Uninstall through another Handle. The
// process needs injecting afresh.
var ErrHooksLost = errors.New("inject: the hooks are no longer in this process (it has exec'd, or they were removed)")

// ErrNotInjected is returned by Adopt for a process that does not carry the hooks.
var ErrNotInjected = errors.New("inject: the process does not carry the hooks")

// pageSize is the granule everything here maps, searches and unmaps in.
var pageSize = uintptr(os.Getpagesize())

// Handle represents an active time-offset injection in a target process.
// Obtain one via InjectAtTime or InjectFrozen; update with SetTime or Freeze.
// A Handle is safe for concurrent use.
type Handle struct {
	PID       int
	StateAddr uintptr       // address of the trampoline's mutable state struct in the target
	patched   []patchedHook // the vDSO entry points we redirected, with their original bytes
	noOrig    error         // why the original bytes are not known, if so: Uninstall fails with it

	mu          sync.Mutex
	gen         uint32 // monotonically incremented on every SetOffset/SetTime/Freeze call
	uninstalled bool
}

// patchedHook records a single vDSO entry point we overwrote with a jump, so a
// future uninstall can restore it.
type patchedHook struct {
	addr uintptr
	orig [hookLen]byte
}

// InjectAtTime injects the trampoline into pid and sets its clock to target,
// after which time flows forward at the real rate. This is the primary entry
// point for advancing-mode injection; it converts the absolute timestamp to an
// internal offset as close to the actual write as possible.
func InjectAtTime(pid int, target time.Time) (*Handle, error) {
	sec, nsec := offsetTo(target)
	return injectCore(pid, sec, nsec, trampoline.MaskEnabled)
}

// InjectFrozen injects the trampoline into pid with the clock frozen at target.
// Unlike InjectAtTime, the returned time never advances — every call to
// clock_gettime returns exactly target until SetTime or Freeze changes it.
func InjectFrozen(pid int, target time.Time) (*Handle, error) {
	sec := target.Unix()
	nsec := int64(target.Nanosecond())
	return injectCore(pid, sec, nsec, trampoline.MaskFrozen)
}

// InjectAtTimeFollowChild starts cmd (which must have SysProcAttr.Ptrace set)
// and injects the trampoline into it. The caller must not call cmd.Start()
// itself: cmd is started on the Tracer's own pinned OS thread so that the
// PTRACE_TRACEME relationship established by the fork, and every ptrace
// request this function goes on to issue, come from the same thread — see
// procmem.Tracer's doc comment for why that's required for correctness, not
// just style. No elevated permissions required.
func InjectAtTimeFollowChild(cmd *exec.Cmd, target time.Time) (*Handle, error) {
	sec, nsec := offsetTo(target)
	return injectFollowChild(cmd, sec, nsec, trampoline.MaskEnabled)
}

// InjectFrozenFollowChild is like InjectAtTimeFollowChild but starts the clock
// in freeze mode so time never advances.
func InjectFrozenFollowChild(cmd *exec.Cmd, target time.Time) (*Handle, error) {
	sec := target.Unix()
	nsec := int64(target.Nanosecond())
	return injectFollowChild(cmd, sec, nsec, trampoline.MaskFrozen)
}

// InjectAtTimeFollowChildKeepTracer is like InjectAtTimeFollowChild but keeps
// ptrace active on the parent with PTRACE_O_TRACEFORK|PTRACE_O_TRACEVFORK set
// and resumes the parent before returning. The caller owns the Tracer and must
// drive the event loop, calling tr.InterruptDetach() when done.
func InjectAtTimeFollowChildKeepTracer(cmd *exec.Cmd, target time.Time) (*Handle, *procmem.Tracer, error) {
	sec, nsec := offsetTo(target)
	return injectFollowChildKeepTracer(cmd, sec, nsec, trampoline.MaskEnabled, followProcesses)
}

// InjectFrozenFollowChildKeepTracer is like InjectFrozenFollowChild but keeps
// ptrace active on the parent with PTRACE_O_TRACEFORK|PTRACE_O_TRACEVFORK set.
func InjectFrozenFollowChildKeepTracer(cmd *exec.Cmd, target time.Time) (*Handle, *procmem.Tracer, error) {
	sec := target.Unix()
	nsec := int64(target.Nanosecond())
	return injectFollowChildKeepTracer(cmd, sec, nsec, trampoline.MaskFrozen, followProcesses)
}

// The ptrace options that make the kernel attach the tracer to what a tracee starts.
// They apply to the thread they are set on, and to whatever it starts in turn.
// Following threads as well catches a fork from any thread, at the price of a stop for
// each thread started and for each signal any thread receives.
const (
	followProcesses = unix.PTRACE_O_TRACEFORK | unix.PTRACE_O_TRACEVFORK | unix.PTRACE_O_TRACEEXEC
	followThreads   = followProcesses | unix.PTRACE_O_TRACECLONE
)

// StartFollowingAll starts cmd on a fake clock, frozen at target or advancing from it,
// and keeps ptrace active on it and on every thread and process it goes on to start.
// The caller owns the Tracer and must drive the event loop until cmd exits, then detach
// from what is left. cmd is running when this returns.
func StartFollowingAll(cmd *exec.Cmd, target time.Time, freeze bool) (*Handle, *procmem.Tracer, error) {
	if freeze {
		return injectFollowChildKeepTracer(cmd, target.Unix(), int64(target.Nanosecond()), trampoline.MaskFrozen, followThreads)
	}
	sec, nsec := offsetTo(target)
	return injectFollowChildKeepTracer(cmd, sec, nsec, trampoline.MaskEnabled, followThreads)
}

// AttachFollowingAll is StartFollowingAll for a process that is already running. It also
// returns the ids of the process's other threads, all attached and running.
func AttachFollowingAll(pid int, target time.Time, freeze bool) (*Handle, *procmem.Tracer, []int, error) {
	if freeze {
		return injectCoreKeepTracer(pid, target.Unix(), int64(target.Nanosecond()), trampoline.MaskFrozen, true)
	}
	sec, nsec := offsetTo(target)
	return injectCoreKeepTracer(pid, sec, nsec, trampoline.MaskEnabled, true)
}

// InjectAtTimeKeepTracer attaches to an already-running process, injects the
// trampoline in advancing mode, sets PTRACE_O_TRACEFORK|PTRACE_O_TRACEVFORK|
// PTRACE_O_TRACEEXEC, and resumes it. The caller owns the Tracer and must drive
// the event loop, calling tr.InterruptDetach() when done.
// Requires CAP_SYS_PTRACE and ptrace_scope <= 1.
func InjectAtTimeKeepTracer(pid int, target time.Time) (*Handle, *procmem.Tracer, error) {
	sec, nsec := offsetTo(target)
	h, tr, _, err := injectCoreKeepTracer(pid, sec, nsec, trampoline.MaskEnabled, false)
	return h, tr, err
}

// InjectFrozenKeepTracer is like InjectAtTimeKeepTracer but starts the clock
// in freeze mode.
func InjectFrozenKeepTracer(pid int, target time.Time) (*Handle, *procmem.Tracer, error) {
	sec := target.Unix()
	nsec := int64(target.Nanosecond())
	h, tr, _, err := injectCoreKeepTracer(pid, sec, nsec, trampoline.MaskFrozen, false)
	return h, tr, err
}

// injectCoreKeepTracer attaches to pid via PTRACE_SEIZE+PTRACE_INTERRUPT,
// injects the trampoline, enables fork/exec tracing options, and resumes the
// process without detaching. The returned Tracer is ready to drive the event
// loop. SEIZE is used instead of PTRACE_ATTACH so that:
//   - no SIGSTOP is delivered to the thread group (avoids group-stop races in
//     remoteMmap that would cause it to see SIGSTOP instead of SIGTRAP), and
//   - PTRACE_INTERRUPT works reliably in InterruptDetach when closing the tracker.
//
// Every other thread of the target is stopped for the duration of the injection
// (see procmem.Tracer.Seize) and released once it is done; only the primary
// thread stays attached. The caller owns the returned Tracer and must Close it
// when finished.
func injectCoreKeepTracer(pid int, sec, nsec int64, mask uint64, everyThread bool) (*Handle, *procmem.Tracer, []int, error) {
	tr := procmem.NewTracer()
	if err := tr.Seize(pid); err != nil {
		tr.Close()
		return nil, nil, nil, fmt.Errorf("inject: Seize pid %d: %w", pid, err)
	}
	fail := func(err error) (*Handle, *procmem.Tracer, []int, error) {
		tr.Detach() //nolint:errcheck
		tr.Close()
		return nil, nil, nil, err
	}
	// Read maps while the process is ptrace-stopped — address space is stable.
	info, err := vdso.Locate(pid)
	if err != nil {
		return fail(fmt.Errorf("inject: vdso.Locate: %w", err))
	}
	h, err := injectWithTracer(tr, pid, info, sec, nsec, mask)
	if err != nil {
		return fail(err)
	}
	// The patch is in: let every other thread run again, attached or not, then arm
	// tracing on the primary one and resume it.
	options := followProcesses
	var threads []int
	if everyThread {
		options = followThreads
		if threads, err = tr.KeepThreads(options); err != nil {
			return fail(fmt.Errorf("inject: KeepThreads: %w", err))
		}
	} else if err := tr.ReleaseThreads(); err != nil {
		return fail(fmt.Errorf("inject: ReleaseThreads: %w", err))
	}
	if err := tr.SetOptions(options); err != nil {
		return fail(fmt.Errorf("inject: SetOptions: %w", err))
	}
	if err := tr.Cont(0); err != nil {
		return fail(fmt.Errorf("inject: Cont parent: %w", err))
	}
	return h, tr, threads, nil
}

func injectFollowChildKeepTracer(cmd *exec.Cmd, sec, nsec int64, mask uint64, options int) (*Handle, *procmem.Tracer, error) {
	tr := procmem.NewTracer()
	pid, err := tr.StartAndFollowChild(cmd)
	if err != nil {
		tr.Close()
		return nil, nil, fmt.Errorf("inject: StartAndFollowChild: %w", err)
	}
	fail := func(err error) (*Handle, *procmem.Tracer, error) {
		tr.Detach() //nolint:errcheck
		tr.Close()
		return nil, nil, err
	}
	info, err := vdso.Locate(pid)
	if err != nil {
		return fail(fmt.Errorf("inject: vdso.Locate: %w", err))
	}
	h, err := injectWithTracer(tr, pid, info, sec, nsec, mask)
	if err != nil {
		return fail(err)
	}
	if err := tr.SetOptions(options); err != nil {
		return fail(fmt.Errorf("inject: SetOptions: %w", err))
	}
	// Resume the parent so it can run and fork.
	if err := tr.Cont(0); err != nil {
		return fail(fmt.Errorf("inject: Cont parent: %w", err))
	}
	return h, tr, nil
}

// ReInjectAtTimeAfterExec re-injects into pid in advancing mode after the
// process has called exec(). pid must be stopped at a PTRACE_EVENT_EXEC stop.
// It performs the full injection sequence on the new address space (vDSO
// locate, trampoline mmap, PokeText, state write). The Tracer's primary tracee
// is temporarily switched to pid and restored to parentPID on return.
func ReInjectAtTimeAfterExec(tr *procmem.Tracer, parentPID, pid int, target time.Time) (*Handle, error) {
	sec, nsec := offsetTo(target)
	return reInjectAfterExec(tr, parentPID, pid, sec, nsec, trampoline.MaskEnabled)
}

// ReInjectFrozenAfterExec re-injects into pid in frozen mode after exec().
// pid must be stopped at a PTRACE_EVENT_EXEC stop.
func ReInjectFrozenAfterExec(tr *procmem.Tracer, parentPID, pid int, target time.Time) (*Handle, error) {
	sec := target.Unix()
	nsec := int64(target.Nanosecond())
	return reInjectAfterExec(tr, parentPID, pid, sec, nsec, trampoline.MaskFrozen)
}

func reInjectAfterExec(tr *procmem.Tracer, parentPID, pid int, sec, nsec int64, mask uint64) (*Handle, error) {
	tr.SetTracee(pid)
	defer tr.SetTracee(parentPID) // always restore, even on error
	info, err := vdso.Locate(pid)
	if err != nil {
		return nil, fmt.Errorf("inject: vdso.Locate after exec pid %d: %w", pid, err)
	}
	return injectWithTracer(tr, pid, info, sec, nsec, mask)
}

// ChildHandle returns a Handle for a process that forked from parent's target.
// fork() copies the parent's address space, so the child inherits the trampoline
// page and the vDSO patch at the same virtual addresses. No new injection is
// needed; only the PID differs.
func ChildHandle(parent *Handle, childPID int) *Handle {
	return &Handle{
		PID:       childPID,
		StateAddr: parent.StateAddr,
		patched:   parent.patched,
		noOrig:    parent.noOrig,
	}
}

// Generation returns the current write-generation counter. It is incremented
// on each SetTime or Freeze call and can be used by callers to confirm a write landed.
func (h *Handle) Generation() uint32 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.gen
}

// SetTime updates the fake time to target in advancing mode. After this call
// time.Now() in the target process returns target + elapsed_real_time.
// The offset conversion happens immediately before the write to minimise drift.
func (h *Handle) SetTime(target time.Time) error {
	sec, nsec := offsetTo(target)
	return h.writeState(sec, nsec, trampoline.MaskEnabled)
}

// Freeze sets the target process's clock to target and stops it advancing.
// After this call every invocation of clock_gettime returns exactly target
// until SetTime or Freeze is called again.
func (h *Handle) Freeze(target time.Time) error {
	sec := target.Unix()
	nsec := int64(target.Nanosecond())
	return h.writeState(sec, nsec, trampoline.MaskFrozen)
}

// Uninstall takes the hooks out of the target: each patched vDSO entry point
// goes back to exactly the bytes it had before. After it the process reads the clock through the kernel's own vDSO
// fast path again, which Reset alone never restores (a reset trampoline still
// turns every CLOCK_REALTIME read into a real syscall).
//
// The 4 KiB trampoline page stays, unused and returning the real time. A thread that is
// in a signal handler goes back to where the signal found it, which can be inside the
// page, and nothing outside the process can tell. With the page gone, that would crash
// the process. A later injection uses the same page again.
//
// Every thread of the target is stopped while this runs. If the process has already
// exited, or replaced itself with exec, there is nothing to remove and Uninstall
// succeeds. The Handle is unusable afterwards: SetTime and Freeze return ErrUninstalled.
//
// Only this process is affected. Children that forked while the hooks were
// installed keep their own copy of them until they exit or are uninstalled
// through their own Handle.
func (h *Handle) Uninstall() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.uninstalled {
		return nil
	}
	if h.noOrig != nil {
		return fmt.Errorf("inject: uninstall pid %d: %w", h.PID, h.noOrig)
	}
	switch err := h.removeHooks(); {
	case err == nil, errors.Is(err, unix.ESRCH), errors.Is(err, ErrHooksLost):
		// Hooked no more, exited, or running another program since an exec.
		h.uninstalled = true
		return nil
	default:
		return fmt.Errorf("inject: uninstall pid %d: %w", h.PID, err)
	}
}

// removeHooks puts the original vDSO bytes back. It returns an error that wraps ESRCH if
// the process is gone, and ErrHooksLost if it no longer has the trampoline page.
func (h *Handle) removeHooks() error {
	tr := procmem.NewTracer()
	tr.LeaveExit = true // the target can be a child that this program waits for
	defer tr.Close()
	if err := tr.Seize(h.PID); err != nil {
		return err
	}
	defer tr.Detach() //nolint:errcheck // runs before tr.Close: LIFO

	// The process can have exec'd, and the addresses then mean nothing. It cannot from here
	// on, with all its threads stopped. Only the page counts: if something else has hooked
	// the process again since, the bytes from before that are still the right ones.
	if err := h.verifyPage(); err != nil {
		return err
	}
	ranges := make([]procmem.AddrRange, len(h.patched))
	for i, ph := range h.patched {
		ranges[i] = procmem.AddrRange{Start: ph.addr, End: ph.addr + patchSpan}
	}
	// No thread may be inside the bytes we are about to restore when they change
	// under it.
	if err := tr.StepOutOf(ranges...); err != nil {
		return err
	}
	for _, ph := range h.patched {
		if err := tr.PokeText(ph.addr, ph.orig[:]); err != nil {
			return fmt.Errorf("restore vDSO bytes at 0x%x: %w", ph.addr, err)
		}
	}
	// Only a thread that was in the page already can still run it, once. The process is
	// back on its own clock, so failing to tell that thread too is not an error.
	writeSeqlocked(h.PID, h.StateAddr, trampoline.EncodeState(0, 0, 0, 0)) //nolint:errcheck
	return nil
}

// injectFollowChild is the FollowChild variant of the core inject path.
func injectFollowChild(cmd *exec.Cmd, sec, nsec int64, mask uint64) (h *Handle, err error) {
	tr := procmem.NewTracer()
	// The child was forked on the Tracer's pinned thread, and a death signal
	// (SysProcAttr.Pdeathsig) fires when that thread exits, not when the process
	// does. Closing the Tracer ends the thread, so a child that asked for one
	// would be signalled right after its injection. Keep the thread for the
	// child's lifetime in that case, and only then: it costs a blocked OS thread.
	defer func() {
		if err == nil && cmd.Process != nil && cmd.SysProcAttr != nil && cmd.SysProcAttr.Pdeathsig != 0 {
			tr.CloseWhenGone(cmd.Process.Pid)
			return
		}
		tr.Close()
	}()
	// Wait for the child's exec-entry SIGTRAP before reading maps. There is a
	// race between cmd.Start() returning and the child completing execve; reading
	// /proc/<pid>/maps before the exec-stop may catch the address space mid-
	// replacement, where [vdso] is not yet visible.
	pid, err := tr.StartAndFollowChild(cmd)
	if err != nil {
		return nil, fmt.Errorf("inject: StartAndFollowChild: %w", err)
	}
	info, err := vdso.Locate(pid)
	if err != nil {
		tr.Detach() //nolint:errcheck
		return nil, fmt.Errorf("inject: vdso.Locate: %w", err)
	}
	defer tr.Detach() //nolint:errcheck // runs before tr.Close: LIFO
	return injectWithTracer(tr, pid, info, sec, nsec, mask)
}

// injectCore attaches to pid, writes the trampoline with the given state values,
// patches the vDSO, and detaches. InjectAtTime and InjectFrozen are the preferred callers.
// vDSO maps are read after SEIZE+INTERRUPT (process stopped) to avoid a race where
// the process is still mid-execve and the [vdso] mapping is not yet visible.
// Every thread of the target is stopped while the patch goes in (see
// procmem.Tracer.Seize), not just the one whose id is pid.
func injectCore(pid int, sec, nsec int64, mask uint64) (*Handle, error) {
	tr := procmem.NewTracer()
	tr.LeaveExit = true // the target can be a child that this program waits for
	defer tr.Close()
	if err := tr.Seize(pid); err != nil {
		return nil, fmt.Errorf("inject: Seize pid %d: %w", pid, err)
	}
	defer tr.Detach() //nolint:errcheck // runs before tr.Close: LIFO
	info, err := vdso.Locate(pid)
	if err != nil {
		return nil, fmt.Errorf("inject: vdso.Locate: %w", err)
	}
	return injectWithTracer(tr, pid, info, sec, nsec, mask)
}

// injectWithTracer is the core injection sequence. tr must already be attached to pid.
// mask selects advancing (MaskEnabled) or freeze (MaskFrozen) mode. It patches
// all three wall-clock vDSO entry points -- clock_gettime, gettimeofday, and
// time -- to jump into the corresponding stub in one shared trampoline page,
// so every wall-clock read in the target process observes the same fake
// time regardless of which of the three functions it calls. (PostgreSQL's
// GetCurrentTimestamp and glibc/bash's own wall-clock reads call
// gettimeofday, not clock_gettime.)
// Separated from injectCore so tests can supply a FollowChild-based tracer instead of
// one that required PTRACE_ATTACH.
//
// The target is expected to be stopped on every thread that could run the code
// being patched (Seize does that for a running process; a process stopped at
// its exec has only one thread). Before any byte is overwritten, every stopped
// thread whose instruction pointer is inside a patched range is stepped out of
// it, because a thread resumed in the middle of bytes that changed would decode
// garbage.
//
// Injecting into a process that already carries this package's hooks (a second
// Inject of the same pid, or an agent re-injecting after a restart) reuses the
// existing trampoline page and only rewrites its state, instead of mapping and
// patching a new one on top.
func injectWithTracer(tr *procmem.Tracer, pid int, info *vdso.VDSOInfo, sec, nsec int64, mask uint64) (*Handle, error) {
	// Signals suppressed while driving the tracee are re-sent on the way out,
	// whether or not the injection succeeded.
	defer tr.RequeueSignals() //nolint:errcheck

	hooks := hooksFor(info)

	if page, ok := existingTrampoline(pid, info); ok {
		return reuseTrampoline(pid, info, page, sec, nsec, mask)
	}

	ranges := make([]procmem.AddrRange, len(hooks))
	for i, hook := range hooks {
		ranges[i] = procmem.AddrRange{Start: hook.addr, End: hook.addr + patchSpan}
	}
	if err := tr.StepOutOf(ranges...); err != nil {
		return nil, fmt.Errorf("inject: moving threads out of the vDSO patch range: %w", err)
	}

	page, ok := leftoverTrampoline(pid, info.ClockGettimeAddr)
	if ok {
		stateAddr := page + uintptr(trampoline.StateOffset)
		if err := writeSeqlocked(pid, stateAddr, trampoline.EncodeState(sec, nsec, mask, 0)); err != nil {
			return nil, fmt.Errorf("inject: rewriting the state of the trampoline left by Uninstall: %w", err)
		}
	} else {
		// Find a free page in the target's address space within reach of the jump
		// from the vDSO entry points, which all live in one few-KB mapping. The
		// process is ptrace-stopped so /proc/<pid>/maps is stable.
		var err error
		if page, err = mapTrampolinePage(tr, pid, info.ClockGettimeAddr); err != nil {
			return nil, err
		}

		// Build the payload with the initial state values pre-written.
		payload := pageCode()
		copy(payload[trampoline.StateOffset:], trampoline.EncodeState(sec, nsec, mask, 0))

		// Write the trampoline into the new rwx page.
		if err := writeCode(tr, pid, page, payload); err != nil {
			return nil, fmt.Errorf("inject: write payload: %w", err)
		}
	}

	h := &Handle{PID: pid, StateAddr: page + uintptr(trampoline.StateOffset)}
	var before []patchedHook
	rollback := func() {
		for _, ph := range before {
			tr.PokeText(ph.addr, ph.orig[:]) //nolint:errcheck
		}
	}
	for _, hook := range hooks {
		// Save the original bytes at the vDSO entry for a later uninstall.
		ph := patchedHook{addr: hook.addr}
		if _, err := procmem.ReadMem(pid, hook.addr, ph.orig[:]); err != nil {
			rollback()
			return nil, fmt.Errorf("inject: %s: save original vDSO bytes: %w", hook.name, err)
		}

		// Overwrite the vDSO entry with our jump.
		jump, err := encodeJump(hook.addr, page+uintptr(landing(hook, ph.orig)), ph.orig)
		if err != nil {
			rollback()
			return nil, fmt.Errorf("inject: %s: %w", hook.name, err)
		}
		if err := tr.PokeText(hook.addr, jump[:]); err != nil {
			rollback()
			return nil, fmt.Errorf("inject: %s: PokeText jump: %w", hook.name, err)
		}
		before = append(before, ph)

		if isHook(info, hook.addr, ph.orig) {
			// The hook of another version of epochd, or of one that was killed halfway. To
			// put that back later would leave the process on the clock it had then.
			if ph.orig, err = pristineEntry(info, hook.addr); err != nil {
				h.noOrig = err
			}
		}
		h.patched = append(h.patched, ph)
	}
	return h, nil
}

// isHook reports whether b, found at the vDSO entry point addr, jumps out of the vDSO. The
// kernel's own code never does, but it can start with a jump to another part of the vDSO.
func isHook(info *vdso.VDSOInfo, addr uintptr, b [hookLen]byte) bool {
	target, ok := decodeJump(addr, b)
	return ok && (target < info.Start || target >= info.End)
}

// hookedTo returns the page that the hook in pid jumps to, or ok=false if there is no jump.
func hookedTo(pid int, hook hook) (page uintptr, ok bool) {
	var b [hookLen]byte
	if _, err := procmem.ReadMem(pid, hook.addr, b[:]); err != nil {
		return 0, false
	}
	target, ok := decodeJump(hook.addr, b)
	return target - uintptr(landing(hook, b)), ok
}

// existingTrampoline reports whether every hooked vDSO entry point of pid already
// jumps into one page that holds this build's trampoline code, and if so where
// that page starts. The page is recognised by its contents, not by who put it
// there, so a trampoline installed by an earlier run of the agent counts.
func existingTrampoline(pid int, info *vdso.VDSOInfo) (page uintptr, ok bool) {
	for i, hook := range hooksFor(info) {
		p, ok := hookedTo(pid, hook)
		if !ok {
			return 0, false
		}
		if i == 0 {
			page = p
		} else if p != page {
			return 0, false
		}
	}
	return page, holdsTrampoline(pid, page)
}

// holdsTrampoline reports whether page in pid contains this build's trampoline code.
func holdsTrampoline(pid int, page uintptr) bool {
	want := pageCode()
	got := make([]byte, len(want))
	if _, err := procmem.ReadMem(pid, page, got); err != nil {
		return false
	}
	const state, end = trampoline.StateOffset, trampoline.StateOffset + trampoline.StateSize
	return bytes.Equal(got[:state], want[:state]) && bytes.Equal(got[end:], want[end:])
}

// leftoverTrampoline finds the page that Uninstall left in pid, if there is one within
// reach of the vDSO entry near. Without it, a process whose clock is changed and restored
// again and again would gain a page each time.
func leftoverTrampoline(pid int, near uintptr) (page uintptr, ok bool) {
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(maps), "\n") {
		var start, end uintptr
		var perms string
		if n, _ := fmt.Sscanf(line, "%x-%x %s", &start, &end, &perms); n != 3 || perms != "rwxp" {
			continue
		}
		// The kernel can join it with a neighbour, but not into something large.
		if end-start > 16*pageSize {
			continue
		}
		for page := start; page < end; page += pageSize {
			if max(page, near)-min(page, near) < jumpReach && holdsTrampoline(pid, page) {
				return page, true
			}
		}
	}
	return 0, false
}

// pristineEntry returns the first hookLen bytes of the vDSO function at
// entryAddr in the target as the kernel ships them. The vDSO image is the same
// in every process on a boot, so this process's own, never-patched copy is the
// reference; that is what lets Uninstall restore the right bytes even for a
// process that was injected by someone else, or injected more than once. It is an
// error if this process is hooked itself.
func pristineEntry(info *vdso.VDSOInfo, entryAddr uintptr) ([hookLen]byte, error) {
	var b [hookLen]byte
	own, err := vdso.Locate(os.Getpid())
	if err != nil {
		return b, fmt.Errorf("inject: locating this process's vDSO: %w", err)
	}
	if own.End-own.Start != info.End-info.Start {
		return b, fmt.Errorf("inject: the target's vDSO (%d bytes) differs from this process's (%d bytes)",
			info.End-info.Start, own.End-own.Start)
	}
	if _, err := procmem.ReadMem(os.Getpid(), own.Start+(entryAddr-info.Start), b[:]); err != nil {
		return b, fmt.Errorf("inject: reading this process's vDSO: %w", err)
	}
	if isHook(own, own.Start+(entryAddr-info.Start), b) {
		return b, errors.New("inject: this program is on a fake clock itself, so it cannot tell what the vDSO held originally")
	}
	return b, nil
}

// adoptTrampoline builds a Handle for a trampoline that is already installed at
// page in pid. The Handle knows the original vDSO bytes, so it can uninstall. If they
// cannot be found, only Uninstall fails.
func adoptTrampoline(pid int, info *vdso.VDSOInfo, page uintptr) *Handle {
	h := &Handle{PID: pid, StateAddr: page + uintptr(trampoline.StateOffset)}
	for _, hook := range hooksFor(info) {
		orig, err := pristineEntry(info, hook.addr)
		if err != nil {
			h.noOrig = err
		}
		h.patched = append(h.patched, patchedHook{addr: hook.addr, orig: orig})
	}
	return h
}

// reuseTrampoline adopts a trampoline that is already installed in pid and
// rewrites its state in place, without mapping or patching anything.
func reuseTrampoline(pid int, info *vdso.VDSOInfo, page uintptr, sec, nsec int64, mask uint64) (*Handle, error) {
	h := adoptTrampoline(pid, info, page)
	if err := writeSeqlocked(pid, h.StateAddr, trampoline.EncodeState(sec, nsec, mask, 0)); err != nil {
		return nil, fmt.Errorf("inject: rewriting the existing trampoline's state: %w", err)
	}
	return h, nil
}

// Adopt returns a Handle for a process that already carries this package's
// hooks (injected by an agent that has since restarted, say, or by a process
// that forked from an injected one), or ErrNotInjected if it does not. It reads
// the process but changes nothing, so it is the cheap way to ask "is this one
// still hooked?" and the way to get a Handle that can Uninstall.
func Adopt(pid int) (*Handle, error) {
	info, err := vdso.Locate(pid)
	if err != nil {
		return nil, fmt.Errorf("inject: vdso.Locate: %w", err)
	}
	page, ok := existingTrampoline(pid, info)
	if !ok {
		return nil, ErrNotInjected
	}
	return adoptTrampoline(pid, info, page), nil
}

// Verify reports whether the process still carries the hooks, without changing
// its clock or stopping it. It returns ErrHooksLost if the process has exec'd,
// an error wrapping unix.ESRCH if it has exited, and ErrUninstalled after
// Uninstall.
func (h *Handle) Verify() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.uninstalled {
		return ErrUninstalled
	}
	return h.verifyTrampoline()
}

// writeState writes new trampoline state via process_vm_writev without stopping
// the target process. mask controls advancing vs freeze mode.
func (h *Handle) writeState(sec, nsec int64, mask uint64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.uninstalled {
		return ErrUninstalled
	}
	if err := h.verifyTrampoline(); err != nil {
		return err
	}
	return h.writeVerified(sec, nsec, mask)
}

// writeVerified is the write of writeState, after its check. The process can exec or exit
// between the two, and the write then fails on an address that is no longer there. That is
// reported as the check would have: callers know what to do about ErrHooksLost and ESRCH.
func (h *Handle) writeVerified(sec, nsec int64, mask uint64) error {
	h.gen++
	if err := writeSeqlocked(h.PID, h.StateAddr, trampoline.EncodeState(sec, nsec, mask, 0)); err != nil {
		h.gen-- // revert so the next call retries with the same generation
		if gone := h.verifyTrampoline(); gone != nil {
			return gone
		}
		return fmt.Errorf("inject: writeState: %w", err)
	}
	return nil
}

// writeSeqlocked replaces the clock state (offset_sec, offset_nsec, mask and their
// checksum) in the target so that a reader never sees a mix of the old and the new.
//
// process_vm_writev cannot store it atomically, and the hooks read them from
// another CPU at any moment, so a bare write could be observed half done: the
// seconds of one clock with the nanoseconds of another, or a new mask over an old
// offset (a frozen flag over a small advancing offset reads as 1970). The word after
// the fields is a sequence number: it is made odd before the write and even after,
// and the hooks only accept a copy of the fields taken while it is even and
// unchanged. A hook that finds it odd for too long, because this process was paused or
// killed, goes by the checksum instead. That is why the fields and the checksum are
// written in one call. The current value is read first, rather than counted by the Handle, so
// the sequence keeps rising whatever the Handle's history (adopted, forked from
// another).
func writeSeqlocked(pid int, stateAddr uintptr, state []byte) error {
	seqAddr := stateAddr + uintptr(trampoline.FieldGeneration-trampoline.StateOffset)
	var word [4]byte
	if _, err := procmem.ReadMem(pid, seqAddr, word[:]); err != nil {
		return err
	}
	base := binary.LittleEndian.Uint32(word[:]) &^ 1 // also repairs a writer that died mid-update
	put := func(addr uintptr, b []byte) error {
		_, err := procmem.WriteMem(pid, addr, b)
		return err
	}
	binary.LittleEndian.PutUint32(word[:], base+1) // odd: an update is in progress
	if err := put(seqAddr, word[:]); err != nil {
		return err
	}
	// All of the state in one write, with the sequence number as it already is: odd.
	all := bytes.Clone(state)
	copy(all[trampoline.FieldGeneration-trampoline.StateOffset:], word[:])
	if err := put(stateAddr, all); err != nil {
		binary.LittleEndian.PutUint32(word[:], base+2)
		_ = put(seqAddr, word[:]) // nothing changed: leave the old state readable
		return err
	}
	binary.LittleEndian.PutUint32(word[:], base+2) // even: stable again
	return put(seqAddr, word[:])
}

// verifyTrampoline checks that the process still runs through this Handle's trampoline:
// that the page is there, and that the vDSO jumps to it. Uninstall leaves the page behind,
// so the page alone does not show that another Handle has taken the hooks out.
func (h *Handle) verifyTrampoline() error {
	if err := h.verifyPage(); err != nil {
		return err
	}
	if len(h.patched) == 0 {
		return nil
	}
	first := h.patched[0].addr
	var b [hookLen]byte
	if _, err := procmem.ReadMem(h.PID, first, b[:]); err != nil {
		return lostUnlessGone(err)
	}
	page := h.StateAddr - uintptr(trampoline.StateOffset)
	if target, ok := decodeJump(first, b); !ok || target < page || target >= page+pageSize {
		return ErrHooksLost
	}
	return nil
}

// verifyPage checks that this build's trampoline code is still at the address the
// Handle recorded, so a write never lands in an address space that was replaced by
// exec. A process that is gone is reported as such (ESRCH), not as lost hooks.
func (h *Handle) verifyPage() error {
	page := h.StateAddr - uintptr(trampoline.StateOffset)
	code := make([]byte, trampoline.StateOffset)
	if _, err := procmem.ReadMem(h.PID, page, code); err != nil {
		return lostUnlessGone(err)
	}
	if !bytes.Equal(code, trampoline.Payload[:trampoline.StateOffset]) {
		return ErrHooksLost
	}
	return nil
}

// lostUnlessGone returns ErrHooksLost for a failure to read the hooks, except when the
// process does not exist any more.
func lostUnlessGone(err error) error {
	if errors.Is(err, unix.ESRCH) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrHooksLost, err)
}

// offsetTo returns what has to be added to the real time to get target.
//
// It asks the kernel, and not time.Now: this program can be on a fake clock itself, and
// the hooks in the target add the offset to what the kernel tells them.
func offsetTo(target time.Time) (sec, nsec int64) {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_REALTIME, &now); err != nil { // a system call: it does not use the vDSO
		return diffSecNsec(target, time.Now())
	}
	return diffSecNsec(target, time.Unix(now.Unix()))
}

// diffSecNsec returns the (sec, nsec) such that base + (sec·s + nsec·ns) = target.
// nsec is in (-1e9, 1e9); the trampoline normalises it to [0, 1e9). It does not go
// through a time.Duration, which saturates at about ±292 years (see
// trampoline.Offset).
func diffSecNsec(target, base time.Time) (sec, nsec int64) {
	return trampoline.Offset(target, base)
}

// ---------------------------------------------------------------------------
// findNearbyGap — locate a free page within reach of the vDSO entry point.
// ---------------------------------------------------------------------------

// findNearbyGap reads /proc/<pid>/maps (while the process is ptrace-stopped,
// so the map is stable) and returns the lowest page-aligned address within
// reach of near that is not currently mapped.  This address is then passed to
// remoteMmap with MAP_FIXED_NOREPLACE so the trampoline lands in jump
// reach of the vDSO.
func findNearbyGap(pid int, near uintptr) (uintptr, error) {
	return findNearbyGapFrom(pid, near, 0)
}

// findNearbyGapFrom is findNearbyGap restricted to addresses at or above
// minAddr, so a caller whose first choice turned out to be taken can ask for
// the next one.
func findNearbyGapFrom(pid int, near, minAddr uintptr) (uintptr, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return 0, fmt.Errorf("findNearbyGap: open maps: %w", err)
	}
	defer f.Close()
	return gapInMaps(f, pid, near, minAddr)
}

// gapInMaps is findNearbyGapFrom on the text of a maps file, which is what the fuzz
// test feeds it. pid is used only in the error message.
func gapInMaps(maps io.Reader, pid int, near, minAddr uintptr) (uintptr, error) {
	const window = jumpReach

	// Compute lo/hi with underflow/overflow protection.
	lo := near - window
	if lo > near {
		lo = pageSize // unsigned underflow — clamp near zero
	}
	if lo < minAddr {
		lo = minAddr
	}
	hi := near + window
	if hi < near {
		hi = ^uintptr(0) - pageSize // unsigned overflow — clamp near top
	}

	// Walk the sorted map entries and search each gap between consecutive spans.
	prev := lo
	sc := bufio.NewScanner(maps)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 1 {
			continue
		}
		dash := strings.IndexByte(fields[0], '-')
		if dash < 0 {
			continue
		}
		s := parseHexAddr(fields[0][:dash])
		e := parseHexAddr(fields[0][dash+1:])

		// Skip spans entirely below our window.
		if e <= lo {
			prev = e
			continue
		}
		// Stop once we're entirely above our window.
		if s >= hi {
			break
		}

		// Gap between prev and s (clipped to [lo, hi]).
		gapStart := prev
		gapEnd := s
		if gapStart < lo {
			gapStart = lo
		}
		if gapEnd > hi {
			gapEnd = hi
		}
		// Align gapStart up to a page boundary. A real maps file is sorted, but a line out of
		// order (or an address too large to parse) must not turn into a wrapped-around result.
		if aligned, ok := alignUp(gapStart); ok && aligned >= lo && aligned+pageSize > aligned && aligned+pageSize <= gapEnd {
			return aligned, nil
		}

		if e > prev {
			prev = e
		}
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("findNearbyGap: scan: %w", err)
	}

	// Gap after the last span within the window.
	gapStart := prev
	if gapStart < lo {
		gapStart = lo
	}
	if aligned, ok := alignUp(gapStart); ok && aligned >= lo && aligned+pageSize > aligned && aligned+pageSize <= hi {
		return aligned, nil
	}

	return 0, fmt.Errorf("findNearbyGap: no free page within reach of 0x%x in pid %d", near, pid)
}

// alignUp rounds x up to a page boundary; ok is false if that would wrap past the top of
// the address space.
func alignUp(x uintptr) (aligned uintptr, ok bool) {
	aligned = (x + pageSize - 1) &^ (pageSize - 1)
	return aligned, aligned >= x
}

func parseHexAddr(s string) uintptr {
	v, _ := strconv.ParseUint(s, 16, 64)
	return uintptr(v)
}

// ---------------------------------------------------------------------------
// remote system calls — run one syscall on the target's own behalf.
// ---------------------------------------------------------------------------

// errAddrInUse reports that the page remoteMmap was asked to map at a fixed
// address was already taken.
var errAddrInUse = errors.New("inject: address is already mapped in the target")

// maxMapAttempts bounds how many candidate pages mapTrampolinePage will try.
const maxMapAttempts = 16

// remoteSyscall makes the tracee run one system call itself and returns the raw
// result: the value, or a negative errno. patchAddr is temporarily overwritten
// with a syscall+breakpoint stub (the vDSO entry point is a convenient
// executable page), the tracee runs until it hits the breakpoint, and the original bytes and
// every register are then restored.
//
// The tracee's other threads must already be stopped, since the stub is shared
// code. The per-architecture halves are prepareSyscall and syscallResult.
func remoteSyscall(tr *procmem.Tracer, pid int, patchAddr uintptr, nr uint64, args ...uint64) (uint64, error) {
	if len(args) > 6 {
		return 0, fmt.Errorf("remoteSyscall: %d arguments, at most 6", len(args))
	}
	if err := tr.SettleSyscallRestart(); err != nil {
		return 0, fmt.Errorf("remoteSyscall: %w", err)
	}
	origRegs, err := tr.GetRegs()
	if err != nil {
		return 0, fmt.Errorf("remoteSyscall: GetRegs: %w", err)
	}

	origBytes := make([]byte, patchSpan)
	if _, err := procmem.ReadMem(pid, patchAddr, origBytes); err != nil {
		return 0, fmt.Errorf("remoteSyscall: save original bytes: %w", err)
	}

	restored := false
	defer func() {
		if !restored {
			tr.PokeText(patchAddr, origBytes) //nolint:errcheck
			tr.SetRegs(origRegs)              //nolint:errcheck
		}
	}()

	regs := *origRegs
	stub, err := prepareSyscall(&regs, patchAddr, nr, args)
	if err != nil {
		return 0, fmt.Errorf("remoteSyscall: %w", err)
	}
	if err := tr.PokeText(patchAddr, stub); err != nil {
		return 0, fmt.Errorf("remoteSyscall: poke stub: %w", err)
	}
	if err := tr.SetRegs(&regs); err != nil {
		return 0, fmt.Errorf("remoteSyscall: SetRegs: %w", err)
	}
	if err := tr.ContUntilTrap(); err != nil {
		return 0, fmt.Errorf("remoteSyscall: %w", err)
	}
	post, err := tr.GetRegs()
	if err != nil {
		return 0, fmt.Errorf("remoteSyscall: GetRegs post: %w", err)
	}
	result := syscallResult(post)

	if err := tr.PokeText(patchAddr, origBytes); err != nil {
		return 0, fmt.Errorf("remoteSyscall: restore bytes: %w", err)
	}
	if err := tr.SetRegs(origRegs); err != nil {
		return 0, fmt.Errorf("remoteSyscall: restore regs: %w", err)
	}
	restored = true
	return result, nil
}

// remoteMmap makes the target process call mmap on its own behalf and returns
// the address of the fresh rwx page.  patchAddr (typically ClockGettimeAddr) is
// temporarily overwritten with a syscall stub.
//
// If fixedAddr is non-zero, MAP_FIXED_NOREPLACE is added to the mmap flags and
// fixedAddr is used as the target address; if that page is already mapped the
// result is errAddrInUse and nothing is disturbed. Pass fixedAddr=0 to let the
// kernel choose freely (used by tests that don't need proximity to the vDSO).
//
// MAP_FIXED is never used: it silently replaces whatever is mapped there. An
// earlier version fell back to it when mmap returned EBADF, which was put down to
// a WSL2 quirk for exec-stopped processes. It was not: from a PTRACE_EVENT_EXEC
// stop the stub ran read(2) instead of mmap (see remoteSyscall), and the fallback
// only worked because the retry was made from a different kind of stop. With that
// fixed, EBADF cannot come from an anonymous mapping, and EEXIST means the page is
// taken, which is reported as errAddrInUse so that the caller picks another.
func remoteMmap(tr *procmem.Tracer, pid int, patchAddr, fixedAddr uintptr) (uintptr, error) {
	prot := uint64(unix.PROT_READ | unix.PROT_WRITE | unix.PROT_EXEC)
	base := uint64(unix.MAP_PRIVATE | unix.MAP_ANONYMOUS)
	call := func(flags uint64) (uint64, error) {
		// fd = -1 is ignored when MAP_ANONYMOUS is set.
		return remoteSyscall(tr, pid, patchAddr, syscall.SYS_MMAP, uint64(fixedAddr), uint64(pageSize), prot, flags, ^uint64(0), 0)
	}

	if fixedAddr == 0 {
		res, err := call(base)
		if err != nil {
			return 0, err
		}
		if int64(res) < 0 {
			return 0, fmt.Errorf("remoteMmap: mmap failed: %w", syscall.Errno(-int64(res)))
		}
		return uintptr(res), nil
	}

	res, err := call(base | uint64(unix.MAP_FIXED_NOREPLACE))
	if err != nil {
		return 0, err
	}
	if int64(res) >= 0 {
		if uintptr(res) != fixedAddr {
			// A kernel too old to know MAP_FIXED_NOREPLACE treats it as a hint and
			// may place the page elsewhere, out of the jump's reach. Give it back.
			remoteSyscall(tr, pid, patchAddr, syscall.SYS_MUNMAP, res, uint64(pageSize)) //nolint:errcheck
			return 0, errAddrInUse
		}
		return uintptr(res), nil
	}
	switch errno := syscall.Errno(-int64(res)); errno {
	case syscall.EEXIST:
		return 0, errAddrInUse
	default:
		return 0, fmt.Errorf("remoteMmap: mmap failed: %w", errno)
	}
}

// mapTrampolinePage maps one rwx page in the target within jump reach of
// near, trying the next free address if the first choice turns out to be taken.
func mapTrampolinePage(tr *procmem.Tracer, pid int, near uintptr) (uintptr, error) {
	var from uintptr
	for attempt := 0; attempt < maxMapAttempts; attempt++ {
		fixedAddr, err := findNearbyGapFrom(pid, near, from)
		if err != nil {
			return 0, fmt.Errorf("inject: findNearbyGap: %w", err)
		}
		page, err := remoteMmap(tr, pid, near, fixedAddr)
		if err == nil {
			return page, nil
		}
		if !errors.Is(err, errAddrInUse) {
			return 0, fmt.Errorf("inject: remoteMmap: %w", err)
		}
		from = fixedAddr + pageSize
	}
	return 0, fmt.Errorf("inject: no free page near the vDSO after %d attempts", maxMapAttempts)
}
