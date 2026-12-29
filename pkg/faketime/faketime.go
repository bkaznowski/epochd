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
	"sync"
	"syscall"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
	applog "github.com/bkaznowski/epochd/internal/log"
	"github.com/bkaznowski/epochd/internal/preload"
	"github.com/bkaznowski/epochd/internal/procmem"
	"github.com/bkaznowski/epochd/internal/trampoline"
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

	mu sync.Mutex
	// For advancing mode: fake_time = time.Now() + offset.
	// For frozen mode: fake_time = frozenAt (constant).
	offset   shift
	frozenAt time.Time
	frozen   bool
}

func newAdvancingHandle(h *inject.Handle, target time.Time) *Handle {
	return &Handle{h: h, offset: shiftTo(target)}
}

func newFrozenHandle(h *inject.Handle, target time.Time) *Handle {
	return &Handle{h: h, frozenAt: target, frozen: true}
}

func newPreloadHandle(pre *preload.Handle, pid int, target time.Time, frozen bool) *Handle {
	if frozen {
		return &Handle{pre: pre, pid: pid, frozenAt: target, frozen: true}
	}
	return &Handle{pre: pre, pid: pid, offset: shiftTo(target)}
}

// effectiveTime returns the fake time the process currently sees.
// Caller must hold h.mu.
func (h *Handle) effectiveTime() time.Time {
	if h.frozen {
		return h.frozenAt
	}
	return h.offset.at(time.Now())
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
		p, err = preload.NewFrozenIn(s.preloadDir, s.effectiveTarget())
	} else {
		p, err = preload.NewIn(s.preloadDir, s.effectiveTarget())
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
	h.offset = shiftTo(target)
	h.frozenAt = time.Time{}
	h.frozen = false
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
	h.frozenAt = target
	h.offset = shift{}
	h.frozen = true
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
// Session options
// ---------------------------------------------------------------------------

// SessionOption configures a Session.
type SessionOption func(*Session)

// Mode selects how a Session fakes the clock for a process it starts. A session
// can use both modes at once: WithMode sets the default, WithModeFilter decides
// per process, and Session.StartMode decides per call. One session clock still
// drives them all, whichever mode each process runs in.
type Mode int

const (
	// ModeVDSO fakes the clock with ptrace and a patched vDSO. It works on any
	// binary, including Go and statically linked ones, and on processes that are
	// already running (Session.Attach), but needs ptrace and, to follow
	// descendants, a tracer kept attached (see WithTracking). This is the
	// default.
	ModeVDSO Mode = iota

	// ModePreload fakes the clock with an LD_PRELOAD library. No ptrace and no
	// elevated permissions; every descendant that keeps its environment inherits
	// the clock across fork and exec, so WithTracking and WithTrackingFilter have
	// nothing to do and are ignored. It only works for dynamically linked non-Go
	// binaries (Session.Start returns an error wrapping ErrNotInterposable
	// for anything else) and only for processes the session starts, so
	// Session.Attach returns an error. Call Session.Close after the processes
	// have exited to release the shared state and temporary files.
	ModePreload

	// ModePreloadEnv is ModePreload without the check of the launched binary: it
	// only puts the preload library in the command's environment and starts it.
	// It is for a launcher that cannot load the library itself but execs a program
	// that can, the usual case being a statically linked Python .pex that execs a
	// dynamic interpreter: ModePreload refuses the launcher, and ModeVDSO loses
	// its patch at the exec unless WithTracking follows it. The clock is shared
	// with the session's other preload processes like theirs is.
	//
	// Nothing is promised about the launcher itself. If it is a plain static
	// program that never execs, it stays on real time and nothing says so except
	// Session.PreloadAttached, which counts the processes that loaded the library:
	// check it (or the time the process reports) once such a process has started.
	// Like ModePreload it cannot Attach.
	ModePreloadEnv
)

// String returns the mode's name ("vdso", "preload" or "preload-env").
func (m Mode) String() string {
	switch m {
	case ModeVDSO:
		return "vdso"
	case ModePreload:
		return "preload"
	case ModePreloadEnv:
		return "preload-env"
	}
	return fmt.Sprintf("Mode(%d)", int(m))
}

// usesPreload reports whether the mode fakes the clock with the preload library.
func (m Mode) usesPreload() bool { return m == ModePreload || m == ModePreloadEnv }

// checkMode returns an error for a Mode value that is not a defined constant,
// so a typo or a zero-value mix-up fails loudly instead of silently picking one.
func checkMode(m Mode) error {
	if m != ModeVDSO && !m.usesPreload() {
		return fmt.Errorf("faketime: unknown %v", m)
	}
	return nil
}

// WithMode selects the session's default mode, used for every process that
// neither WithModeFilter nor Session.StartMode decides otherwise. Without this
// option the default is ModeVDSO, matching prior behaviour.
func WithMode(m Mode) SessionOption {
	return func(s *Session) { s.mode = m }
}

// ModeFilter decides, for a single process being added to a Session, which Mode
// fakes its clock. path is the resolved executable path: for Session.Start it
// is cmd.Path; for Session.Attach it is read from /proc/<pid>/exe and may be
// empty if it could not be read.
//
// The filter is consulted for Attach as well as Start, and it cannot tell which
// it is being asked about. A process that is already running can only be faked
// with ModeVDSO, so a filter that returns ModePreload for it makes Attach fail.
// For the common policy "preload where it surely works, ptrace otherwise" use
// WithAutoMode, which knows the difference. Write a filter for any other
// policy, for example by path:
//
//	faketime.WithModeFilter(func(path string) faketime.Mode {
//		if strings.HasPrefix(path, "/usr/lib/postgresql/") {
//			return faketime.ModePreload
//		}
//		return faketime.ModeVDSO
//	})
type ModeFilter func(path string) Mode

// autoPolicy is how WithAutoMode and WithAutoModeLenient choose.
type autoPolicy int

const (
	autoOff autoPolicy = iota
	autoStrict
	autoLenient
)

// WithAutoMode picks the mode per process by what the binary is: Session.Start
// uses ModePreload for a binary that is positively a dynamically linked, non-Go
// ELF file the loader will honour LD_PRELOAD for, and
// ModeVDSO for everything else. Session.Attach always uses ModeVDSO, since a
// running process cannot be given a preload library.
//
// "Everything else" includes what cannot be classified: a shell script, which
// may go on to exec a Go or static binary that preload would leave on real time,
// and a setuid binary, whose loader ignores LD_PRELOAD. Those get ptrace, which
// works on all of them; combine with WithTracking so their children are
// followed. What auto mode cannot see is a dynamic binary that later execs a Go
// child: that child stays on real time. If the process tree is known to do that,
// start it with Session.StartMode(cmd, ModeVDSO).
//
// This is the cautious policy: it never leaves a process on real time because
// of a guess, and pays for that with ptrace on every script. If most of your
// launchers are scripts that exec ordinary dynamic programs, see
// WithAutoModeLenient.
//
// It replaces WithMode as the default. A WithModeFilter, if also given, decides
// first, and an explicit Session.StartMode decides over both.
func WithAutoMode() SessionOption {
	return func(s *Session) { s.auto = autoStrict }
}

// WithAutoModeLenient is WithAutoMode with the opposite default for what it cannot
// be sure of: it uses the preload library "unless it is known not to work", and
// ptrace only where preload cannot work. For Session.Start, by what the binary is:
//
//	dynamic       ModePreload
//	script        ModePreload     the interpreter and what the script execs load the library
//	static        ModePreloadEnv  assumed to be a launcher that execs a dynamic program
//	Go            ModeVDSO        the Go runtime reads the vDSO directly
//	setuid        ModeVDSO        the loader ignores LD_PRELOAD
//	unknown       ModeVDSO
//
// and Session.Attach is always ModeVDSO.
//
// The trade is explicit. A script that execs a Go or static binary, a static
// program that never execs, and a dynamic program that execs a Go child all stay
// on real time under this policy, silently; ptrace (with WithTracking) would
// have caught the first and third. In exchange there is no ptrace, no
// WaitPID-instead-of-cmd.Wait requirement and no tracer thread per process, which
// is what matters for a large number of processes. Session.PreloadAttached tells
// whether anything loaded the library, and is worth checking in a test's setup.
// Use Session.StartMode(cmd, ModeVDSO) for a process known to need ptrace.
//
// Deprecated: use WithAutoMode, with Session.StartMode for the programs that need
// another mode, or WithModeFilter. It will be removed before v1.0.0.
func WithAutoModeLenient() SessionOption {
	return func(s *Session) { s.auto = autoLenient }
}

// pickMode applies the precedence between the ways a mode can be chosen:
// an explicit StartMode, then the filter, then auto mode, then the default.
func pickMode(path string, attach bool, explicit *Mode, def Mode, filter ModeFilter, auto autoPolicy) Mode {
	m, _ := pickModeWhy(path, attach, explicit, def, filter, auto)
	return m
}

// pickModeWhy is pickMode that also says why, for the session's debug log: which rule
// decided, and for auto mode what the binary was classified as.
func pickModeWhy(path string, attach bool, explicit *Mode, def Mode, filter ModeFilter, auto autoPolicy) (Mode, string) {
	switch {
	case explicit != nil:
		return *explicit, "StartMode"
	case filter != nil:
		return filter(path), "WithModeFilter"
	case auto != autoOff:
		if attach {
			return ModeVDSO, "auto: a running process can only be attached with vdso"
		}
		kind := preload.Classify(path)
		switch {
		case kind == preload.KindDynamic:
			return ModePreload, "auto: dynamically linked binary"
		case auto == autoLenient && kind == preload.KindScript:
			return ModePreload, "auto (lenient): script, its interpreter is dynamic"
		case auto == autoLenient && kind == preload.KindStatic:
			return ModePreloadEnv, "auto (lenient): static binary, preload only reaches its dynamic descendants"
		}
		return ModeVDSO, "auto: not a dynamically linked binary (static, Go or unreadable)"
	}
	return def, "session default"
}

// WithPreloadDir makes the session extract its preload library and state under
// dir instead of the system temporary directory (os.TempDir, so $TMPDIR). The
// session still makes one directory of its own inside it, shared by every preload
// process it starts, and creates dir if it does not exist.
//
// Use it when the default is unsuitable: $TMPDIR is a private mount that not every
// process shares, it is mounted noexec (the loader maps the library executable),
// or a security product kills processes that load a library from /tmp. That last
// one has been seen with endpoint-protection agents, which signalled the whole
// process tree of a database started under preload from there, with nothing in
// any log of the victim; a directory under the user's home, /var/tmp or /dev/shm
// avoided it. Setting TMPDIR instead is not equivalent: it is inherited by every
// child, which then puts its own temporary files there too.
func WithPreloadDir(dir string) SessionOption {
	return func(s *Session) { s.preloadDir = dir }
}

// WithModeFilter makes the mode a per-process decision: filter is consulted on
// every call to Session.Start and Session.Attach, and its result decides how
// that process is faked. It takes precedence over WithMode, and is itself
// overridden by an explicit Session.StartMode. WithFakeTimeFilter still runs
// first, so a process it excludes gets no fake time in either mode.
//
// A session with both kinds of process behaves as one clock: SetTime, Freeze,
// Advance, Reset, WaitPID, Prune and Close all work across the mix.
// WithTracking and WithTrackingFilter apply only to the processes that end up
// in ModeVDSO.
func WithModeFilter(filter ModeFilter) SessionOption {
	return func(s *Session) { s.modeFilter = filter }
}

// WithLogger makes the session report what it does to l, so that a surprising
// result can be traced without a debugger: which Mode each process got and why, the
// processes it started, attached, followed and dropped, every clock change and how
// many processes it reached, and each failure with the process it concerns.
//
// Routine events are logged at Debug, failures at Warn; the logger's own level
// decides what is kept. Every record carries "component"="faketime". A nil logger
// leaves the session silent, which is the default.
//
// The ptrace layer's step-by-step trace (the same one EPOCHD_PTRACE_DEBUG turns on)
// is also sent to l, at Debug. That trace belongs to the whole process, not to one
// session: the last logger installed by any session wins, and WithLogger(nil) does not
// undo it. It is the layer to look at when a process is left stopped or traced.
//
//	faketime.NewSession(t, faketime.WithLogger(slog.New(slog.NewTextHandler(os.Stderr,
//		&slog.HandlerOptions{Level: slog.LevelDebug}))))
func WithLogger(l *slog.Logger) SessionOption {
	return func(s *Session) {
		if l == nil {
			return
		}
		s.log = l.With("component", "faketime")
		procmem.SetLogger(l)
	}
}

// WithChildWarnings makes the session look, each time its clock changes, for child
// processes that do not follow the change because the session does not track them. It logs
// a warning about each program that has some, once, to the logger from WithLogger or else
// to slog.Default. It is for finding out why a program is on the wrong time.
//
// It changes no clock: use WithTracking to include the children. A child that starts and
// ends between two changes is not noticed. Looking takes some microseconds for each program
// that is not tracked, and longer for one with hundreds of threads.
func WithChildWarnings() SessionOption {
	return func(s *Session) { s.childWarnings = true }
}

// logger returns the session's logger, or one that discards everything.
func (s *Session) logger() *slog.Logger {
	if s.log != nil {
		return s.log
	}
	return nopLogger
}

var nopLogger = applog.Discard()

// WithTracking follows every thread of the program (see WithMainThreadTracking for the
// alternative) and enables automatic fake-time injection into any processes spawned
// via fork, vfork, or exec while the session is active. When this option is
// used, Session.Close must be called when the session is no longer needed to stop the watch goroutine
// and detach ptrace.
//
// This is a single session-wide on/off switch: every process added via
// Session.Start/Session.Attach gets tracking. To decide tracking on a
// per-process basis instead, use WithTrackingFilter.
func WithTracking() SessionOption {
	return func(s *Session) { s.tracking = true }
}

// TrackingFilter decides, for a single process being added to a Session,
// whether it should be started/attached with automatic child-process
// tracking (fork/exec descendants auto-injected) or as a plain, untracked
// handle. path is the resolved executable path — for Session.Start this is
// cmd.Path; for Session.Attach it is read from /proc/<pid>/exe and may be
// empty if it could not be read.
//
// Returning true makes the session call StartWithTracking/AttachWithTracking
// for this process. Returning false makes it call the plain Start/Attach:
// only this one process is faked, its forks and execs are not observed.
type TrackingFilter func(path string) bool

// WithMainThreadTracking is WithTracking, but follows only the main thread of each
// process rather than all of them. Use it for a program that starts threads or receives
// signals at a very high rate, each of which otherwise stops the thread for a fraction
// of a millisecond, or whose other threads a debugger or strace has to attach to.
//
// In exchange, a process started from another thread is only found by looking for new
// processes every 100 ms. Until then it misses changes to the clock, and if it has called
// exec it reads real time. Go programs, among others, start processes from any thread.
//
// Combined with WithTrackingFilter, the filter still decides which processes are tracked.
func WithMainThreadTracking() SessionOption {
	return func(s *Session) { s.tracking, s.mainThreadOnly = true, true }
}

// WithTrackingFilter makes tracking a per-process decision instead of the
// single session-wide on/off switch WithTracking provides: filter is
// consulted on every call to Session.Start and Session.Attach, and its
// return value decides whether that specific process is started/attached
// with tracking. Takes precedence over WithTracking if both are given.
func WithTrackingFilter(filter TrackingFilter) SessionOption {
	return func(s *Session) { s.trackingFilter = filter }
}

// readBinaryPath best-effort reads the resolved executable path of a running
// process from /proc/<pid>/exe. Used by Session.Attach to feed a
// TrackingFilter or FakeTimeFilter. Returns "" if it could not be read (e.g.
// the process has already exited).
func readBinaryPath(pid int) string {
	path, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	return path
}

// FakeTimeFilter decides, for a single process being added to a Session,
// whether it should receive fake time at all. path is the resolved
// executable path — for Session.Start this is cmd.Path; for Session.Attach it
// is read from /proc/<pid>/exe and may be empty if it could not be read.
//
// Returning true injects fake time as usual (still subject to the session's
// TrackingFilter/WithTracking for whether descendants get auto-tracked).
// Returning false skips injection entirely: Session.Start just starts cmd
// normally (no ptrace, real clock, no Handle added) and Session.Attach leaves
// the already-running process untouched (no Handle added). Either way the
// process is not under fake-time control and Session.SetTime/Freeze/Reset
// never touch it.
//
// Deprecated: it is only for WithFakeTimeFilter. It will be removed before v1.0.0.
type FakeTimeFilter func(path string) bool

// WithFakeTimeFilter restricts which processes added to the session receive
// fake time at all, on a per-process basis; see FakeTimeFilter's
// documentation for exact semantics. Without this option, every process
// added via Start/Attach gets fake time, matching prior behaviour. Checked
// before TrackingFilter/WithTracking, which only matter for processes this
// filter accepts.
//
// Deprecated: start the programs that should have the real time yourself, with
// cmd.Start, instead of adding them to the session. It will be removed before v1.0.0.
func WithFakeTimeFilter(filter FakeTimeFilter) SessionOption {
	return func(s *Session) { s.fakeTimeFilter = filter }
}

// ---------------------------------------------------------------------------
// Session
// ---------------------------------------------------------------------------

// Session manages fake time for a group of processes that share the same
// target clock. Processes are added via Start or Attach; all handles are
// updated concurrently on SetTime to minimise the inter-process race window.
type Session struct {
	mu      sync.Mutex
	handles []*Handle
	cmds    map[int]*exec.Cmd // commands added via Start, by pid, until they are waited for; see forgetCmd
	// For advancing mode: effective target = time.Now() + offset.
	// For frozen mode: effective target = frozenAt (constant).
	offset         shift
	frozenAt       time.Time
	frozen         bool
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
	s := &Session{offset: shiftTo(target)}
	for _, o := range opts {
		o(s)
	}
	return s
}

// effectiveTarget returns the current effective fake time for new injections.
func (s *Session) effectiveTarget() time.Time {
	if s.frozen {
		return s.frozenAt
	}
	return s.offset.at(time.Now())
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
	target := s.effectiveTarget()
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
	target, frozen := s.effectiveTarget(), s.frozen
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
	target := s.effectiveTarget()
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
	return s.logClockChange("SetTime", target, s.applyAllLocked(func(h *Handle) error { return h.SetTime(target) }, func(p *preload.Handle) error { return p.SetTime(target) }, func() {
		s.offset = shiftTo(target)
		s.frozenAt = time.Time{}
		s.frozen = false
	}))
}

// Freeze freezes the clock at target for all processes in the session concurrently.
func (s *Session) Freeze(target time.Time) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.freezeLocked(target)
}

func (s *Session) freezeLocked(target time.Time) error {
	return s.logClockChange("Freeze", target, s.applyAllLocked(func(h *Handle) error { return h.Freeze(target) }, func(p *preload.Handle) error { return p.Freeze(target) }, func() {
		s.frozenAt = target
		s.offset = shift{}
		s.frozen = true
	}))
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
	target := s.effectiveTarget().Add(d)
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
	return s.effectiveTarget()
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

// ---------------------------------------------------------------------------
// ChildTracker
// ---------------------------------------------------------------------------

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

	errs := make([]error, len(handles))
	var wg sync.WaitGroup
	for i, h := range handles {
		wg.Add(1)
		go func(i int, h *Handle) {
			defer wg.Done()
			errs[i] = fn(h)
			// A process the tracker follows can be caught between its exec and
			// the watch loop re-hooking it, which takes a few milliseconds; the
			// hooks are verified before every write, so the write is refused
			// rather than landing in the new program's memory. Try again once
			// the loop has put the hooks back. A stray is not re-hooked by an
			// event, so it is dropped below and picked up by the next sweep.
			for try := 0; try < 10 && !stray[i] && errors.Is(errs[i], inject.ErrHooksLost); try++ {
				time.Sleep(20 * time.Millisecond)
				errs[i] = fn(h)
			}
		}(i, h)
	}
	wg.Wait()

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

// handleExec re-injects fake time into pid after it called exec(). pid must be
// stopped at a PTRACE_EVENT_EXEC ptrace-stop. Handles both self-exec
// (pid == c.parentPID, e.g. PEX bootstrap) and fork+exec (pid is a child).
func (c *ChildTracker) handleExec(pid int) {
	// Identify which handle belongs to this PID and what time it should show.
	var target time.Time
	var frozen bool

	if pid == c.parentPID {
		c.Handle.mu.Lock()
		target = c.Handle.effectiveTime()
		frozen = c.Handle.frozen
		c.Handle.mu.Unlock()
	} else {
		c.mu.Lock()
		childH, ok := c.children[pid]
		c.mu.Unlock()
		if !ok {
			// Unknown PID — not tracked; just resume.
			c.tracer.ContPID(pid, 0) //nolint:errcheck
			return
		}
		childH.mu.Lock()
		target = childH.effectiveTime()
		frozen = childH.frozen
		childH.mu.Unlock()
	}

	// Re-inject into the fresh address space. The Tracer temporarily switches
	// its primary tracee to pid and restores it to c.parentPID on return.
	var newIH *inject.Handle
	var err error
	if frozen {
		newIH, err = inject.ReInjectFrozenAfterExec(c.tracer, c.parentPID, pid, target)
	} else {
		newIH, err = inject.ReInjectAtTimeAfterExec(c.tracer, c.parentPID, pid, target)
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
		c.tracer.ContPID(pid, 0) //nolint:errcheck
		return
	}

	// Swap the inject.Handle so future SetTime/Freeze calls write to the new
	// trampoline page in the exec'd address space.
	if pid == c.parentPID {
		c.Handle.mu.Lock()
		c.Handle.h = newIH
		c.Handle.mu.Unlock()
	} else {
		c.mu.Lock()
		childH := c.children[pid]
		c.mu.Unlock()
		childH.mu.Lock()
		childH.h = newIH
		childH.mu.Unlock()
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

// applyAllLocked calls fn on every handle concurrently, writes the session's shared
// preload clock with clock if there is one, and then calls updateState under the
// session lock to commit the new state, whether or not every process was reached.
//
// A process that has gone is not an error: its handle is dropped and the update
// goes on without it. That is decided by looking at the process, not only at the
// error, because what a write to a dead process reports depends on whether it is
// a zombie waiting to be reaped, a recycled pid or already gone. Every other
// per-handle error is joined and returned, naming the pid and the program.
// The caller holds opMu.
func (s *Session) applyAllLocked(fn func(*Handle) error, clock func(*preload.Handle) error, updateState func()) error {
	s.mu.Lock()
	primary := make([]*Handle, len(s.handles))
	copy(primary, s.handles)
	var extra []*Handle
	for _, ct := range s.trackers {
		extra = append(extra, ct.Children()...)
	}
	pre := s.pre
	s.mu.Unlock()

	all := append(primary, extra...)
	nPrimary := len(primary)
	errs := make([]error, len(all))
	var wg sync.WaitGroup
	for i, h := range all {
		wg.Add(1)
		go func(i int, h *Handle) {
			defer wg.Done()
			errs[i] = fn(h)
			// A tracker child caught between its exec and being re-hooked: give
			// the tracker's watch loop the few milliseconds it needs (see
			// ChildTracker.applyAll). For a handle nobody tracks, hooks lost to
			// an exec are a real error and are reported.
			for try := 0; try < 10 && i >= nPrimary && errors.Is(errs[i], inject.ErrHooksLost); try++ {
				time.Sleep(20 * time.Millisecond)
				errs[i] = fn(h)
			}
		}(i, h)
	}
	wg.Wait()

	// Collect dead primary handles and remove them. Tracker children are managed
	// by the watchLoop; just clear their ESRCH errors.
	var dead []*Handle
	for i, h := range primary {
		if errs[i] == nil {
			continue
		}
		if errors.Is(errs[i], unix.ESRCH) || !h.IsAlive() {
			dead = append(dead, h)
			errs[i] = nil
			continue
		}
		errs[i] = fmt.Errorf("pid %d (%s): %w", h.PID(), h.describe(), errs[i])
	}
	for i, h := range extra {
		// A tracker child that has gone, or a stray that exec'd and lost its
		// hooks, is for the tracker to deal with (see sweepStrays), not an error.
		if e := errs[len(primary)+i]; errors.Is(e, unix.ESRCH) || errors.Is(e, inject.ErrHooksLost) {
			errs[len(primary)+i] = nil
		} else if e != nil {
			errs[len(primary)+i] = fmt.Errorf("pid %d (%s): %w", h.PID(), h.describe(), e)
		}
	}
	if len(dead) > 0 {
		s.mu.Lock()
		live := make([]*Handle, 0, len(s.handles))
		for _, h := range s.handles {
			pruned := false
			for _, d := range dead {
				if d == h {
					pruned = true
					break
				}
			}
			if !pruned {
				live = append(live, h)
			}
		}
		s.handles = live
		s.mu.Unlock()
	}

	// The preload clock belongs to the session, not to any one process: write it
	// even when every process that used it has gone, since descendants of those
	// processes still read it.
	if pre != nil && clock != nil {
		if err := clock(pre); err != nil {
			errs = append(errs, fmt.Errorf("preload clock: %w", err))
		}
	}

	// The session's own clock is committed even when some process could not be
	// reached. It has to agree with the shared preload clock, which was written
	// above, and with every process that was reached, or the next Advance or Start
	// would build on a time nothing is on. The error says who was missed.
	s.mu.Lock()
	updateState()
	s.gen++
	s.mu.Unlock()

	if err := errors.Join(errs...); err != nil {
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

// shift is how far a clock is from the real one, as whole seconds and nanoseconds.
// It is deliberately not a time.Duration: that holds at most about 292 years in
// either direction and saturates silently, so a target in the year 2500 (or the
// zero time.Time) would have been given the wrong offset.
type shift struct{ sec, nsec int64 }

// shiftTo is the shift that makes the real clock read target right now.
func shiftTo(target time.Time) shift {
	sec, nsec := trampoline.Offset(target, time.Now())
	return shift{sec, nsec}
}

// at returns what a clock this far from the real one reads when the real one
// reads now. time.Unix accepts a nanosecond count outside [0, 1e9).
func (s shift) at(now time.Time) time.Time {
	return time.Unix(now.Unix()+s.sec, int64(now.Nanosecond())+s.nsec)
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
