//go:build linux && (amd64 || arm64)

// Package faketime injects fake time into local (non-Kubernetes) processes.
// It is for Go tests and command-line tools, and needs no Kubernetes cluster or agent.
package faketime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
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
	return startUntracked(cmd, clockAt(target, false))
}

// startUntracked is Start and StartFrozen.
func startUntracked(cmd *exec.Cmd, k clock) (*Handle, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Ptrace = true
	scrubPreloadEnv(cmd)
	start := inject.InjectAtTimeFollowChild
	if k.frozen {
		start = inject.InjectFrozenFollowChild
	}
	h, err := start(cmd, k.effectiveTime())
	if err != nil {
		if cmd.Process != nil {
			cmd.Process.Kill() //nolint:errcheck
			cmd.Wait()         //nolint:errcheck
		}
		return nil, fmt.Errorf("faketime: %w", explainPtrace(err))
	}
	return newHandle(h, k), nil
}

// StartFrozen starts cmd with the clock frozen at target. Unlike Start, the
// process sees the same timestamp on every call to clock_gettime until
// SetTime or Freeze is called. The caller must not call cmd.Start() before
// calling StartFrozen; see Start's doc comment for why.
//
// Deprecated: use a Session, and call Session.Freeze before Session.Start. It will be removed before v1.0.0.
func StartFrozen(cmd *exec.Cmd, target time.Time) (*Handle, error) {
	return startUntracked(cmd, clockAt(target, true))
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
	k := clockAt(target, frozen)
	start := preload.Start
	if frozen {
		start = preload.StartFrozen
	}
	pre, err := start(cmd, target)
	if err != nil {
		return nil, fmt.Errorf("faketime: preload: %w", err)
	}
	return newPreloadHandle(pre, cmd.Process.Pid, k), nil
}

// sharedPreload returns the session's one preload clock, creating it (and so the
// temporary directory that holds the library and the state) on first use. Every
// process the session starts in a preload mode shares it, rather than each
// getting a directory and a library copy of its own: a session that starts sixty
// processes makes one directory, not sixty. Its state is kept current by
// applyLocked, so it follows SetTime, Freeze, Advance and Reset whether or not any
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
func (s *Session) startSessionPreload(cmd *exec.Cmd, k clock, unchecked bool) (*Handle, error) {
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
	h := newPreloadHandle(pre, cmd.Process.Pid, k)
	h.shared = true
	return h, nil
}

// Attach injects fake time into an already-running process.
// Requires CAP_SYS_PTRACE (or root), or, for a process of the same user, a
// kernel.yama.ptrace_scope of 0 (or no Yama).
//
// Deprecated: use a Session, and Session.Attach. It will be removed before v1.0.0.
func Attach(pid int, target time.Time) (*Handle, error) {
	return attachUntracked("Attach", pid, clockAt(target, false))
}

// attachUntracked is Attach and AttachFrozen; name is the one to blame in errors.
func attachUntracked(name string, pid int, k clock) (*Handle, error) {
	if err := checkNotPreloaded(pid); err != nil {
		return nil, err
	}
	attach := inject.InjectAtTime
	if k.frozen {
		attach = inject.InjectFrozen
	}
	h, err := attach(pid, k.effectiveTime())
	if err != nil {
		return nil, fmt.Errorf("faketime: %s pid %d: %w", name, pid, explainPtrace(err))
	}
	return newHandle(h, k), nil
}

// AttachFrozen injects a frozen clock into an already-running process.
// Requires CAP_SYS_PTRACE (or root), or, for a process of the same user, a
// kernel.yama.ptrace_scope of 0 (or no Yama).
//
// Deprecated: use a Session, and call Session.Freeze before Session.Attach. It will be removed before v1.0.0.
func AttachFrozen(pid int, target time.Time) (*Handle, error) {
	return attachUntracked("AttachFrozen", pid, clockAt(target, true))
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

	// openMu is held for reading while a program is started or attached to, and for writing
	// while the session is closed. So Close waits for those that have begun, and releases
	// them with the rest. Taken before opMu.
	openMu sync.RWMutex
	ended  bool // the test that NewTestSession made the session for is over; guarded by openMu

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
// comment for why calling cmd.Wait() directly should be avoided, and for what to do
// before reading output that cmd writes to a buffer. Use Session.Stop to stop cmd.
//
// In ModeVDSO, a cmd that runs as another user (SysProcAttr.Credential), such as a database
// that refuses to run as root, needs CAP_SYS_PTRACE. Being root is not enough where the
// capability has been dropped, as it usually is in a container. ModePreload does not need it.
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

// enter begins to start or attach to a program, unless the session is being closed: the
// program would be missed, and stay traced or lose its clock. The caller calls
// openMu.RUnlock when it is done.
func (s *Session) enter() error {
	if !s.openMu.TryRLock() {
		return errors.New("the session is being closed")
	}
	if s.ended {
		s.openMu.RUnlock()
		return errors.New("the test that the session was made for is over")
	}
	return nil
}

func (s *Session) startProcess(cmd *exec.Cmd, explicit *Mode) error {
	if err := s.enter(); err != nil {
		return fmt.Errorf("faketime: Session.Start: %w", err)
	}
	defer s.openMu.RUnlock()

	s.mu.Lock()
	k, gen0 := s.clock, s.gen
	s.mu.Unlock()

	if s.fakeTimeFilter != nil && !s.fakeTimeFilter(cmd.Path) {
		s.logger().Debug("not faked: WithFakeTimeFilter excluded it", "path", cmd.Path)
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("faketime: Session.Start: %w", err)
		}
		s.mu.Lock()
		s.addCmdLocked(cmd)
		s.mu.Unlock()
		return nil
	}

	mode, why := pickModeWhy(cmd.Path, preload.CommandPath(cmd), false, explicit, s.mode, s.modeFilter, s.auto)
	if err := checkMode(mode); err != nil {
		return fmt.Errorf("faketime: Session.Start: %w", err)
	}
	s.logger().Debug("starting", "path", cmd.Path, "mode", mode, "why", why, "frozen", k.frozen, "target", k.effectiveTime())

	// Preload mode needs no tracer: descendants inherit the clock through the
	// environment, so the tracking switch and filter are irrelevant here.
	if mode.usesPreload() {
		h, err := s.startSessionPreload(cmd, k, mode == ModePreloadEnv)
		if err != nil {
			return err
		}
		h.path = cmd.Path
		return s.publish(gen0, cmd.Process.Pid, func() {
			s.addCmdLocked(cmd)
			s.handles = append(s.handles, h)
		}, h.apply)
	}

	tracking := s.tracking
	if s.trackingFilter != nil {
		tracking = s.trackingFilter(cmd.Path)
	}

	if tracking {
		ct, err := startTracked("Session.Start", cmd, k, s.mainThreadOnly)
		if err != nil {
			return err
		}
		ct.Handle.path = cmd.Path
		ct.started = true
		return s.publish(gen0, cmd.Process.Pid, func() {
			s.addCmdLocked(cmd)
			s.handles = append(s.handles, ct.Handle)
			s.trackers = append(s.trackers, ct)
			ct.log.Store(s.log)
			// The tracker reaps this process, so nothing will ever call cmd.Wait on it:
			// the session lets go of the command once the process is gone. Only now that
			// it is on the list, because it may be gone already.
			go s.forgetCmdWhenGone(ct, cmd.Process.Pid, cmd)
		}, ct.applyToTree)
	}

	h, err := startUntracked(cmd, k)
	if err != nil {
		return err
	}
	h.path = cmd.Path
	return s.publish(gen0, cmd.Process.Pid, func() {
		s.addCmdLocked(cmd)
		s.handles = append(s.handles, h)
	}, h.apply)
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
//
// apply puts the process on a clock, and does not report one that has exited as an error:
// a short program can be over by the time it is published.
func (s *Session) publish(gen0 uint64, pid int, add func(), apply func(clock) (gone bool, err error)) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	add()
	moved := s.gen != gen0
	k := s.clock
	s.mu.Unlock()

	if !moved {
		return nil
	}
	if _, err := apply(k); err != nil {
		return fmt.Errorf("faketime: process %d was started, but its clock could not be brought up to date with a change made while it started: %w", pid, err)
	}
	return nil
}

// Attach attaches to an already-running process and adds it to the session.
// Whether pid gets fake time at all is decided by the session's
// FakeTimeFilter if one was given via WithFakeTimeFilter; when it does,
// whether it also gets automatic fork/exec tracking is decided by
// TrackingFilter if given via WithTrackingFilter, otherwise by the
// session-wide WithTracking on/off switch. Both filters read pid's path from
// /proc/<pid>/exe.
//
// It requires CAP_SYS_PTRACE (or root), or, for a process of the same user, a
// kernel.yama.ptrace_scope of 0 (or no Yama). With a scope of 1, a process that this
// program or one of its children started will do too. Tracking makes no difference to this.
//
// With tracking, the child processes that pid has already are on the session's clock too
// when Attach returns. It waits at most 2 seconds for them, and those that take longer, as
// one that cannot be stopped at the moment does, follow later.
//
// If this program started pid itself, it must not be in cmd.Wait for it meanwhile, in
// another goroutine: cmd.Wait then takes what the kernel tells Attach for the end of the
// process. Use Session.Start for such a program.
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
	if err := s.enter(); err != nil {
		return fmt.Errorf("faketime: Session.Attach pid %d: %w", pid, err)
	}
	defer s.openMu.RUnlock()

	s.mu.Lock()
	k, gen0 := s.clock, s.gen
	s.mu.Unlock()

	var path string
	if s.trackingFilter != nil || s.fakeTimeFilter != nil || s.modeFilter != nil {
		path = readBinaryPath(pid)
	}

	if s.fakeTimeFilter != nil && !s.fakeTimeFilter(path) {
		s.logger().Debug("not faked: WithFakeTimeFilter excluded it", "pid", pid, "path", path)
		return nil
	}

	mode, why := pickModeWhy(path, path, true, nil, s.mode, s.modeFilter, s.auto)
	s.logger().Debug("attaching", "pid", pid, "path", path, "mode", mode, "why", why, "tracking", s.tracking, "frozen", k.frozen, "target", k.effectiveTime())
	if err := checkMode(mode); err != nil {
		return fmt.Errorf("faketime: Session.Attach pid %d: %w", pid, err)
	}

	// LD_PRELOAD is read by the dynamic loader at exec, so a process that is
	// already running cannot be given the library. In a mixed session use
	// WithAutoMode, which always picks ModeVDSO here, or a filter that does.
	if mode.usesPreload() {
		return fmt.Errorf("faketime: Session.Attach pid %d: %s cannot attach to a running process; use ModeVDSO (WithModeFilter can pick it per process)", pid, mode.constName())
	}

	tracking := s.tracking
	if s.trackingFilter != nil {
		tracking = s.trackingFilter(path)
	}

	if tracking {
		ct, err := attachTracked("Session.Attach", pid, k, s.mainThreadOnly)
		if err != nil {
			return err
		}
		ct.Handle.path = readBinaryPath(pid)
		return s.publish(gen0, pid, func() {
			s.handles = append(s.handles, ct.Handle)
			s.trackers = append(s.trackers, ct)
			ct.log.Store(s.log)
		}, ct.applyToTree)
	}

	h, err := attachUntracked("Session.Attach", pid, k)
	if err != nil {
		return err
	}
	h.path = readBinaryPath(pid)
	return s.publish(gen0, pid, func() {
		s.handles = append(s.handles, h)
	}, h.apply)
}

// SetTime updates the fake time for all processes in the session concurrently.
// If it does not reach every process, the error is a *MissedError, which lists them.
//
// The session's own clock is moved to target whether or not every process could
// be reached, so that it, the shared preload clock and every process that was
// reached agree, and Session.EffectiveTime, Advance and later Starts build on the
// time the processes are really on. The error lists the processes that were left
// behind. A process that has gone is not an error: it is dropped.
//
// To try again for the processes that were left behind, call Advance(0). It puts every
// process on the session's clock as that is now, running or frozen, and moves it no
// further. It does not help a process that has lost the fake clock, because it was not
// tracked and has run another program with exec.
//
// SetTime, Freeze and Advance run one at a time, and a process that is started or
// attached while one runs is brought up to date before Start or Attach returns.
func (s *Session) SetTime(target time.Time) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.logClockChange("SetTime", s.applyLocked(clockAt(target, false)))
}

// Freeze freezes the clock at target for all processes in the session concurrently. As with
// SetTime, the session's clock is frozen even if an error says that some processes were not
// reached, and Advance(0) tries again for those.
func (s *Session) Freeze(target time.Time) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.logClockChange("Freeze", s.applyLocked(clockAt(target, true)))
}

// logClockChange logs a change of the clock and passes err through. The count is of the
// session's handles, which is what the change was applied to.
func (s *Session) logClockChange(op string, err error) error {
	l, target := s.logger(), s.EffectiveTime()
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
//
// As with SetTime, the session's clock has moved even if an error says that some processes
// were not reached. So do not repeat the call, which would move it by d once more. To try
// again for the processes that were left behind, call Advance(0).
func (s *Session) Advance(d time.Duration) error {
	// Read the clock and write the shifted one as one step: two concurrent Advances
	// would otherwise both start from the same time and one of them be lost.
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	k := s.shifted(d)
	s.mu.Unlock()
	return s.logClockChange("Advance", s.applyLocked(k))
}

// Reset snaps all processes back to the real clock.
func (s *Session) Reset() error {
	// Sampling time before taking opMu would turn the wait into a lasting offset.
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.logClockChange("Reset", s.applyLocked(clock{}))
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
// Programs that run as another user (SysProcAttr.Credential) are an exception: they follow
// the clock, but cannot write to the file that holds the count, and are not in it.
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
//
// A Start or Attach that is under way in another goroutine is waited for, and released with
// the rest. One that begins while Close runs returns an error. Afterwards the session can be
// used again, and then has to be closed again. Otherwise a second Close does nothing more.
func (s *Session) Close() error {
	s.openMu.Lock()
	defer s.openMu.Unlock()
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

// program names the program behind h for an error message: the path it was started with if
// known, otherwise what the process is running now, or nothing if that is not known either.
func (h *Handle) program() string {
	if h.path != "" {
		return h.path
	}
	return readBinaryPath(h.PID())
}

// exitSeenTimeout is how long Prune waits for trackers to notice that their programs have
// exited. They need a moment. One that follows only the main thread may never notice.
var exitSeenTimeout = time.Second

// Prune removes handles for processes that are no longer alive and returns the
// number of handles removed. For sessions created with WithTracking, trackers
// whose parent process has exited are also closed and removed, unless they still
// follow child processes that it left behind: those stay on the session's clock, and
// their tracker goes with the first Prune after they have exited. A preload handle
// process that has exited is dropped like any other: the clock belongs to the
// session, so descendants it left behind stay on it and still follow SetTime.
func (s *Session) Prune() int {
	s.mu.Lock()
	var kept, done []*ChildTracker
	parentGone := make(map[*Handle]bool, len(s.trackers))
	n := 0
	for _, ct := range s.trackers {
		gone := ct.parentDead()
		parentGone[ct.Handle] = gone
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
	s.handles = slices.DeleteFunc(s.handles, func(h *Handle) bool {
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
// For untracked commands, a successful exit can come with an error copying
// output or waiting for pipes. A nonzero exit is reported in the status.
//
// Either way, callers should use WaitPID instead of calling cmd.Wait()
// directly on a cmd added to this Session via Start.
//
// There is one difference. If cmd.Stdout or cmd.Stderr is a buffer, or anything else that
// is not an *os.File, a goroutine copies the output to it, and only cmd.Wait waits for
// that goroutine. For a tracked process WaitPID does not, so call cmd.Wait before reading
// the buffer, once WaitPID has returned:
//
//	ws, err := s.WaitPID(cmd.Process.Pid)
//	_ = cmd.Wait() // waits for the output; ws has the exit status, so ignore the error
//
// WaitPID leaves this to the caller because cmd.Wait also waits for every child process
// that still has the output open, and closes what cmd.StdoutPipe returned.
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
// For a command that exec.CommandContext made, Go also keeps a goroutine, which ends only
// when cmd.Wait is called.
//
// Returns an error if pid was never added to this session via Start (or was,
// but its cmd/tracker can no longer be found — e.g. after Prune).
func (s *Session) WaitPID(pid int) (unix.WaitStatus, error) {
	s.mu.Lock()
	if ct := s.trackerOfLocked(pid); ct != nil {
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
		// The status already describes a nonzero exit. Preserve other failures,
		// including errors copying output and exec.ErrWaitDelay.
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			cw.err = waitErr
		}
	})
	if cmd != nil {
		s.forgetCmd(pid, cmd)
	}
	return cw.ws, cw.err
}

// ForgetWait releases the cached WaitPID result for an untracked command.
// Call it after WaitPID returns when the session runs many short-lived commands
// and no caller needs the result again. Later waits for this pid fail until a
// new command uses it. Waits already in progress keep their result.
//
// It returns false if there is no completed result to forget. Tracked commands
// keep their status in the tracker, which Prune releases.
func (s *Session) ForgetWait(pid int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	// WaitPID removes the command only after the shared wait has finished.
	if s.cmds[pid] != nil || s.cmdWaiters[pid] == nil {
		return false
	}
	delete(s.cmdWaiters, pid)
	return true
}

// trackerOfLocked returns the tracker of a process the session started or attached to, or
// nil if it has none. The caller holds mu.
func (s *Session) trackerOfLocked(pid int) *ChildTracker {
	for _, ct := range slices.Backward(s.trackers) {
		if ct.parentPID == pid && !ct.pidReused {
			return ct
		}
	}
	return nil
}

// addCmdLocked records a command the session started, by pid. What the session still has
// of an earlier process with the same pid is not this one's. That process has gone, so its
// handle and the result cached for it are dropped. Its tracker stays, for the child
// processes that it may still follow. Call it before adding the new process's own handle
// and tracker.
func (s *Session) addCmdLocked(cmd *exec.Cmd) {
	if s.cmds == nil {
		s.cmds = make(map[int]*exec.Cmd)
	}
	pid := cmd.Process.Pid
	s.cmds[pid] = cmd
	delete(s.cmdWaiters, pid)
	for _, ct := range s.trackers {
		if ct.parentPID == pid {
			ct.pidReused = true
		}
	}
	s.handles = slices.DeleteFunc(s.handles, func(h *Handle) bool { return h.PID() == pid })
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
	if !ct.waitParent() {
		return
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
// or one that is setuid. Such programs need ModeVDSO. A setuid program loses its extra
// rights there, unless this process has CAP_SYS_PTRACE: see WithAutoMode.
var ErrNotInterposable = preload.ErrNotInterposable

// ErrPreloadLoaded is returned (wrapped) by the Attach functions for a process that
// already has the epochd preload library loaded. Its clock is already faked, and the
// library calls the real clock_gettime, which a vDSO patch would shift a second time:
// the process would read the offset twice.
var ErrPreloadLoaded = errors.New("faketime: the process already has the epochd preload library loaded, so its clock is faked; attaching would shift it twice")

// checkNotPreloaded reports ErrPreloadLoaded if pid has the library loaded.
func checkNotPreloaded(pid int) error {
	if preload.Loaded(pid) {
		return fmt.Errorf("%w (pid %d)", ErrPreloadLoaded, pid)
	}
	return nil
}

func scrubPreloadEnv(cmd *exec.Cmd) { preload.ScrubEnv(cmd) }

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
	// The kernel mostly answers so when the program runs as another user than this process. A
	// program that may not be executed gives the same error, but not for a file in /proc.
	var file *fs.PathError
	if errors.Is(err, syscall.EACCES) && errors.As(err, &file) && strings.HasPrefix(file.Path, "/proc/") {
		return fmt.Errorf("%w\n  (this process may not access the memory of the program. For a program that runs as another user it needs CAP_SYS_PTRACE, which a container usually does not have, not even as root: add it (docker run --cap-add SYS_PTRACE), run both as the same user, or use ModePreload, which does not need it. For a process that it did not start, it needs the capability or a kernel.yama.ptrace_scope of 0)", err)
	}
	if errors.Is(err, syscall.ENOSYS) {
		return fmt.Errorf("%w\n  (this system does not have a call that the ptrace modes need, as in some sandboxes and emulators. ModePreload does not need it, but works only for dynamically linked programs that are not written in Go. Others need another Linux system)", err)
	}
	if errors.Is(err, syscall.EPERM) {
		return fmt.Errorf("%w\n  (ptrace seems not to be permitted here: the ptrace modes need a seccomp profile that allows ptrace, process_vm_readv and process_vm_writev, and, to attach to a process that is not your own child or to trace a program that runs as another user, CAP_SYS_PTRACE (or, for a process of the same user, a kernel.yama.ptrace_scope of 0); ModePreload needs none of this; faketime.Diagnose, or `epochd doctor`, shows which applies here)", err)
	}
	return err
}
