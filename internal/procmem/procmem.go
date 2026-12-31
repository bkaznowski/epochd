//go:build linux

// Package procmem provides ptrace-based process memory access primitives.
package procmem

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ErrTracerClosed is returned by every Tracer method called after Close.
var ErrTracerClosed = errors.New("procmem: tracer is closed")

// Tracer wraps ptrace for a single tracee. All ptrace calls are dispatched to a
// dedicated goroutine that calls runtime.LockOSThread at startup and never
// releases it, satisfying the Linux kernel requirement that every ptrace call for
// a given tracee come from the same OS thread that attached to it.
//
// This requirement is exact-thread, not just same-thread-group: PTRACE_TRACEME
// records the tracee's tracer as the specific task that was its parent at the
// moment TRACEME ran, i.e. whichever OS thread performed the fork. A wait4 for
// that tracee's initial stop succeeds from any thread in the process (TRACEME
// leaves the tracee's real parent and ptrace-parent identical, so ordinary
// thread-group-wide wait eligibility applies) — but a subsequent ptrace
// request such as PTRACE_GETREGS does not: it is checked against that exact
// task, and fails with ESRCH from any other thread, even one in the same
// process. So the fork itself must happen on this Tracer's pinned thread too;
// see StartAndFollowChild.
//
// The pinned goroutine, and the OS thread it holds, live until Close is called:
// a Tracer that is simply dropped leaks both. Call Close once the Tracer has
// detached from everything it should release.
type Tracer struct {
	ch   chan func()
	quit chan struct{}
	once sync.Once
	pid  int

	// hold, if set before quit is closed, keeps the pinned thread alive until
	// that process has exited (see CloseWhenGone).
	hold int

	// tgid is the thread-group leader that threads belong to. They are only
	// meaningful while pid == tgid: SetTracee can point pid at another
	// process (a child that just exec'd), whose threads are not these.
	tgid    int
	threads []int        // the other seized threads of tgid, when Seize stopped a whole group
	held    []heldSignal // signals pulled off threads while we manipulated them; see RequeueSignals
	deaths  []Death      // exits seen while we manipulated threads; see TakeDeaths
	paused  pauses       // see pause.go

	// TrapWait bounds how long ContUntilTrap lets injected code run, StepWait a single
	// PTRACE_SINGLESTEP, and InterruptGrace how long to wait for a thread to stop after it
	// has been PTRACE_INTERRUPTed for overrunning. SeizeWait bounds how long Seize waits for
	// all the threads to stop. NewTracer sets them; only tests change them, before the
	// first call.
	TrapWait, StepWait, InterruptGrace, SeizeWait time.Duration

	// LeaveExit makes the Tracer leave the exit of its primary tracee for the process's
	// parent to collect. When the tracee is a child of this program, collecting it here
	// would take it from exec.Cmd.Wait. It is for a caller that does not use TakeDeaths.
	// Set it before the first call.
	LeaveExit bool
}

// Death is the exit of a process or thread, as wait4 reported it.
type Death struct {
	PID    int
	Status unix.WaitStatus
}

// heldSignal is a signal that was caught in a signal-delivery-stop while the
// Tracer was driving a thread, and suppressed so the thread could finish what
// the Tracer needed. It is re-sent later so the tracee still receives it.
type heldSignal struct {
	tid  int
	sig  unix.Signal
	info childInfo // what came with it; empty if the kernel did not tell
}

// NewTracer creates a Tracer with its pinned OS thread already running.
func NewTracer() *Tracer {
	t := &Tracer{
		ch: make(chan func()), quit: make(chan struct{}),
		TrapWait: 10 * time.Second, StepWait: 2 * time.Second, InterruptGrace: 2 * time.Second,
		SeizeWait: 10 * time.Second,
	}
	go t.loop(nil)
	return t
}

// loop serves the Tracer on a thread of its own until Close. It closes locked, if
// given, once it holds that thread.
func (t *Tracer) loop(locked chan<- struct{}) {
	runtime.LockOSThread()
	if unix.Gettid() == unix.Getpid() || threadHasChildren() {
		// Go cannot end the process's main thread: it parks it for good, and
		// anything still traced from it would stay traced. And a thread that has
		// started processes is told about them by wait4(-1), whoever they belong
		// to. Move to another thread, holding this one until the new goroutine has
		// its own.
		next := make(chan struct{})
		go t.loop(next)
		<-next
		runtime.UnlockOSThread()
		if locked != nil {
			close(locked)
		}
		return
	}
	if locked != nil {
		close(locked)
	}
	for {
		select {
		case fn := <-t.ch:
			fn()
		case <-t.quit:
			// Returning while locked terminates the thread, which is the point:
			// it must not be handed back to the scheduler still bound to ptrace
			// relationships it no longer serves.
			if t.hold != 0 {
				waitGone(t.hold)
			}
			return
		}
	}
}

// threadHasChildren reports whether the calling thread has a child process. Go reuses
// threads, so it can be one that any part of the program started.
func threadHasChildren() bool {
	for {
		err := unix.Waitid(unix.P_ALL, 0, nil, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT|unix.WNOTHREAD|unix.WALL, nil)
		if !errors.Is(err, unix.EINTR) {
			return !errors.Is(err, unix.ECHILD)
		}
	}
}

// Close stops the Tracer's pinned goroutine and releases its OS thread. It
// does not detach any tracee: do that first (Detach, InterruptDetach,
// DetachAll) for anything that should keep running. After Close every method
// returns ErrTracerClosed. Close is safe to call more than once.
func (t *Tracer) Close() {
	t.once.Do(func() { close(t.quit) })
}

// CloseWhenGone is Close for a Tracer whose pinned thread forked a child that
// must outlive the Tracer: the Tracer is closed at once (every method returns
// ErrTracerClosed), but its OS thread is kept until process pid has exited.
//
// That matters for PR_SET_PDEATHSIG. The signal is sent when the *thread* that
// created the child exits, not when the process does, and a child started with
// StartAndFollowChild was created on this Tracer's thread. Closing the Tracer
// normally ends that thread and so delivers the death signal to a child that
// the caller expects to keep running, right after its injection. The cost of
// holding the thread is one blocked OS thread for the child's lifetime, so use
// this only for a child that asked for a death signal.
func (t *Tracer) CloseWhenGone(pid int) {
	t.once.Do(func() {
		t.hold = pid
		close(t.quit)
	})
}

// waitGone blocks until process pid has terminated (a zombie counts as
// terminated). It uses a pidfd where the kernel has them (5.3+), and polls
// otherwise.
func waitGone(pid int) {
	if fd, err := unix.PidfdOpen(pid, 0); err == nil {
		defer unix.Close(fd)
		for {
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}} //nolint:gosec // an fd fits in int32
			if _, err := unix.Poll(fds, -1); err != unix.EINTR {
				return
			}
		}
	}
	for processRunning(pid) {
		time.Sleep(100 * time.Millisecond)
	}
}

// processRunning reports whether pid exists and is not a zombie.
func processRunning(pid int) bool {
	if unix.Kill(pid, 0) != nil {
		return false
	}
	return !exiting(pid)
}

// run sends fn to the pinned OS thread and blocks until it returns. It reports
// false, without running fn, if the Tracer has been closed.
func (t *Tracer) run(fn func()) bool {
	done := make(chan struct{})
	select {
	case t.ch <- func() { fn(); close(done) }:
		<-done
		return true
	case <-t.quit:
		return false
	}
}

// do runs fn on the pinned OS thread and returns its error, or ErrTracerClosed.
func (t *Tracer) do(fn func() error) error {
	var err error
	if !t.run(func() { err = fn() }) {
		return ErrTracerClosed
	}
	return err
}

// followChildLocked waits for pid's initial post-execve ptrace stop and
// records it as this Tracer's tracee. Must be called from the pinned thread
// (i.e. from within run) — see StartAndFollowChild.
func (t *Tracer) followChildLocked(pid int) error {
	var ws unix.WaitStatus
	if _, e := unix.Wait4(pid, &ws, 0, nil); e != nil {
		return fmt.Errorf("procmem: wait for ptrace child %d: %w", pid, e)
	}
	if !ws.Stopped() {
		if ws.Exited() {
			return fmt.Errorf("procmem: ptrace child %d exited (code %d) before stopping; check exec permissions and ptrace_scope", pid, ws.ExitStatus())
		}
		return fmt.Errorf("procmem: ptrace child %d did not stop as expected (status 0x%08x)", pid, uint32(ws))
	}
	t.pid = pid
	t.tgid = pid
	t.threads = nil
	return nil
}

// StartAndFollowChild starts cmd (which must already have SysProcAttr.Ptrace
// set) and waits for its initial post-execve ptrace stop, all on this
// Tracer's own pinned OS thread. The caller must not call cmd.Start() itself.
//
// This is the correct way to start a traced child: PTRACE_TRACEME ties the
// tracee's tracer to the exact thread that performed the fork, and every
// subsequent ptrace request this Tracer issues (GetRegs, PokeText, Cont, ...)
// must come from that same thread. Calling cmd.Start() separately, on
// whatever thread the caller's goroutine happens to be scheduled on, and only
// later creating a Tracer to follow the result, binds the fork to a different
// thread than the one that will drive those later requests — a mismatch that
// intermittently (not always) makes them fail with ESRCH, since it depends on
// whether the Go scheduler happens to reuse the same underlying OS thread.
func (t *Tracer) StartAndFollowChild(cmd *exec.Cmd) (int, error) {
	var pid int
	err := t.do(func() error {
		if startErr := cmd.Start(); startErr != nil {
			return startErr
		}
		pid = cmd.Process.Pid
		dbg(pid, "started %s on the tracer thread, waiting for its first stop", cmd.Path)
		return t.followChildLocked(pid)
	})
	return pid, err
}

// testAfterSeize, set by a test, runs between the two requests of seizeInterrupt.
var testAfterSeize func(tid int)

// seizeInterrupt attaches to one thread via PTRACE_SEIZE and asks it to stop. The stop is
// for waitInterrupt to collect. The error wraps ESRCH if the thread has exited.
func seizeInterrupt(tid int) error {
	if e := unix.PtraceSeize(tid); e != nil {
		if errors.Is(e, unix.EPERM) && exiting(tid) {
			e = unix.ESRCH
		}
		return fmt.Errorf("procmem: PTRACE_SEIZE pid %d: %w", tid, e)
	}
	if testAfterSeize != nil {
		testAfterSeize(tid)
	}
	if e := unix.PtraceInterrupt(tid); e != nil {
		unix.PtraceDetach(tid) //nolint:errcheck
		return fmt.Errorf("procmem: PTRACE_INTERRUPT after SEIZE pid %d: %w", tid, e)
	}
	return nil
}

// waitInterrupt waits until deadline for a thread to make the stop that seizeInterrupt
// asked for. The error wraps ESRCH if the thread exits instead; that exit is collected if
// reap is set, and otherwise left for the parent of the process.
//
// A signal can reach the thread first, and stop it on the way to being delivered. Detaching
// from that stop would lose the signal, so the thread has to go on with it and be stopped
// again. It must not get as far as the signal's handler: that would return to where the
// thread was, which can be inside the code that the caller is about to rewrite. With the
// signal blocked, the kernel makes it pending again, and it arrives after the detach.
//
// The signals in synchronous are the exception. The kernel raises them for what the thread
// has just done, and blocking them would lose the handler or the process (see
// blockSignals). So the thread goes on into the handler, and stops at its start. It has its
// own signal mask by then, because the kernel puts back, when the handler ends, the one
// that it had at the beginning. One that is still waiting when the thread stops goes the
// same way, or it would arrive as soon as the Tracer drives the thread.
//
// A thread that had to go on gets grace to stop, even past the deadline: other threads can
// have used up the time, and its signal mask can only be put back while it is stopped.
func waitInterrupt(tid int, reap bool, deadline time.Time, grace time.Duration) error {
	var restore func()
	unblock := func() {
		if restore != nil {
			restore()
			restore = nil
		}
	}
	defer unblock()
	goOn := func(sig int) {
		unix.PtraceCont(tid, sig) //nolint:errcheck // if the thread is gone, the next wait says so
		if end := time.Now().Add(grace); end.After(deadline) {
			deadline = end
		}
	}
	seizeBy := deadline
	pause := 50 * time.Microsecond
	for {
		ws, ok, err := pollStatus(tid, reap)
		switch {
		case errors.Is(err, unix.ECHILD):
			return fmt.Errorf("procmem: pid %d exited while attaching: %w", tid, unix.ESRCH)
		case err != nil:
			return fmt.Errorf("procmem: wait after SEIZE+INTERRUPT pid %d: %w", tid, err)
		case !ok:
			if time.Now().After(deadline) {
				return fmt.Errorf("procmem: thread %d did not stop in time (%s)", tid, procState(tid))
			}
			time.Sleep(pause)
			pause = min(2*pause, time.Millisecond)
		case !ws.Stopped():
			return fmt.Errorf("procmem: pid %d exited while attaching: %w", tid, unix.ESRCH)
		case int(ws)>>16 == unix.PTRACE_EVENT_STOP:
			if !synchronousWaits(tid) || time.Now().After(seizeBy) {
				return nil
			}
			goOn(0) // no further than the stop for that signal
		default:
			sig := 0
			if int(ws)>>16 == 0 {
				sig = int(ws.StopSignal())
			}
			if signalSet(unix.Signal(sig))&synchronous != 0 {
				dbg(tid, "signal %d arrived while attaching: letting its handler start", sig)
				unblock()
			} else {
				dbg(tid, "signal %d arrived while attaching: leaving it for later", sig)
				if restore == nil {
					restore = blockSignals(tid)
				}
			}
			unix.PtraceInterrupt(tid) //nolint:errcheck // as for goOn
			goOn(sig)
		}
	}
}

// childInfo is the part of a siginfo_t that waitid fills in, on a 64-bit system.
type childInfo struct {
	signo, errno, code, _ int32
	pid                   int32
	uid                   uint32
	status                int32
	_                     [100]byte
}

// sysSeccomp is the code of the SIGSYS that a seccomp filter raises. childInfo.status is
// then the number of the system call.
const sysSeccomp = 1

// signalInfo returns what came with the signal that a tracee has stopped for. It is empty if
// the kernel does not tell.
func signalInfo(tid int) childInfo {
	var info childInfo
	if _, _, e := unix.Syscall6(unix.SYS_PTRACE, unix.PTRACE_GETSIGINFO, uintptr(tid), 0, uintptr(unsafe.Pointer(&info)), 0, 0); e != 0 {
		return childInfo{}
	}
	return info
}

// send sends a held signal again, as much as possible as it came: to the thread or to the
// whole process, and with the value of sigqueue. Only for kill and tgkill does the kernel
// insist on naming this process as the sender.
func (h heldSignal) send() {
	const siTkill = -6 // the code of a signal that tgkill sent
	// Not Tracer.tgid: the thread is in another process when SetTracee chose that one, and
	// the kernel then refuses the signal.
	tgid := ThreadGroup(h.tid)
	info := h.info
	switch {
	case h.sig == unix.SIGSTOP, info.signo == 0, info.code > 0, info.code == siTkill:
		unix.Tgkill(tgid, h.tid, h.sig) //nolint:errcheck // the thread can have ended
	case info.code == 0:
		unix.Kill(tgid, h.sig) //nolint:errcheck
	default:
		unix.Syscall(unix.SYS_RT_SIGQUEUEINFO, uintptr(tgid), uintptr(h.sig), uintptr(unsafe.Pointer(&info))) //nolint:errcheck
	}
}

// isTrap reports whether a SIGTRAP came from an instruction, a step or a system call stop, and
// was not sent by a process.
func (i childInfo) isTrap() bool {
	return i.code > 0 || i.code == 0 && i.pid == 0 // the second is for some steps, and if the kernel does not tell
}

// The values of childInfo.code for a process that has ended.
const (
	cldExited = 1
	cldKilled = 2
	cldDumped = 3
)

// pollStatus returns the next wait status of a tracee, and ok=false if there is none yet.
// The kernel reports each status once, except that without reap an exit is only looked at:
// it stays for the parent of the process, who may be another part of this program.
func pollStatus(tid int, reap bool) (ws unix.WaitStatus, ok bool, err error) {
	if reap {
		p, err := unix.Wait4(tid, &ws, unix.WNOHANG|unix.WALL, nil)
		return ws, err == nil && p == tid, ignoreEINTR(err)
	}
	// Two requests, so that a tracee that dies in between is not collected by the first.
	var info childInfo
	waitid := func(options int) error {
		info = childInfo{}
		return ignoreEINTR(unix.Waitid(unix.P_PID, tid, (*unix.Siginfo)(unsafe.Pointer(&info)), options|unix.WNOHANG|unix.WALL, nil))
	}
	// ECHILD can mean that it has exited. The second request tells.
	if err := waitid(unix.WSTOPPED); err != nil && !errors.Is(err, unix.ECHILD) {
		return 0, false, err
	}
	if info.signo != 0 {
		return unix.WaitStatus(info.status<<8 | 0x7f), true, nil //nolint:gosec // the kernel's own encoding of a stop
	}
	if err := waitid(unix.WEXITED | unix.WNOWAIT); err != nil || info.signo == 0 {
		return 0, false, err
	}
	switch info.code {
	case cldExited:
		return unix.WaitStatus(info.status << 8), true, nil //nolint:gosec
	case cldKilled:
		return unix.WaitStatus(info.status), true, nil //nolint:gosec
	case cldDumped:
		return unix.WaitStatus(info.status | 0x80), true, nil //nolint:gosec
	}
	return 0, false, nil // a stop made since: the next call collects it
}

func ignoreEINTR(err error) error {
	if errors.Is(err, unix.EINTR) {
		return nil
	}
	return err
}

// seizeStopAll seizes tids and brings them all to a ptrace stop, returning the ones that
// stopped. Every thread is interrupted before any is waited for, so the wait is for
// the slowest thread to be scheduled, not for the sum of all of them: stopping one
// at a time took about 10 ms per thread on an idle 24-CPU machine and over a second
// per thread when the process's threads were spinning on one CPU (a 200-thread attach
// took two minutes). A thread that exits while this runs is skipped. On error the
// threads that did stop are still returned, so the caller can release them.
func seizeStopAll(tids []int, deadline time.Time, grace time.Duration) (stopped []int, err error) {
	var pending []int
	for _, tid := range tids {
		if e := seizeInterrupt(tid); errors.Is(e, unix.ESRCH) {
			continue // exited since it was listed
		} else if e != nil {
			err = e
			break
		}
		pending = append(pending, tid)
	}
	// Whatever happened above, every thread that was interrupted must be waited for:
	// until it has stopped it cannot be detached. The exit of a thread, unlike that of
	// the process, has nobody else to collect it.
	for _, tid := range pending {
		if e := waitInterrupt(tid, true, deadline, grace); e == nil {
			stopped = append(stopped, tid)
		} else if err == nil && !errors.Is(e, unix.ESRCH) {
			err = e
		}
	}
	return stopped, err
}

// exiting reports whether a process or thread has exited, whether or not it has been cleaned
// up yet. The kernel refuses to attach to one that has not with EPERM.
func exiting(tid int) bool {
	state := statusField(tid, "State")
	return state == "" || state[0] == 'Z' || state[0] == 'X'
}

// statusField returns one field of /proc/<tid>/status, or "" if it cannot be read.
func statusField(tid int, name string) string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(tid) + "/status")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, name+":"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// signalPending reports whether a signal waits to be delivered to a thread. field says where
// to look: "SigPnd" is for signals sent to the thread, "ShdPnd" for those sent to its process.
func signalPending(tid int, field string, sig unix.Signal) bool {
	return statusSignals(tid, field)&signalSet(sig) != 0
}

// statusSignals returns a set of signals from /proc/<tid>/status, empty if it cannot be read.
func statusSignals(tid int, field string) uint64 {
	set, _ := strconv.ParseUint(statusField(tid, field), 16, 64) //nolint:errcheck // 0 then
	return set
}

// signalSet returns signals as the kernel writes a set of them.
func signalSet(sigs ...unix.Signal) (set uint64) {
	for _, sig := range sigs {
		if sig > 0 {
			set |= 1 << (uint(sig) - 1)
		}
	}
	return set
}

// synchronous are the signals that the kernel raises for an instruction or a system call of
// the thread itself, and delivers before any other.
var synchronous = signalSet(unix.SIGSEGV, unix.SIGBUS, unix.SIGILL, unix.SIGFPE, unix.SIGTRAP, unix.SIGSYS)

// synchronousWaits reports whether one of those is the next thing that happens to a stopped
// thread when it goes on.
func synchronousWaits(tid int) bool {
	waiting := statusSignals(tid, "SigPnd") & synchronous
	return waiting != 0 && waiting&^statusSignals(tid, "SigBlk") != 0
}

// anyThreadRuns reports whether a process of which the first thread has exited has others
// that go on. When the whole process is on its way out they follow at once, so it gives
// them a moment.
func anyThreadRuns(pid int) bool {
	for deadline := time.Now().Add(500 * time.Millisecond); ; time.Sleep(time.Millisecond) {
		tids, _ := listThreads(pid)
		if !slices.ContainsFunc(tids, func(tid int) bool { return !exiting(tid) }) {
			return false
		}
		if time.Now().After(deadline) {
			return true
		}
	}
}

// listThreads returns the thread ids of the thread group led by pid.
func listThreads(pid int) ([]int, error) {
	entries, err := os.ReadDir("/proc/" + strconv.Itoa(pid) + "/task")
	if err != nil {
		return nil, err
	}
	tids := make([]int, 0, len(entries))
	for _, e := range entries {
		if tid, err := strconv.Atoi(e.Name()); err == nil {
			tids = append(tids, tid)
		}
	}
	return tids, nil
}

// Seize attaches to pid via PTRACE_SEIZE and immediately stops it with
// PTRACE_INTERRUPT. Unlike PTRACE_ATTACH, SEIZE does not deliver
// SIGSTOP to the tracee's thread group, avoiding group-stop races during
// subsequent ptrace operations. PTRACE_INTERRUPT works reliably on
// SEIZE-attached processes, which makes InterruptDetach safe to call even
// while the tracee is running.
//
// A ptrace attachment covers one thread, so Seize stops the whole thread group:
// pid itself, which stays the Tracer's primary tracee, and every other thread
// in /proc/<pid>/task. It rescans until a pass finds no thread it has not
// already stopped, because a running thread can clone before it is stopped
// itself. Without this, the threads left running can execute code the caller
// is about to rewrite. Release them with Detach (or ReleaseThreads to keep
// only the leader attached).
//
// The error wraps ESRCH if the process has exited, even if its parent has not collected it
// yet, or does so meanwhile. That exit is left for the parent. A thread that does not stop
// within SeizeWait is an error too: one that waits for a disk, or for the program it has
// just started with vfork, cannot be stopped. Closing the Tracer then lets go of it.
func (t *Tracer) Seize(pid int) error {
	return t.do(func() error {
		deadline := time.Now().Add(t.SeizeWait)
		err := seizeInterrupt(pid)
		if err == nil {
			err = waitInterrupt(pid, false, deadline, t.InterruptGrace)
		}
		if errors.Is(err, unix.ESRCH) && anyThreadRuns(pid) {
			return fmt.Errorf("procmem: the main thread of %d has exited and others still run; that cannot be attached to: %w", pid, unix.EPERM)
		}
		if err != nil {
			return err
		}
		t.pid = pid
		t.tgid = pid
		t.threads = nil
		t.held = nil

		seized := map[int]bool{pid: true}
		for {
			tids, err := listThreads(pid)
			if err != nil {
				t.releaseThreadsLocked()
				unix.PtraceDetach(pid) //nolint:errcheck
				return fmt.Errorf("procmem: listing threads of %d: %w", pid, err)
			}
			var fresh []int
			for _, tid := range tids {
				if !seized[tid] {
					seized[tid] = true
					fresh = append(fresh, tid)
				}
			}
			if len(fresh) == 0 {
				dbg(pid, "seized the thread group: %d thread(s) stopped", 1+len(t.threads))
				return nil
			}
			stopped, err := seizeStopAll(fresh, deadline, t.InterruptGrace)
			t.threads = append(t.threads, stopped...)
			if err != nil {
				t.releaseThreadsLocked()
				unix.PtraceDetach(pid) //nolint:errcheck
				return err
			}
		}
	})
}

// releaseThreadsLocked detaches every seized thread other than the leader,
// which resumes them. Must run on the pinned thread.
func (t *Tracer) releaseThreadsLocked() {
	for _, tid := range t.threads {
		unix.PtraceDetach(tid) //nolint:errcheck
	}
	t.threads = nil
}

// ReleaseThreads detaches every thread Seize stopped except the primary
// tracee, which resumes them. Use it once the whole group no longer needs to
// stay stopped but the leader still has to remain attached.
func (t *Tracer) ReleaseThreads() error {
	return t.do(func() error {
		t.releaseThreadsLocked()
		return nil
	})
}

// KeepThreads sets ptrace options on every thread Seize stopped except the primary
// tracee and resumes them, still attached. It returns their ids: from here on their stops
// are the caller's to collect, and they are the caller's to detach.
func (t *Tracer) KeepThreads(opts int) (tids []int, err error) {
	err = t.do(func() error {
		for _, tid := range t.threads {
			e := unix.PtraceSetOptions(tid, opts)
			if e == nil {
				e = unix.PtraceCont(tid, 0)
			}
			if e != nil && !isNoProcess(e) {
				return fmt.Errorf("procmem: keeping thread %d: %w", tid, e)
			}
			tids = append(tids, tid) // one that was killed still has its exit to report
		}
		t.threads = nil
		return nil
	})
	return tids, err
}

// stoppedLocked lists the stopped threads that belong to the primary tracee.
func (t *Tracer) stoppedLocked() []int {
	out := []int{t.pid}
	if t.pid == t.tgid {
		out = append(out, t.threads...)
	}
	return out
}

// Detach calls PTRACE_DETACH, allowing the tracee to resume. Threads stopped by
// Seize resume too, and any signals held back meanwhile are re-sent first.
func (t *Tracer) Detach() error {
	return t.do(func() error {
		t.requeueLocked()
		t.releaseThreadsLocked()
		dbg(t.pid, "detaching (PTRACE_DETACH)")
		if e := unix.PtraceDetach(t.pid); e != nil {
			return fmt.Errorf("procmem: PTRACE_DETACH pid %d: %w", t.pid, e)
		}
		t.pid = 0
		return nil
	})
}

// GetRegs reads the tracee's general-purpose registers.
func (t *Tracer) GetRegs() (*unix.PtraceRegs, error) {
	var regs unix.PtraceRegs
	err := t.do(func() error {
		if e := unix.PtraceGetRegs(t.pid, &regs); e != nil {
			return fmt.Errorf("procmem: PTRACE_GETREGS: %w", e)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &regs, nil
}

// SetRegs writes the tracee's general-purpose registers.
func (t *Tracer) SetRegs(r *unix.PtraceRegs) error {
	return t.do(func() error {
		if e := unix.PtraceSetRegs(t.pid, r); e != nil {
			return fmt.Errorf("procmem: PTRACE_SETREGS: %w", e)
		}
		return nil
	})
}

// Cont resumes the tracee. sig is forwarded as a signal (0 for none).
func (t *Tracer) Cont(sig int) error {
	return t.do(func() error {
		if e := unix.PtraceCont(t.pid, sig); e != nil {
			return fmt.Errorf("procmem: PTRACE_CONT: %w", e)
		}
		return nil
	})
}

// errStopTimeout is returned when a thread driven by the Tracer does not stop
// when it should, typically because the instruction it was resumed over is a
// blocking system call.
var errStopTimeout = errors.New("procmem: thread did not stop in time")

// waitStopBounded waits for tid's next wait status, giving up after d. A tracee
// that overruns is interrupted and given grace to stop, so that it ends up stopped rather
// than running on with nobody watching it, and errStopTimeout is returned.
// reap is as for pollStatus.
func waitStopBounded(tid int, reap bool, d, grace time.Duration) (unix.WaitStatus, error) {
	deadline := time.Now().Add(d)
	for {
		ws, ok, err := pollStatus(tid, reap)
		if err != nil || ok {
			return ws, err
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Microsecond)
	}
	unix.PtraceInterrupt(tid) //nolint:errcheck
	deadline = time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if ws, ok, err := pollStatus(tid, reap); err == nil && ok {
			if ws.Exited() || ws.Signaled() {
				return ws, nil // it did not overrun: it died
			}
			break
		}
		time.Sleep(time.Millisecond)
	}
	return 0, errStopTimeout
}

// waitDriven is waitStopBounded for a thread that the Tracer is driving. The kernel
// reports an exit once, so one that is seen here is kept for TakeDeaths.
func (t *Tracer) waitDriven(tid int, d time.Duration) (unix.WaitStatus, error) {
	reap := !t.LeaveExit || tid != t.pid
	ws, err := waitStopBounded(tid, reap, d, t.InterruptGrace)
	if err == nil && reap && (ws.Exited() || ws.Signaled()) {
		t.deaths = append(t.deaths, Death{tid, ws})
	}
	return ws, err
}

// TakeDeaths returns the exits seen since the last call while ContUntilTrap or StepOutOf
// drove a thread. No later wait reports them again, so a caller that follows the process
// has to deal with them as if a wait of its own had returned them.
func (t *Tracer) TakeDeaths() []Death {
	var deaths []Death
	t.run(func() { deaths, t.deaths = t.deaths, nil })
	return deaths
}

// blockSignals keeps signals away from a stopped thread while the Tracer drives it, and
// returns what puts its signal mask back. A signal that arrives meanwhile stays pending in
// the kernel, and is delivered afterwards with everything that came with it: who sent it,
// how, and the value of sigqueue. Holding it and sending it again would lose that, which
// glibc looks at in setuid, pthread_cancel and timers, for one.
//
// The faults are left as they are: the kernel ends a process that blocks a fault of its own.
// SIGTRAP and SIGSYS are how driven code reports back. They get through even if the program
// blocks them, because the kernel takes the program's handler away when it has to raise one
// that is blocked. SIGSTOP cannot be blocked. So callers still have to hold what arrives (see
// heldSignal). They also do if this fails, as it can under an emulated kernel.
//
// For a thread that waits with a mask of its own (ppoll, sigsuspend) the kernel gives the
// mask it has outside of that call. Putting that back is right: the call starts again when
// the thread goes on, and sets its own once more.
func blockSignals(tid int) (restore func()) {
	var mask uint64
	if ptraceSigmask(unix.PTRACE_GETSIGMASK, tid, &mask) != nil {
		return func() {}
	}
	blocked := (mask | ^synchronous) &^ signalSet(unix.SIGTRAP, unix.SIGSYS)
	if ptraceSigmask(unix.PTRACE_SETSIGMASK, tid, &blocked) != nil {
		return func() {}
	}
	return func() { ptraceSigmask(unix.PTRACE_SETSIGMASK, tid, &mask) } //nolint:errcheck // it fails if the thread is gone
}

func ptraceSigmask(request, tid int, mask *uint64) error {
	_, _, e := unix.Syscall6(unix.SYS_PTRACE, uintptr(request), uintptr(tid), unsafe.Sizeof(*mask), uintptr(unsafe.Pointer(mask)), 0, 0)
	if e != 0 {
		return e
	}
	return nil
}

// maxTrapSignals bounds how many unrelated signals ContUntilTrap will absorb
// while waiting for the SIGTRAP it is after, so a tracee stuck re-raising a
// fault cannot spin it forever.
const maxTrapSignals = 64

// ContUntilTrap resumes the primary tracee and waits for it to stop on a
// SIGTRAP, the way an int3 the caller planted reports itself. Other signals (the
// Go runtime's SIGURG preemption, SIGCHLD, a timer) stay pending until then. One
// that arrives all the same is suppressed so the tracee can reach the trap, and
// held to be re-sent by RequeueSignals or Detach so it is not lost. Faults that would only
// repeat (SIGSEGV, SIGBUS, SIGILL, SIGFPE), a system call that the program's seccomp filter
// does not allow, and the tracee dying are errors.
func (t *Tracer) ContUntilTrap() error {
	return t.do(func() error {
		defer blockSignals(t.pid)()
		for i := 0; i < maxTrapSignals; i++ {
			if e := unix.PtraceCont(t.pid, 0); e != nil {
				return fmt.Errorf("procmem: PTRACE_CONT: %w", e)
			}
			ws, e := t.waitDriven(t.pid, t.TrapWait)
			if e != nil {
				return fmt.Errorf("procmem: waiting for tracee %d to reach the trap: %w", t.pid, e)
			}
			switch {
			case ws.Exited() || ws.Signaled():
				return fmt.Errorf("procmem: tracee %d died while running injected code (status 0x%08x)", t.pid, uint32(ws))
			case !ws.Stopped():
				return fmt.Errorf("procmem: unexpected wait status 0x%08x for pid %d", uint32(ws), t.pid)
			}
			sig := ws.StopSignal()
			if event := int(ws) >> 16; event != 0 {
				continue // a ptrace event stop (e.g. PTRACE_EVENT_STOP): just keep going
			}
			info := signalInfo(t.pid)
			switch {
			case sig == unix.SIGTRAP && t.atTrapLocked():
				if !info.isTrap() {
					// A thread has room for one waiting SIGTRAP. One that was sent just
					// before the trap stands for both.
					t.held = append(t.held, heldSignal{t.pid, sig, info})
				}
				return nil
			case sig == unix.SIGTRAP && info.code > 0:
				continue // left over from an earlier step: nothing in the program expects it
			case sig == unix.SIGSYS && info.code == sysSeccomp:
				if info.status == -1 {
					continue // the call that SettleSyscallRestart cancelled
				}
				return fmt.Errorf("procmem: tracee %d has a seccomp filter that does not allow system call %d", t.pid, info.status)
			case sig == unix.SIGSEGV, sig == unix.SIGBUS, sig == unix.SIGILL, sig == unix.SIGFPE:
				return fmt.Errorf("procmem: tracee %d took %v while running injected code", t.pid, sig)
			default:
				t.held = append(t.held, heldSignal{t.pid, sig, info})
			}
		}
		return fmt.Errorf("procmem: tracee %d took more than %d unrelated signals before reaching the trap", t.pid, maxTrapSignals)
	})
}

// atTrapLocked reports whether the primary tracee has just run into a trap instruction. Who
// sent a SIGTRAP does not tell: see ContUntilTrap, and one that is sent from outside the PID
// namespace of the program has no sender, like some of the kernel's own.
func (t *Tracer) atTrapLocked() bool {
	var regs unix.PtraceRegs
	if unix.PtraceGetRegs(t.pid, &regs) != nil {
		return false
	}
	insn := make([]byte, len(trapInsn))
	_, err := ReadMem(t.pid, instructionPointer(&regs)-trapAdvance, insn)
	return err == nil && bytes.Equal(insn, trapInsn)
}

// AddrRange is the half-open address interval [Start, End).
type AddrRange struct{ Start, End uintptr }

func inAny(ranges []AddrRange, addr uintptr) bool {
	for _, r := range ranges {
		if addr >= r.Start && addr < r.End {
			return true
		}
	}
	return false
}

// maxStepsOutOf bounds how far StepOutOf will walk one thread.
const maxStepsOutOf = 256

// StepOutOf single-steps every stopped thread whose instruction pointer lies
// inside one of ranges until it is outside them all. Call it before rewriting
// code those threads might be in the middle of: a thread resumed with its
// instruction pointer inside bytes that changed under it would decode garbage.
// Signals wait, as for ContUntilTrap.
func (t *Tracer) StepOutOf(ranges ...AddrRange) error {
	return t.do(func() error {
		for _, tid := range t.stoppedLocked() {
			if err := t.stepOutOfLocked(tid, ranges); err != nil {
				return err
			}
		}
		return nil
	})
}

func (t *Tracer) stepOutOfLocked(tid int, ranges []AddrRange) error {
	for i := 0; i < maxStepsOutOf; i++ {
		var regs unix.PtraceRegs
		if e := unix.PtraceGetRegs(tid, &regs); e != nil {
			if errors.Is(e, unix.ESRCH) && tid != t.pid {
				return nil // a secondary thread exited: nothing left to protect
			}
			return fmt.Errorf("procmem: PTRACE_GETREGS thread %d: %w", tid, e)
		}
		if !inAny(ranges, instructionPointer(&regs)) {
			return nil
		}
		if i == 0 {
			defer blockSignals(tid)()
		}
		if e := unix.PtraceSingleStep(tid); e != nil {
			return fmt.Errorf("procmem: PTRACE_SINGLESTEP thread %d: %w", tid, e)
		}
		ws, e := t.waitDriven(tid, t.StepWait)
		if e != nil {
			if errors.Is(e, errStopTimeout) {
				t.dropStepTrap(tid)
			}
			return fmt.Errorf("procmem: stepping thread %d out of the patch range: %w", tid, e)
		}
		switch {
		case ws.Exited() || ws.Signaled():
			if tid == t.pid {
				return fmt.Errorf("procmem: tracee %d died while being stepped out of a patch range: %w", tid, unix.ESRCH)
			}
			return nil
		case !ws.Stopped():
			return fmt.Errorf("procmem: unexpected wait status 0x%08x for thread %d", uint32(ws), tid)
		}
		if int(ws)>>16 == 0 && (ws.StopSignal() != unix.SIGTRAP || !signalInfo(tid).isTrap()) {
			// A signal-delivery-stop: the instruction has not run yet. Suppress the
			// signal (the next step resumes with none) and hold it for later.
			t.held = append(t.held, heldSignal{tid, ws.StopSignal(), signalInfo(tid)})
		}
	}
	return fmt.Errorf("procmem: thread %d did not leave the patch range after %d steps", tid, maxStepsOutOf)
}

// dropStepTrap takes away the SIGTRAP of a step that was given up on. Interrupting the
// thread ends the system call it was blocked in, and with that the step, so the trap is
// pending while the thread is stopped for the interruption. Nothing in the program expects
// it: delivered after a detach, it would kill the process.
func (t *Tracer) dropStepTrap(tid int) {
	for i := 0; i < maxTrapSignals && signalPending(tid, "SigPnd", unix.SIGTRAP); i++ {
		// A pending signal is taken before the thread returns to user code, so this
		// runs none of the program's instructions.
		if unix.PtraceCont(tid, 0) != nil {
			return
		}
		ws, err := t.waitDriven(tid, t.StepWait)
		if err != nil || !ws.Stopped() {
			return
		}
		if sig := ws.StopSignal(); int(ws)>>16 == 0 && sig != unix.SIGTRAP {
			t.held = append(t.held, heldSignal{tid, sig, signalInfo(tid)})
		}
	}
}

// RequeueSignals re-sends every signal that ContUntilTrap or
// StepOutOf suppressed so the tracee still receives it once it resumes.
func (t *Tracer) RequeueSignals() error {
	return t.do(func() error {
		t.requeueLocked()
		return nil
	})
}

func (t *Tracer) requeueLocked() {
	for _, h := range t.held {
		// A SIGCONT that waits came after the SIGSTOP, or that would have taken it away.
		// The kernel does the same the other way round, and the program would stay stopped.
		if h.sig == unix.SIGSTOP && (signalPending(h.tid, "SigPnd", unix.SIGCONT) || signalPending(h.tid, "ShdPnd", unix.SIGCONT)) {
			continue
		}
		h.send()
	}
	t.held = nil
}

// PokeText writes buf into the tracee's address space using PTRACE_POKETEXT.
// Unlike WriteMem, this is permitted on read-only-but-executable pages (e.g. the
// vDSO), which is how debuggers set breakpoints and how we patch clock_gettime.
// Requires an active ptrace attachment.
func (t *Tracer) PokeText(addr uintptr, buf []byte) error {
	return t.do(func() error {
		if _, e := unix.PtracePokeText(t.pid, addr, buf); e != nil {
			return fmt.Errorf("procmem: PTRACE_POKETEXT at 0x%x: %w", addr, e)
		}
		return nil
	})
}

// SetTracee changes the PID that Tracer methods (GetRegs, SetRegs, PokeText,
// Cont, Wait) operate on. Used when temporarily injecting into a process other
// than the primary tracee (e.g. a child that just exec'd). The caller is
// responsible for restoring the original PID when done.
func (t *Tracer) SetTracee(pid int) {
	t.run(func() { t.pid = pid })
}

// SetOptions sets PTRACE_O_* options on the current tracee.
// Must be called while the tracee is ptrace-stopped.
func (t *Tracer) SetOptions(opts int) error {
	return t.do(func() error {
		if e := unix.PtraceSetOptions(t.pid, opts); e != nil {
			return fmt.Errorf("procmem: PTRACE_SETOPTIONS pid %d: %w", t.pid, e)
		}
		return nil
	})
}

// WaitAnyNonBlocking checks for a stop event from any traced child without
// blocking. Returns pid=0 if no events are pending, or syscall.ECHILD if
// there are no traced children.
//
// Uses WNOTHREAD to restrict reaping to tracees of this Tracer's own pinned
// OS thread. Without it, wait4(-1, ...) reaps children across every thread in
// the calling thread group by default (Linux only skips other threads when
// __WNOTHREAD is set) — so when a process hosts multiple independent Tracers
// concurrently (e.g. one ChildTracker per process added to a faketime
// Session), one Tracer's wait4 can steal a ptrace-stop that actually belongs
// to a different Tracer's tracee. The stealing Tracer doesn't recognize the
// pid, its PTRACE_CONT fallback fails silently with ESRCH (ptrace ops are
// still correctly restricted to the registered tracer thread), and the
// rightful owner never observes the event again — leaving that tracee
// permanently ptrace-stopped. This was observed as sessions with many
// concurrently tracked process trees (e.g. Postgres, Redpanda, and a mix of
// Go/Python services all under one Session) silently hanging.
//
// Also passes WUNTRACED, WCONTINUED, and WALL/__WALL: heavily multi-threaded
// tracees (e.g. Redpanda's Seastar reactor, one thread per shard) rely on
// wait4 reporting stop/continue transitions for clone-created threads, not
// just SIGCHLD-signaling children — the default filtering otherwise applied
// to non-ptrace waits.
func (t *Tracer) WaitAnyNonBlocking() (int, unix.WaitStatus, error) {
	var ws unix.WaitStatus
	var pid int
	err := t.do(func() error {
		p, e := unix.Wait4(-1, &ws, unix.WNOHANG|unix.WNOTHREAD|unix.WUNTRACED|unix.WCONTINUED|unix.WALL, nil)
		if e != nil {
			return fmt.Errorf("procmem: wait4(-1, WNOHANG|WNOTHREAD): %w", e)
		}
		pid = p
		return nil
	})
	return pid, ws, err
}

// DetachUnannounced lets go of every tracee the Tracer still has, and is for use after
// DetachAll once the process the Tracer started has exited. What is left then are new
// processes whose creation was never reported, because the thread that started them was
// killed first. Each is about to make its first stop, or has made it.
func (t *Tracer) DetachUnannounced() error {
	return t.do(func() error {
		deadline := time.Now().Add(stopWait)
		var err error
		for {
			var ws unix.WaitStatus
			pid, e := unix.Wait4(-1, &ws, unix.WNOHANG|unix.WNOTHREAD|unix.WALL, nil)
			switch {
			case errors.Is(e, unix.EINTR):
			case e != nil:
				return err // ECHILD: nothing is left
			case pid == 0:
				if time.Now().After(deadline) {
					return errors.Join(err, errors.New("procmem: a new process did not make its first stop in time"))
				}
				time.Sleep(time.Millisecond)
			case ws.Stopped() && ws.StopSignal() == unix.SIGSTOP:
				err = errors.Join(err, detachErr(ptraceDetachSig(pid, 0)))
			case ws.Stopped():
				sig := 0
				if ws.StopSignal() != unix.SIGTRAP {
					sig = int(ws.StopSignal())
				}
				unix.PtraceCont(pid, sig) //nolint:errcheck
				err = errors.Join(err, detachAllOf([]int{pid}))
			}
		}
	})
}

// WaitAny is WaitAnyNonBlocking, but blocks until there is an event. The Tracer can do
// nothing else meanwhile, so it suits a caller that only reacts to events.
func (t *Tracer) WaitAny() (int, unix.WaitStatus, error) {
	var ws unix.WaitStatus
	var pid int
	err := t.do(func() error {
		for {
			p, e := unix.Wait4(-1, &ws, unix.WNOTHREAD|unix.WCONTINUED|unix.WALL, nil)
			if errors.Is(e, unix.EINTR) {
				continue
			}
			if e != nil {
				return fmt.Errorf("procmem: wait4(-1, WNOTHREAD): %w", e)
			}
			pid = p
			return nil
		}
	})
	return pid, ws, err
}

// GetEventMsgPID retrieves the ptrace event message from an arbitrary
// ptrace-stopped PID. After PTRACE_EVENT_FORK or PTRACE_EVENT_VFORK,
// this returns the newly created child's PID.
func (t *Tracer) GetEventMsgPID(pid int) (uint, error) {
	var msg uint
	err := t.do(func() error {
		m, e := unix.PtraceGetEventMsg(pid)
		if e != nil {
			return fmt.Errorf("procmem: PTRACE_GETEVENTMSG pid %d: %w", pid, e)
		}
		msg = m
		return nil
	})
	return msg, err
}

// ContPID resumes an arbitrary ptrace-stopped PID on the pinned OS thread.
// sig is forwarded to the resumed process (0 for no signal).
func (t *Tracer) ContPID(pid, sig int) error {
	return t.do(func() error {
		if e := unix.PtraceCont(pid, sig); e != nil {
			return fmt.Errorf("procmem: PTRACE_CONT pid %d: %w", pid, e)
		}
		return nil
	})
}

// needsSigstopFallback reports whether a failed PTRACE_INTERRUPT means the
// tracee was attached with PTRACE_ATTACH or PTRACE_TRACEME rather than
// PTRACE_SEIZE (EIO), the one case where SIGSTOP is the right way to stop it.
// Any other error, ESRCH above all, means the process is gone or is not ours;
// signalling that pid could stop an unrelated process that reused it.
func needsSigstopFallback(err error) bool {
	return errors.Is(err, unix.EIO)
}

// stopWait bounds how long detachAllOf waits for a tracee to reach a stop it can be
// detached from, so a tracee that never gets there cannot hang the caller.
const stopWait = 2 * time.Second

// ptraceDetachSig detaches from pid, delivering sig to it as it goes (0 for none).
func ptraceDetachSig(pid, sig int) error {
	if _, _, e := unix.Syscall6(unix.SYS_PTRACE, unix.PTRACE_DETACH, uintptr(pid), 0, uintptr(sig), 0, 0); e != 0 { //nolint:gosec // pid and sig are small non-negative ints
		return e
	}
	return nil
}

// detachTarget is one tracee being brought to a stop and detached by detachAllOf.
type detachTarget struct {
	pid   int
	asked bool // the request to stop has been sent
	// signalled means that request was a real SIGSTOP, which may still be pending
	// when a different stop is collected.
	signalled bool
	done      bool
}

// sigstopPending reports whether a SIGSTOP is queued for pid and not yet delivered,
// to the thread or to its process.
func sigstopPending(pid int) bool {
	return signalPending(pid, "SigPnd", unix.SIGSTOP) || signalPending(pid, "ShdPnd", unix.SIGSTOP)
}

// ThreadGroup returns the pid of the process that thread tid belongs to, or tid itself
// if that cannot be read.
func ThreadGroup(tid int) int {
	if tgid, err := strconv.Atoi(statusField(tid, "Tgid")); err == nil {
		return tgid
	}
	return tid
}

// stepDetach makes one non-blocking attempt to stop and detach t.pid, and reports
// whether it is finished with (detached, or gone). Any child the tracee forks (already
// attached to us, and starting stopped) is appended to found.
//
// A tracee that is not PTRACE_SEIZEd can only be stopped with a real SIGSTOP, and the
// detach must be made from the stop that signal causes. But the tracee may have other
// stops waiting to be collected (a fork event, an exec, another signal), and waiting for
// "the next stop" then takes the wrong one: the process is detached with our SIGSTOP
// still pending and the kernel delivers it afterwards, with no tracer to swallow it, so
// the process stays stopped for good. So each step collects whatever is already pending,
// resumes what is not ours (noting children), and asks for the stop only once nothing is
// pending. A stop for someone else's signal will do as well, if no SIGSTOP is pending.
func stepDetach(t *detachTarget, found *[]int) (finished bool, err error) {
	var ws unix.WaitStatus
	p, werr := unix.Wait4(t.pid, &ws, unix.WNOHANG|unix.WALL, nil)
	if werr != nil {
		return true, nil // gone, or not ours to wait for: nothing to detach
	}
	if p == t.pid {
		if ws.Exited() || ws.Signaled() {
			return true, nil
		}
		if ws.Stopped() {
			sig, event := ws.StopSignal(), int(ws>>16)&0xff
			dbg(t.pid, "stop: signal %v event %d", sig, event)
			switch {
			case event == unix.PTRACE_EVENT_STOP:
				// PTRACE_SEIZE tracee: the stop we asked for with PTRACE_INTERRUPT, or a
				// group stop. Either way it is stopped and can be detached.
				return true, detachErr(ptraceDetachSig(t.pid, 0))
			case event != 0:
				// fork, vfork, clone or exec event: not ours. A new child is attached to us
				// and starts stopped, so it needs detaching as well.
				if event == unix.PTRACE_EVENT_FORK || event == unix.PTRACE_EVENT_VFORK || event == unix.PTRACE_EVENT_CLONE {
					if msg, e := unix.PtraceGetEventMsg(t.pid); e == nil {
						*found = append(*found, int(msg)) //nolint:gosec // a pid fits in int
					}
				}
				unix.PtraceCont(t.pid, 0) //nolint:errcheck
			case sig == unix.SIGSTOP:
				// The stop we asked for, or the initial stop of a child that was never
				// handled. Swallow it (detach with no signal) and the process runs on.
				// A child asked to stop before its initial stop was reported has both
				// coming: detaching from the first would leave ours to stop it for good,
				// so resume it and detach from the second.
				if t.signalled && sigstopPending(t.pid) {
					unix.PtraceCont(t.pid, 0) //nolint:errcheck
					return false, nil
				}
				return true, detachErr(ptraceDetachSig(t.pid, 0))
			case sig == unix.SIGTRAP:
				unix.PtraceCont(t.pid, 0) //nolint:errcheck
			default:
				// Someone else's signal: pass it on, it is not ours to eat. This is a stop
				// to detach from as good as any, and waiting for another may take for
				// ever: signals can arrive faster than we ask. Unless a SIGSTOP is on
				// its way, which would stop the process for good once it is detached.
				if !sigstopPending(t.pid) {
					return true, detachErr(ptraceDetachSig(t.pid, int(sig)))
				}
				unix.PtraceCont(t.pid, int(sig)) //nolint:errcheck
			}
			// The kernel forgets a PTRACE_INTERRUPT when the tracee makes another stop
			// before getting to it, so that has to be asked for again. A SIGSTOP stays
			// pending.
			t.asked = t.signalled
			return false, nil
		}
	}
	// Nothing is waiting for us: ask the tracee to stop, once.
	if !t.asked {
		t.asked = true
		dbg(t.pid, "asking it to stop")
		if e := unix.PtraceInterrupt(t.pid); e != nil {
			switch {
			case needsSigstopFallback(e):
				// PTRACE_INTERRUPT only works on a PTRACE_SEIZEd tracee.
				// To this thread alone: any other thread of the process may be a tracee
				// of its own waiting for its own SIGSTOP, or untraced, and then the
				// signal would stop the process for good.
				unix.Tgkill(ThreadGroup(t.pid), t.pid, unix.SIGSTOP) //nolint:errcheck
				t.signalled = true
			case isNoProcess(e):
				return true, nil
			}
		}
	}
	return false, nil
}

func detachErr(e error) error {
	if e != nil && !isNoProcess(e) {
		return fmt.Errorf("procmem: PTRACE_DETACH: %w", e)
	}
	return nil
}

// detachAllOf stops and detaches every pid in the list, and every child they fork while
// that is going on.
//
// It advances all of them together, never one at a time. A process can be unable to
// stop until another one is let go: a vfork parent sleeps uninterruptibly until its
// child execs, and that child is itself stopped (auto-attached to us) until we detach it.
// Handling the parent first and waiting for it deadlocks until the timeout, after which
// the parent is left traced and stopped for good.
func detachAllOf(pids []int) error {
	targets := make([]*detachTarget, 0, len(pids))
	for _, pid := range pids {
		targets = append(targets, &detachTarget{pid: pid})
	}
	deadline := time.Now().Add(stopWait)
	var err error
	for {
		var found []int
		progress, remaining := false, 0
		for _, t := range targets {
			if t.done {
				continue
			}
			finished, e := stepDetach(t, &found)
			if e != nil {
				err = errors.Join(err, e)
			}
			if finished {
				t.done = true
				progress = true
			} else {
				remaining++
			}
		}
		for _, pid := range found {
			targets = append(targets, &detachTarget{pid: pid})
			remaining++
			progress = true
		}
		if remaining == 0 {
			return err
		}
		if time.Now().After(deadline) {
			for _, t := range targets {
				if t.done {
					continue
				}
				dbg(t.pid, "TIMED OUT; %s", procState(t.pid))
				// Whatever SIGSTOP of ours is still pending would stop it once detached.
				unix.Kill(t.pid, unix.SIGCONT) //nolint:errcheck
				ptraceDetachSig(t.pid, 0)      //nolint:errcheck
				err = errors.Join(err, fmt.Errorf("procmem: pid %d did not stop within %v; detached it as well as possible", t.pid, stopWait))
			}
			return err
		}
		if !progress {
			time.Sleep(200 * time.Microsecond)
		}
	}
}

// InterruptDetach stops the current tracee and detaches, with any child it forks
// meanwhile. It works for PTRACE_SEIZE tracees (PTRACE_INTERRUPT) and for
// PTRACE_TRACEME ones (SIGSTOP); see stepDetach.
func (t *Tracer) InterruptDetach() error {
	return t.do(func() error {
		rest, err := t.detachPausedLocked([]int{t.pid})
		t.pid = 0
		return errors.Join(err, detachAllOf(rest))
	})
}

// DetachAll stops and detaches each PID in the list on the pinned OS thread, and any
// child one of them forks while that happens. Processes that no longer exist are
// skipped.
func (t *Tracer) DetachAll(pids []int) error {
	return t.do(func() error {
		rest, err := t.detachPausedLocked(pids)
		return errors.Join(err, detachAllOf(rest))
	})
}

func isNoProcess(err error) bool {
	return errors.Is(err, unix.ESRCH)
}

// ReadMem reads len(buf) bytes from addr in pid using process_vm_readv.
// Does not require an active ptrace stop; needs CAP_SYS_PTRACE or an existing
// ptrace relationship with the target.
func ReadMem(pid int, addr uintptr, buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	localIov := []unix.Iovec{{Base: &buf[0], Len: uint64(len(buf))}}
	remoteIov := []unix.RemoteIovec{{Base: addr, Len: len(buf)}}
	n, err := unix.ProcessVMReadv(pid, localIov, remoteIov, 0)
	if err != nil {
		return n, fmt.Errorf("procmem: process_vm_readv pid %d at 0x%x: %w", pid, addr, err)
	}
	return n, nil
}

// WriteMem writes buf into addr in pid using process_vm_writev.
// Fails on write-protected pages (e.g. r-xp mappings); use PokeText for those.
func WriteMem(pid int, addr uintptr, buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	localIov := []unix.Iovec{{Base: &buf[0], Len: uint64(len(buf))}}
	remoteIov := []unix.RemoteIovec{{Base: addr, Len: len(buf)}}
	n, err := unix.ProcessVMWritev(pid, localIov, remoteIov, 0)
	if err != nil {
		return n, fmt.Errorf("procmem: process_vm_writev pid %d at 0x%x: %w", pid, addr, err)
	}
	return n, nil
}

// TID returns the kernel thread id of the Tracer's pinned OS thread, the thread
// that is the parent of anything started with StartAndFollowChild and that every
// ptrace request is issued from.
func (t *Tracer) TID() (int, error) {
	var tid int
	err := t.do(func() error {
		tid = unix.Gettid()
		return nil
	})
	return tid, err
}

// logger is where the trace goes; see SetLogger.
var logger atomic.Pointer[slog.Logger]

// envLogger is the stderr logger EPOCHD_PTRACE_DEBUG falls back to.
var envLogger = sync.OnceValue(func() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})).With("component", "procmem")
})

// SetLogger sends the package's step-by-step ptrace trace to l, at Debug level, for
// chasing races that cannot be reproduced under a debugger: attaching, seizing,
// detaching, and every stop the detach loop collects. The trace is per process, not per
// Tracer. A nil l turns it back off, unless EPOCHD_PTRACE_DEBUG is set, which sends the
// trace to stderr when no logger was set.
func SetLogger(l *slog.Logger) {
	if l == nil {
		logger.Store(nil)
		return
	}
	logger.Store(l.With("component", "procmem"))
}

// dbg traces to the logger SetLogger installed, or to stderr when EPOCHD_PTRACE_DEBUG
// is set. The arguments are evaluated whether or not tracing is on, so keep them cheap.
func dbg(pid int, format string, args ...any) {
	l := logger.Load()
	if l == nil && os.Getenv("EPOCHD_PTRACE_DEBUG") != "" {
		l = envLogger()
	}
	if l == nil || !l.Enabled(context.Background(), slog.LevelDebug) {
		return
	}
	l.Debug(fmt.Sprintf(format, args...), "pid", pid)
}

// procState describes the state of a process or thread and what traces it, for messages.
func procState(pid int) string {
	return fmt.Sprintf("State: %s, TracerPid: %s", cmp.Or(statusField(pid, "State"), "unknown"), cmp.Or(statusField(pid, "TracerPid"), "unknown"))
}
