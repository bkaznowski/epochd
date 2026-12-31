//go:build linux && (amd64 || arm64)

package faketime

import (
	"fmt"
	"log/slog"
	"os"

	applog "github.com/bkaznowski/epochd/internal/log"
	"github.com/bkaznowski/epochd/internal/preload"
	"github.com/bkaznowski/epochd/internal/procmem"
)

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
// can fake the clock of all of them; combine with WithTracking so their children are
// followed. But Linux ignores the setuid bit, and file capabilities, of a program that is
// traced by a process without CAP_SYS_PTRACE. Such a program, sudo for example, then runs
// without its extra rights, also when a program that is tracked starts it. What auto mode cannot see is a dynamic binary that later execs a Go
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
	m, _ := pickModeWhy(path, path, attach, explicit, def, filter, auto)
	return m
}

// pickModeWhy is pickMode that also says why, for the session's debug log: which rule
// decided, and for auto mode what the binary was classified as. file is where the program
// can be read, which path does not say when it is relative to the command's own directory.
func pickModeWhy(path, file string, attach bool, explicit *Mode, def Mode, filter ModeFilter, auto autoPolicy) (Mode, string) {
	switch {
	case explicit != nil:
		return *explicit, "StartMode"
	case filter != nil:
		return filter(path), "WithModeFilter"
	case auto != autoOff:
		if attach {
			return ModeVDSO, "auto: a running process can only be attached with vdso"
		}
		kind := preload.Classify(file)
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
// process it starts, and creates dir if it does not exist. A relative dir is relative
// to this process's working directory. A path with white space or a colon in it is an
// error, because LD_PRELOAD cannot name it.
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
// Without CAP_SYS_PTRACE, setuid programs that a tracked program starts run without their
// extra rights: see WithAutoMode.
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
// exec it reads real time. So does a process that calls exec itself from another thread.
// Go programs, among others, do both from any thread.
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
// It must not call Close on the session, which waits for the Start or Attach.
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
