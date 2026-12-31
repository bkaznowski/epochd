//go:build linux && (amd64 || arm64)

package faketime

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/preload"
)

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
// both Wait and WaitPID for the same cmd. After a direct Wait, call Prune
// to release the session’s reference to cmd and its buffers.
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
		cw := observeCancel(cmd)
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("faketime: Session.Start: %w", err)
		}
		s.mu.Lock()
		s.recordStartLocked(cmd, cw)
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
		cw := observeCancel(cmd)
		h, err := s.startSessionPreload(cmd, k, mode == ModePreloadEnv)
		if err != nil {
			return err
		}
		h.path = cmd.Path
		return s.publish(gen0, cmd.Process.Pid, func() {
			s.recordStartLocked(cmd, cw)
			s.handles = append(s.handles, h)
		}, h.apply)
	}

	tracking := s.tracking
	if s.trackingFilter != nil {
		tracking = s.trackingFilter(cmd.Path)
	}

	// A tracked command can outlive Close and then be waited on by Stop.
	cw := observeCancel(cmd)
	if tracking {
		ct, err := startTracked("Session.Start", cmd, k, s.mainThreadOnly)
		if err != nil {
			return err
		}
		ct.Handle.path = cmd.Path
		ct.started = true
		return s.publish(gen0, cmd.Process.Pid, func() {
			s.recordStartLocked(cmd, cw)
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
		s.recordStartLocked(cmd, cw)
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
