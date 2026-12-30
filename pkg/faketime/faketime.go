//go:build linux && (amd64 || arm64)

// Package faketime injects fake time into local (non-Kubernetes) processes.
// It is for Go tests and command-line tools, and needs no Kubernetes cluster or agent.
package faketime

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/preload"
	"github.com/bkaznowski/epochd/pkg/diag"
	"golang.org/x/sys/unix"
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

	mu    sync.Mutex
	clock // what the process is on, or, during an exec, is to be put on; guarded by mu
}

func newAdvancingHandle(h *inject.Handle, target time.Time) *Handle {
	return &Handle{h: h, clock: clockAt(target, false)}
}

func newFrozenHandle(h *inject.Handle, target time.Time) *Handle {
	return &Handle{h: h, clock: clockAt(target, true)}
}

func newPreloadHandle(pre *preload.Handle, pid int, target time.Time, frozen bool) *Handle {
	return &Handle{pre: pre, pid: pid, clock: clockAt(target, frozen)}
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

// Start starts cmd with fake time injected from the moment the process begins.
// It sets cmd.SysProcAttr to enable ptrace, then uses the FollowChild path to
// start cmd and inject before the process executes any user code.
// No elevated permissions required. The caller must not call cmd.Start() before
// calling Start: Start calls it, on the same OS thread that drives the ptrace
// requests injection needs — required for correctness, since PTRACE_TRACEME
// ties the tracee's tracer to the exact thread that performed the fork.
//
// Deprecated: use a Session, and Session.Start. It will be removed before v1.0.0.
func Start(cmd *exec.Cmd, target time.Time) (*Handle, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Ptrace = true
	scrubPreloadEnv(cmd)
	h, err := inject.InjectAtTimeFollowChild(cmd, target)
	if err != nil {
		if cmd.Process != nil {
			cmd.Process.Kill() //nolint:errcheck
			cmd.Wait()         //nolint:errcheck
		}
		return nil, fmt.Errorf("faketime: %w", explainPtrace(err))
	}
	return newAdvancingHandle(h, target), nil
}

// StartFrozen starts cmd with the clock frozen at target. Unlike Start, the
// process sees the same timestamp on every call to clock_gettime until
// SetTime or Freeze is called. The caller must not call cmd.Start() before
// calling StartFrozen; see Start's doc comment for why.
//
// Deprecated: use a Session, and call Session.Freeze before Session.Start. It will be removed before v1.0.0.
func StartFrozen(cmd *exec.Cmd, target time.Time) (*Handle, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Ptrace = true
	scrubPreloadEnv(cmd)
	h, err := inject.InjectFrozenFollowChild(cmd, target)
	if err != nil {
		if cmd.Process != nil {
			cmd.Process.Kill() //nolint:errcheck
			cmd.Wait()         //nolint:errcheck
		}
		return nil, fmt.Errorf("faketime: %w", explainPtrace(err))
	}
	return newFrozenHandle(h, target), nil
}

// StartPreload is like Start but fakes the clock with LD_PRELOAD instead of
// ptrace and a vDSO patch. No ptrace, no elevated permissions, and every
// descendant of cmd that keeps its environment inherits the clock across fork
// and exec, so no ChildTracker is needed.
//
// The trade-off is coverage: it only works for dynamically linked non-Go
// binaries, because the Go runtime reads the vDSO directly and static binaries
// load no dynamic loader. Such binaries are refused with an error wrapping
// ErrNotInterposable rather than silently left on real time. A child
// started with a scrubbed environment also keeps real time.
//
// Call Close on the returned Handle after cmd and its descendants have exited.
//
// Deprecated: use a Session with WithMode(ModePreload), and Session.Start. It will be removed before v1.0.0.
func StartPreload(cmd *exec.Cmd, target time.Time) (*Handle, error) {
	return startPreload(cmd, target, false)
}

// StartFrozenPreload is like StartPreload with the clock stopped at target.
//
// Deprecated: use a Session with WithMode(ModePreload), and call Session.Freeze
// before Session.Start. It will be removed before v1.0.0.
func StartFrozenPreload(cmd *exec.Cmd, target time.Time) (*Handle, error) {
	return startPreload(cmd, target, true)
}

func startPreload(cmd *exec.Cmd, target time.Time, frozen bool) (*Handle, error) {
	var pre *preload.Handle
	var err error
	if frozen {
		pre, err = preload.StartFrozen(cmd, target)
	} else {
		pre, err = preload.Start(cmd, target)
	}
	if err != nil {
		return nil, fmt.Errorf("faketime: preload: %w", err)
	}
	return newPreloadHandle(pre, cmd.Process.Pid, target, frozen), nil
}

// sharedPreload returns the session's one preload clock, creating it (and so the
// temporary directory that holds the library and the state) on first use. Every
// process the session starts in a preload mode shares it, rather than each
// getting a directory and a library copy of its own: a session that starts sixty
// processes makes one directory, not sixty. Its state is kept current by
// applyAll, so it follows SetTime, Freeze, Advance and Reset whether or not any
// process handle is left.
func (s *Session) sharedPreload() (*preload.Handle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pre != nil {
		return s.pre, nil
	}
	var (
		p   *preload.Handle
		err error
	)
	if s.frozen {
		p, err = preload.NewFrozenIn(s.preloadDir, s.effectiveTime())
	} else {
		p, err = preload.NewIn(s.preloadDir, s.effectiveTime())
	}
	if err != nil {
		return nil, fmt.Errorf("faketime: preload: %w", err)
	}
	s.pre = p
	return p, nil
}

// startSessionPreload starts cmd on the session's shared preload clock.
// unchecked skips the check of cmd's own binary (ModePreloadEnv).
func (s *Session) startSessionPreload(cmd *exec.Cmd, target time.Time, frozen, unchecked bool) (*Handle, error) {
	pre, err := s.sharedPreload()
	if err != nil {
		return nil, err
	}
	if unchecked {
		err = pre.StartUnchecked(cmd)
	} else {
		err = pre.Start(cmd)
	}
	if err != nil {
		return nil, fmt.Errorf("faketime: preload: %w", err)
	}
	h := newPreloadHandle(pre, cmd.Process.Pid, target, frozen)
	h.shared = true
	return h, nil
}

// Attach injects fake time into an already-running process.
// Requires CAP_SYS_PTRACE and /proc/sys/kernel/yama/ptrace_scope ≤ 1.
//
// Deprecated: use a Session, and Session.Attach. It will be removed before v1.0.0.
func Attach(pid int, target time.Time) (*Handle, error) {
	if err := checkNotPreloaded(pid); err != nil {
		return nil, err
	}
	h, err := inject.InjectAtTime(pid, target)
	if err != nil {
		return nil, fmt.Errorf("faketime: Attach pid %d: %w", pid, explainPtrace(err))
	}
	return newAdvancingHandle(h, target), nil
}

// AttachFrozen injects a frozen clock into an already-running process.
// Requires CAP_SYS_PTRACE and /proc/sys/kernel/yama/ptrace_scope <= 1.
//
// Deprecated: use a Session, and call Session.Freeze before Session.Attach. It will be removed before v1.0.0.
func AttachFrozen(pid int, target time.Time) (*Handle, error) {
	if err := checkNotPreloaded(pid); err != nil {
		return nil, err
	}
	h, err := inject.InjectFrozen(pid, target)
	if err != nil {
		return nil, fmt.Errorf("faketime: AttachFrozen pid %d: %w", pid, explainPtrace(err))
	}
	return newFrozenHandle(h, target), nil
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
// it, as for a Go or static binary, and it saw real time.
func (h *Handle) PreloadAttached() (n int, ok bool) {
	if h.pre == nil {
		return 0, false
	}
	return h.pre.Attached(), true
}

// SetTime updates the fake time without stopping the process (process_vm_writev
// for the vDSO backend, a shared-memory write for the preload backend).
func (h *Handle) SetTime(target time.Time) error {
	var err error
	if h.pre != nil {
		err = h.pre.SetTime(target)
	} else {
		err = h.backend().SetTime(target)
	}
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.clock = clockAt(target, false)
	h.mu.Unlock()
	return nil
}

// Freeze freezes the process's clock at target. Every subsequent call to
// clock_gettime in the target process returns exactly target.
func (h *Handle) Freeze(target time.Time) error {
	var err error
	if h.pre != nil {
		err = h.pre.Freeze(target)
	} else {
		err = h.backend().Freeze(target)
	}
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.clock = clockAt(target, true)
	h.mu.Unlock()
	return nil
}

// Advance shifts the current fake time by d (may be negative to rewind).
// For advancing handles the stored offset grows by d; for frozen handles the
// frozen point shifts by d. The clock mode (advancing or frozen) is preserved.
func (h *Handle) Advance(d time.Duration) error {
	h.mu.Lock()
	frozen := h.frozen
	target := h.effectiveTime().Add(d)
	h.mu.Unlock()
	if frozen {
		return h.Freeze(target)
	}
	return h.SetTime(target)
}

// Reset snaps the process back to the real clock. Equivalent to SetTime(time.Now()).
func (h *Handle) Reset() error {
	return h.SetTime(time.Now())
}

// ---------------------------------------------------------------------------
// Session
// ---------------------------------------------------------------------------

// Session manages fake time for a group of processes that share the same
// target clock. Processes are added via Start or Attach; all handles are
// updated concurrently on SetTime to minimise the inter-process race window.
type Session struct {
	mu             sync.Mutex
	handles        []*Handle
	cmds           map[int]*exec.Cmd // commands added via Start, by pid, until they are waited for; see forgetCmd
	clock                            // what new processes are put on
	tracking       bool
	mainThreadOnly bool
	trackingFilter TrackingFilter
	fakeTimeFilter FakeTimeFilter
	mode           Mode
	modeFilter     ModeFilter
	auto           autoPolicy
	preloadDir     string          // WithPreloadDir
	pre            *preload.Handle // the one preload clock all of the session's preload processes share
	trackers       []*ChildTracker
	cmdWaiters     map[int]*cmdWaiter // lazily populated by WaitPID, keyed by pid
	log            *slog.Logger       // WithLogger; nil means silent, use logger()
	childWarnings  bool

	// opMu serialises whatever changes the session's clock or the set of processes
	// it controls: SetTime, Freeze and Advance, and publishing a new process (see
	// publish). Without it two SetTimes interleave and leave processes on different
	// clocks, and a process started while one runs can miss it. Lock order: opMu,
	// then mu.
	opMu sync.Mutex
	// gen counts changes to the session's clock (guarded by mu). A starter notes it
	// before it starts a process and compares it when it publishes the process.
	gen uint64
}

// cmdWaiter caches a single cmd.Wait() call's result behind a sync.Once, so
// WaitPID is safe to call concurrently or more than once for the same
// untracked pid — matching the tracked path's ergonomics, where Wait reads
// from an already-closed channel and so has the same property for free.
type cmdWaiter struct {
	once sync.Once
	ws   unix.WaitStatus
	err  error
}

// NewSession creates an empty session with the given initial target time.
// Pass WithTracking() to enable automatic injection into forked/exec'd
// children for every process, or WithTrackingFilter to decide per process.
// Pass WithMode(ModePreload) to fake the clock with LD_PRELOAD instead of
// ptrace; see Mode for what that changes.
func NewSession(target time.Time, opts ...SessionOption) *Session {
	s := &Session{clock: clockAt(target, false)}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Start starts cmd and adds the resulting handle to the session. Whether cmd
// gets fake time at all is decided by the session's FakeTimeFilter if one was
// given via WithFakeTimeFilter; when it does, whether it also gets automatic
// fork/exec tracking is decided by TrackingFilter if given via
// WithTrackingFilter, otherwise by the session-wide WithTracking on/off switch.
// Use Session.WaitPID(cmd.Process.Pid), not cmd.Wait(), to learn when cmd
// exits — it works the same way whether or not cmd ends up tracked, so
// callers don't need to know or care which applies; see WaitPID's doc
// comment for why calling cmd.Wait() directly should be avoided. Use Session.Stop
// to stop cmd.
//
// WaitPID is only required for a process the session tracks (WithTracking),
// because the tracker also waits on it. For any other process, including every
// process in a preload mode, calling cmd.Wait yourself is safe; just do not call
// both Wait and WaitPID for the same cmd.
//
// A SysProcAttr.Pdeathsig on cmd is honoured in every mode. In a ptrace mode the
// child is forked on a tracer thread that would normally end once the injection
// is done, and the kernel sends the death signal when the thread that created a
// child exits; that thread is kept until the child has exited instead.
//
// The Mode that fakes cmd's clock is the one WithModeFilter returns for
// cmd.Path if a filter was given, otherwise WithAutoMode's choice if enabled,
// otherwise the session default from WithMode (ModeVDSO unless set). Use
// StartMode to choose for one call explicitly.
func (s *Session) Start(cmd *exec.Cmd) error {
	return s.start(cmd, nil)
}

// StartMode is like Start but fakes cmd's clock with mode, overriding both
// WithModeFilter and the session default for this one process. This is how a
// caller who knows better than any filter picks a mode per process, for
// example ModePreload for a Postgres server and ModeVDSO for a Go service in the
// same session. WithFakeTimeFilter still applies first: a process it excludes
// is started on real time whatever mode is requested.
func (s *Session) StartMode(cmd *exec.Cmd, mode Mode) error {
	return s.start(cmd, &mode)
}

// start is Start and StartMode: explicit, when non-nil, wins over the filter
// and the session default.
func (s *Session) start(cmd *exec.Cmd, explicit *Mode) error {
	err := s.startProcess(cmd, explicit)
	switch {
	case err != nil:
		s.logger().Warn("start failed", "path", cmd.Path, "err", err)
	case cmd.Process != nil:
		s.logger().Debug("started", "path", cmd.Path, "pid", cmd.Process.Pid)
	}
	return err
}

func (s *Session) startProcess(cmd *exec.Cmd, explicit *Mode) error {
	s.mu.Lock()
	target := s.effectiveTime()
	frozen := s.frozen
	tracking := s.tracking
	mainThreadOnly := s.mainThreadOnly
	trackingFilter := s.trackingFilter
	fakeTimeFilter := s.fakeTimeFilter
	mode := s.mode
	modeFilter := s.modeFilter
	auto := s.auto
	gen0 := s.gen
	s.mu.Unlock()

	if fakeTimeFilter != nil && !fakeTimeFilter(cmd.Path) {
		s.logger().Debug("not faked: WithFakeTimeFilter excluded it", "path", cmd.Path)
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("faketime: Session.Start: %w", err)
		}
		s.mu.Lock()
		s.addCmdLocked(cmd)
		s.mu.Unlock()
		return nil
	}

	mode, why := pickModeWhy(cmd.Path, false, explicit, mode, modeFilter, auto)
	if err := checkMode(mode); err != nil {
		return fmt.Errorf("faketime: Session.Start: %w", err)
	}
	s.logger().Debug("starting", "path", cmd.Path, "mode", mode, "why", why, "frozen", frozen, "target", target)

	// Preload mode needs no tracer: descendants inherit the clock through the
	// environment, so the tracking switch and filter are irrelevant here.
	if mode.usesPreload() {
		h, err := s.startSessionPreload(cmd, target, frozen, mode == ModePreloadEnv)
		if err != nil {
			return err
		}
		h.path = cmd.Path
		return s.publish(gen0, cmd.Process.Pid, func() {
			s.handles = append(s.handles, h)
			s.addCmdLocked(cmd)
		}, h.bring)
	}

	if trackingFilter != nil {
		tracking = trackingFilter(cmd.Path)
	}

	if tracking {
		var ct *ChildTracker
		var err error
		if frozen {
			ct, err = startTracked("StartFrozenWithTracking", cmd, target, true, mainThreadOnly)
		} else {
			ct, err = startTracked("StartWithTracking", cmd, target, false, mainThreadOnly)
		}
		if err != nil {
			return err
		}
		ct.Handle.path = cmd.Path
		ct.started = true
		return s.publish(gen0, cmd.Process.Pid, func() {
			s.handles = append(s.handles, ct.Handle)
			s.trackers = append(s.trackers, ct)
			s.addCmdLocked(cmd)
			// The tracker reaps this process, so nothing will ever call cmd.Wait on it:
			// the session lets go of the command once the process is gone. Only now that
			// it is on the list, because it may be gone already.
			go s.forgetCmdWhenGone(ct, cmd.Process.Pid, cmd)
		}, ct.bring)
	}

	var h *Handle
	var err error
	if frozen {
		h, err = StartFrozen(cmd, target)
	} else {
		h, err = Start(cmd, target)
	}
	if err != nil {
		return err
	}
	h.path = cmd.Path
	return s.publish(gen0, cmd.Process.Pid, func() {
		s.handles = append(s.handles, h)
		s.addCmdLocked(cmd)
	}, h.bring)
}

// publish adds a process that has just been started or attached to the session
// and makes sure it ends up on the session's current clock.
//
// The process was given the clock as it stood when the caller took its snapshot
// (gen0 is the generation then). A SetTime, Freeze or Advance may have run since,
// and since it could only reach the processes that were in the session when it
// looked, it did not reach this one, which would stay on the old clock for good.
// opMu keeps such an update from running between the add and the check: either it
// finished before (the generation has moved, so the process is brought up to date
// here) or it starts after (and the process is in the session for it).
func (s *Session) publish(gen0 uint64, pid int, add func(), bring func(target time.Time, frozen bool) error) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	add()
	moved := s.gen != gen0
	target, frozen := s.effectiveTime(), s.frozen
	s.mu.Unlock()

	if !moved {
		return nil
	}
	if err := bring(target, frozen); err != nil {
		return fmt.Errorf("faketime: process %d was started, but its clock could not be brought up to date with a change made while it started: %w", pid, err)
	}
	return nil
}

// bring puts a handle on the clock (target, frozen) without changing the
// process's mode logic: used to catch a new process up with its session.
func (h *Handle) bring(target time.Time, frozen bool) error {
	if frozen {
		return h.Freeze(target)
	}
	return h.SetTime(target)
}

// bring is Handle.bring for a tracked process and the children seen so far.
func (c *ChildTracker) bring(target time.Time, frozen bool) error {
	if frozen {
		return c.Freeze(target)
	}
	return c.SetTime(target)
}

// Attach attaches to an already-running process and adds it to the session.
// Whether pid gets fake time at all is decided by the session's
// FakeTimeFilter if one was given via WithFakeTimeFilter; when it does,
// whether it also gets automatic fork/exec tracking is decided by
// TrackingFilter if given via WithTrackingFilter, otherwise by the
// session-wide WithTracking on/off switch. Both filters read pid's path from
// /proc/<pid>/exe.
// Requires CAP_SYS_PTRACE and ptrace_scope <= 1 when tracking is active.
func (s *Session) Attach(pid int) error {
	err := s.attachProcess(pid)
	if err != nil {
		s.logger().Warn("attach failed", "pid", pid, "err", err)
	} else {
		s.logger().Debug("attached", "pid", pid)
	}
	return err
}

func (s *Session) attachProcess(pid int) error {
	s.mu.Lock()
	target := s.effectiveTime()
	frozen := s.frozen
	tracking := s.tracking
	mainThreadOnly := s.mainThreadOnly
	trackingFilter := s.trackingFilter
	fakeTimeFilter := s.fakeTimeFilter
	mode := s.mode
	modeFilter := s.modeFilter
	auto := s.auto
	gen0 := s.gen
	s.mu.Unlock()

	var path string
	if trackingFilter != nil || fakeTimeFilter != nil || modeFilter != nil {
		path = readBinaryPath(pid)
	}

	if fakeTimeFilter != nil && !fakeTimeFilter(path) {
		s.logger().Debug("not faked: WithFakeTimeFilter excluded it", "pid", pid, "path", path)
		return nil
	}

	mode, why := pickModeWhy(path, true, nil, mode, modeFilter, auto)
	s.logger().Debug("attaching", "pid", pid, "path", path, "mode", mode, "why", why, "tracking", tracking, "frozen", frozen, "target", target)
	if err := checkMode(mode); err != nil {
		return fmt.Errorf("faketime: Session.Attach pid %d: %w", pid, err)
	}

	// LD_PRELOAD is read by the dynamic loader at exec, so a process that is
	// already running cannot be given the library. In a mixed session use
	// WithAutoMode, which always picks ModeVDSO here, or a filter that does.
	if mode.usesPreload() {
		return fmt.Errorf("faketime: Session.Attach pid %d: %s cannot attach to a running process; use ModeVDSO (WithModeFilter can pick it per process)", pid, mode.constName())
	}

	if trackingFilter != nil {
		tracking = trackingFilter(path)
	}

	if tracking {
		var ct *ChildTracker
		var err error
		if frozen {
			ct, err = attachTracked("AttachFrozenWithTracking", pid, target, true, mainThreadOnly)
		} else {
			ct, err = attachTracked("AttachWithTracking", pid, target, false, mainThreadOnly)
		}
		if err != nil {
			return err
		}
		ct.Handle.path = readBinaryPath(pid)
		return s.publish(gen0, pid, func() {
			s.handles = append(s.handles, ct.Handle)
			s.trackers = append(s.trackers, ct)
		}, ct.bring)
	}

	var h *Handle
	var err error
	if frozen {
		h, err = AttachFrozen(pid, target)
	} else {
		h, err = Attach(pid, target)
	}
	if err != nil {
		return err
	}
	h.path = readBinaryPath(pid)
	return s.publish(gen0, pid, func() {
		s.handles = append(s.handles, h)
	}, h.bring)
}

// SetTime updates the fake time for all processes in the session concurrently.
// Per-process errors are collected and returned joined, each naming the process.
//
// The session's own clock is moved to target whether or not every process could
// be reached, so that it, the shared preload clock and every process that was
// reached agree, and Session.EffectiveTime, Advance and later Starts build on the
// time the processes are really on. The error lists the processes that were left
// behind. A process that has gone is not an error: it is dropped.
//
// SetTime, Freeze and Advance run one at a time, and a process that is started or
// attached while one runs is brought up to date before Start or Attach returns.
func (s *Session) SetTime(target time.Time) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.setTimeLocked(target)
}

func (s *Session) setTimeLocked(target time.Time) error {
	return s.logClockChange("SetTime", target, s.applyAllLocked(func(h *Handle) error { return h.SetTime(target) }, func(p *preload.Handle) error { return p.SetTime(target) }, target, false))
}

// Freeze freezes the clock at target for all processes in the session concurrently.
func (s *Session) Freeze(target time.Time) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.freezeLocked(target)
}

func (s *Session) freezeLocked(target time.Time) error {
	return s.logClockChange("Freeze", target, s.applyAllLocked(func(h *Handle) error { return h.Freeze(target) }, func(p *preload.Handle) error { return p.Freeze(target) }, target, true))
}

// logClockChange logs a SetTime or Freeze and passes err through. The count is of the
// session's handles, which is what the change was applied to.
func (s *Session) logClockChange(op string, target time.Time, err error) error {
	l := s.logger()
	if err != nil {
		l.Warn(op+" did not reach every process", "target", target, "processes", s.Len(), "err", err)
	} else {
		l.Debug(op, "target", target, "processes", s.Len())
	}
	if s.childWarnings {
		s.warnAboutChildren()
	}
	return err
}

// Advance shifts the session's clock by d (may be negative to rewind).
// For advancing sessions the offset grows by d; for frozen sessions the frozen
// point shifts by d. The clock mode is preserved. All processes are updated
// concurrently.
func (s *Session) Advance(d time.Duration) error {
	// Read the clock and write the shifted one as one step: two concurrent Advances
	// would otherwise both start from the same time and one of them be lost.
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	frozen := s.frozen
	target := s.effectiveTime().Add(d)
	s.mu.Unlock()
	if frozen {
		return s.freezeLocked(target)
	}
	return s.setTimeLocked(target)
}

// Reset snaps all processes back to the real clock.
func (s *Session) Reset() error {
	return s.SetTime(time.Now())
}

// IsFrozen reports whether the session is currently in frozen mode.
func (s *Session) IsFrozen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frozen
}

// EffectiveTime returns the fake time the session's tracked processes
// currently see: for advancing mode this is time.Now() plus the session's
// offset; for frozen mode it is the pinned instant. This is also the target
// new processes are injected at via Start/Attach.
func (s *Session) EffectiveTime() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effectiveTime()
}

// Len returns the number of handles currently in the session.
//
// Deprecated: use len(s.PIDs()). It will be removed before v1.0.0.
func (s *Session) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.handles)
}

// PreloadAttached reports how many processes have loaded the preload library since the
// session started its first program in a preload mode, including child processes and ones
// that have exited. ok is false if there is no such program, or after Close.
//
// If the count has not gone up once a program has run, LD_PRELOAD had no effect on it and
// it saw real time. That can happen with ModePreloadEnv, which does not check the program.
func (s *Session) PreloadAttached() (n int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pre == nil {
		return 0, false
	}
	return s.pre.Attached(), true
}

// Close stops all child tracker goroutines, resets tracked children to the
// real clock, and detaches ptrace from every tracked process. It is only
// required when the session was created with WithTracking; for non-tracking
// sessions it is a no-op. The parent processes continue running after Close —
// call Reset before Close if you want to snap them back to the real clock.
//
// If the session started any process in a preload mode it also releases the
// session's preload clock, the shared state and the temporary copy of the
// library, and is required for that reason. Call it after the processes (and
// their descendants) have exited; the fake clock is gone once it returns, so
// call Reset first if you still want the processes on real time.
func (s *Session) Close() error {
	s.mu.Lock()
	trackers := make([]*ChildTracker, len(s.trackers))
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
		go func(i int, ct *ChildTracker) {
			defer wg.Done()
			errs[i] = ct.Close()
		}(i, ct)
	}
	wg.Wait()
	return errors.Join(append(errs, preErrs...)...)
}

// applyAllLocked puts the session and everything in it on the clock that reads target now:
// it calls fn on every handle concurrently, writes the session's shared preload clock with
// preloadFn if there is one, and then commits the new clock to the session, whether or not
// every process was reached.
//
// A process that has gone is not an error: its handle is dropped and the update
// goes on without it. That is decided by looking at the process, not only at the
// error, because what a write to a dead process reports depends on whether it is
// a zombie waiting to be reaped, a recycled pid or already gone. Every other
// per-handle error is joined and returned, naming the pid and the program.
// The caller holds opMu.
func (s *Session) applyAllLocked(fn func(*Handle) error, preloadFn func(*preload.Handle) error, target time.Time, frozen bool) error {
	s.mu.Lock()
	handles := slices.Clone(s.handles)
	nPrimary := len(handles)
	tracker := make(map[*Handle]*ChildTracker, len(s.trackers)) // by the handle of its parent
	for _, ct := range s.trackers {
		tracker[ct.Handle] = ct
		handles = append(handles, ct.Children()...)
	}
	pre := s.pre
	s.mu.Unlock()

	followed := func(i int) bool { return i >= nPrimary || tracker[handles[i]] != nil }
	errs := applyEach(handles, fn, followed)

	// The preload clock belongs to the session, not to any one process: write it
	// even when every process that used it has gone, since descendants of those
	// processes still read it.
	var preErr error
	if pre != nil {
		if err := preloadFn(pre); err != nil {
			preErr = fmt.Errorf("preload clock: %w", err)
		}
	}

	// The session's own clock is committed even when some process could not be
	// reached. It has to agree with the shared preload clock, which was written
	// above, and with every process that was reached, or the next Advance or Start
	// would build on a time nothing is on. The error says who was missed.
	s.mu.Lock()
	s.clock = clockAt(target, frozen)
	next := s.clock
	s.gen++
	s.mu.Unlock()

	dead := map[*Handle]bool{}
	for i, h := range handles {
		if followed(i) && errors.Is(errs[i], inject.ErrHooksLost) {
			// Still not hooked again. The tracker gives it the new clock when it is. One
			// that has gone, or a stray that exec'd, is for the tracker to deal with too
			// (see sweepStrays). Only a tracker that failed leaves its parent behind.
			err := h.catchUp(next)
			if ct := tracker[h]; ct == nil || ct.Err() == nil {
				err = nil
			}
			errs[i] = err
		}
		switch {
		case errs[i] == nil:
		case errors.Is(errs[i], unix.ESRCH), i < nPrimary && !h.IsAlive():
			dead[h] = i < nPrimary // the tracker removes its children itself
			errs[i] = nil
		default:
			errs[i] = fmt.Errorf("pid %d (%s): %w", h.PID(), h.describe(), errs[i])
		}
	}
	if len(dead) > 0 {
		s.mu.Lock()
		s.handles = slices.DeleteFunc(s.handles, func(h *Handle) bool { return dead[h] })
		s.mu.Unlock()
	}

	if err := errors.Join(append(errs, preErr)...); err != nil {
		return fmt.Errorf("faketime: applyAll: %w", err)
	}
	return nil
}

// describe names the program behind h for an error message: the path it was
// started with if known, otherwise what the process is running now.
func (h *Handle) describe() string {
	if h.path != "" {
		return h.path
	}
	if p := readBinaryPath(h.PID()); p != "" {
		return p
	}
	return "unknown program"
}

// Prune removes handles for processes that are no longer alive and returns the
// number of handles removed. For sessions created with WithTracking, trackers
// whose parent process has exited are also closed and removed. A preload handle
// process that has exited is dropped like any other: the clock belongs to the
// session, so descendants it left behind stay on it and still follow SetTime.
func (s *Session) Prune() int {
	// Determine which trackers are dead outside the lock (IsAlive is cheap).
	s.mu.Lock()
	liveTrackers := make([]*ChildTracker, 0, len(s.trackers))
	var deadTrackers []*ChildTracker
	for _, ct := range s.trackers {
		if ct.Handle.IsAlive() {
			liveTrackers = append(liveTrackers, ct)
		} else {
			deadTrackers = append(deadTrackers, ct)
		}
	}
	s.trackers = liveTrackers

	// Build a set of handles to remove: dead tracker parents + dead standalone handles.
	deadSet := make(map[*Handle]bool, len(deadTrackers))
	for _, ct := range deadTrackers {
		deadSet[ct.Handle] = true
	}
	liveTrackerHandles := make(map[*Handle]bool, len(liveTrackers))
	for _, ct := range liveTrackers {
		liveTrackerHandles[ct.Handle] = true
	}

	n := len(deadTrackers)
	live := make([]*Handle, 0, len(s.handles))
	for _, h := range s.handles {
		switch {
		case deadSet[h]:
			// dead tracker parent — already counted above
		case liveTrackerHandles[h]:
			live = append(live, h) // alive tracker parent, keep
		case h.IsAlive():
			live = append(live, h)
		default:
			n++ // dead standalone handle
		}
	}
	s.handles = live
	s.mu.Unlock()

	// Close dead trackers outside the lock — Close waits for the watchLoop goroutine.
	for _, ct := range deadTrackers {
		ct.Close() //nolint:errcheck
	}
	return n
}

// PIDs returns the process IDs of all handles currently in the session,
// including tracker parent processes. The order is unspecified.
func (s *Session) PIDs() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	pids := make([]int, len(s.handles))
	for i, h := range s.handles {
		pids[i] = h.PID()
	}
	return pids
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
// Either way, callers should use WaitPID instead of calling cmd.Wait()
// directly on a cmd added to this Session via Start.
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
//
// Returns an error if pid was never added to this session via Start (or was,
// but its cmd/tracker can no longer be found — e.g. after Prune).
func (s *Session) WaitPID(pid int) (unix.WaitStatus, error) {
	s.mu.Lock()
	var ct *ChildTracker
	for _, t := range s.trackers {
		if t.parentPID == pid {
			ct = t
			break
		}
	}
	if ct != nil {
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
	})
	if cmd != nil {
		s.forgetCmd(pid, cmd)
	}
	return cw.ws, cw.err
}

// addCmdLocked records a command the session started, by pid. A result cached for an
// earlier process that had the same pid is dropped: it is not this one's.
func (s *Session) addCmdLocked(cmd *exec.Cmd) {
	if s.cmds == nil {
		s.cmds = make(map[int]*exec.Cmd)
	}
	s.cmds[cmd.Process.Pid] = cmd
	delete(s.cmdWaiters, cmd.Process.Pid)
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
	select {
	case <-ct.parentExitCh:
	case <-ct.done:
		// Prune closes the tracker of a process that has exited, so both can be true.
		select {
		case <-ct.parentExitCh:
		default:
			return
		}
	}
	s.forgetCmd(pid, cmd)
}

// constName is the Go name of the mode's constant, for error messages a caller
// will search the documentation for.
func (m Mode) constName() string {
	switch m {
	case ModeVDSO:
		return "ModeVDSO"
	case ModePreload:
		return "ModePreload"
	case ModePreloadEnv:
		return "ModePreloadEnv"
	}
	return m.String()
}

// ErrNotInterposable is returned (wrapped) by StartPreload, and by a Session in
// ModePreload, for a binary that LD_PRELOAD cannot affect: a Go or static binary, a script,
// or one that is setuid. Such programs need ModeVDSO.
var ErrNotInterposable = preload.ErrNotInterposable

// ErrPreloadLoaded is returned (wrapped) by the Attach functions for a process that
// already has the epochd preload library loaded. Its clock is already faked, and the
// library calls the real clock_gettime, which a vDSO patch would shift a second time:
// the process would read the offset twice.
var ErrPreloadLoaded = errors.New("faketime: the process already has the epochd preload library loaded, so its clock is faked; attaching would shift it twice")

// checkNotPreloaded reports ErrPreloadLoaded if the library is mapped in pid. A
// process whose maps cannot be read is let through: the attach will fail by itself
// if the process is not ours to touch.
func checkNotPreloaded(pid int) error {
	f, err := os.Open(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	needle := []byte("libepochd_preload.so")
	for sc.Scan() {
		if bytes.Contains(sc.Bytes(), needle) {
			return fmt.Errorf("%w (pid %d)", ErrPreloadLoaded, pid)
		}
	}
	return nil
}

// scrubPreloadEnv removes epochd's preload variables from the environment cmd will
// run with. A command started in a ptrace mode must not also load the preload
// library, which it would if the starting process is itself under a preload clock
// and cmd inherits its environment: the clock would be shifted twice.
func scrubPreloadEnv(cmd *exec.Cmd) {
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	if out, changed := preload.StripEnv(env); changed {
		cmd.Env = out
	}
}

// Diagnose checks whether this machine can run the fake clock and returns what it found:
// the kernel, ptrace_scope, capabilities, seccomp and security modules, the directory the
// preload library is extracted to, and, unless opts.NoProbe, a live probe of each mode
// (a short program is started with its clock faked two days ahead and what it prints is
// checked). Print the report with its String method, or marshal it to JSON. It is what
// `epochd doctor` runs, and what to include in a bug report. It starts and traces a
// short-lived process, so call it from a program that is allowed to, at startup rather
// than in a hot path.
func Diagnose(opts diag.Options) diag.Report {
	return diag.Run(opts)
}

// explainPtrace adds what to check to an error that looks like ptrace being
// refused. "operation not permitted" from a fork/exec otherwise reads like a
// problem with the program being started.
func explainPtrace(err error) error {
	if errors.Is(err, syscall.EPERM) {
		return fmt.Errorf("%w\n  (ptrace seems not to be permitted here: the ptrace modes need a seccomp profile that allows ptrace and process_vm_writev, and, to attach to a process that is not your own child, CAP_SYS_PTRACE or kernel.yama.ptrace_scope of 0 or 1; ModePreload needs none of this; faketime.Diagnose, or `epochd doctor`, shows which applies here)", err)
	}
	return err
}
