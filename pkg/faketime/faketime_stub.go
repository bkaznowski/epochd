//go:build !(linux && (amd64 || arm64))

// Package faketime injects fake time into local (non-Kubernetes) processes.
// This stub is compiled everywhere except Linux on amd64 and arm64 (macOS, Windows, other
// architectures, where the injection machinery does not exist); it has the same API
// as the real package so that code that builds on a Linux CI machine also builds on a
// developer's laptop, and every operation that would start or change a process returns
// an error saying so. A test in this package checks that the two stay in step.
package faketime

import (
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/diag"
)

var errNotSupported = errors.New("faketime: not supported on this platform (Linux on amd64 and arm64 only)")

// ErrNotInterposable is returned (wrapped) on Linux for a binary that LD_PRELOAD cannot affect.
var ErrNotInterposable = errors.New("preload: binary cannot be affected by LD_PRELOAD")

// ErrPreloadLoaded is returned by the Attach functions on Linux for a process that
// already has the epochd preload library loaded. It exists here so that code that
// tests for it compiles everywhere.
var ErrPreloadLoaded = errors.New("faketime: the process already has the epochd preload library loaded, so its clock is faked; attaching would shift it twice")

// Handle holds an active time injection. On non-Linux platforms all operations return errors.
//
// Deprecated: use a Session. It will be removed before v1.0.0.
type Handle struct{}

// Session manages fake time for a group of processes. On non-Linux platforms all operations return errors.
type Session struct{}

// SessionOption configures a Session.
type SessionOption func(*Session)

// Mode selects how a Session fakes the clock. On non-Linux platforms it is
// accepted but has no effect.
type Mode int

const (
	// ModeVDSO fakes the clock with ptrace and a patched vDSO (the default).
	ModeVDSO Mode = iota
	// ModePreload fakes the clock with an LD_PRELOAD library.
	ModePreload
	// ModePreloadEnv is ModePreload without the check of the launched binary.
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
	return "unknown"
}

// WithMode returns a SessionOption that selects the mode. On non-Linux
// platforms it is accepted but has no effect.
func WithMode(_ Mode) SessionOption { return func(*Session) {} }

// ModeFilter decides which Mode fakes a single process's clock. On non-Linux
// platforms it is accepted but never called.
type ModeFilter func(path string) Mode

// WithModeFilter returns a SessionOption that decides the mode per process. On
// non-Linux platforms it is accepted but has no effect.
func WithModeFilter(_ ModeFilter) SessionOption { return func(*Session) {} }

// TrackingFilter decides whether a process being added to a Session should be
// started/attached with tracking. On non-Linux platforms it is accepted but
// never called.
type TrackingFilter func(path string) bool

// WithTracking returns a SessionOption that enables child-process tracking.
// On non-Linux platforms it is accepted but has no effect.
func WithTracking() SessionOption { return func(*Session) {} }

// WithMainThreadTracking is not supported on this platform.
func WithMainThreadTracking() SessionOption { return func(*Session) {} }

// WithTrackingFilter returns a SessionOption that decides tracking per
// process. On non-Linux platforms it is accepted but has no effect.
func WithTrackingFilter(_ TrackingFilter) SessionOption { return func(*Session) {} }

// FakeTimeFilter decides whether a process being added to a Session should
// receive fake time at all. On non-Linux platforms it is accepted but never
// called.
//
// Deprecated: it is only for WithFakeTimeFilter. It will be removed before v1.0.0.
type FakeTimeFilter func(path string) bool

// WithFakeTimeFilter returns a SessionOption that decides per process whether
// fake time is injected at all. On non-Linux platforms it is accepted but has
// no effect.
//
// Deprecated: start the programs that should have the real time yourself, with
// cmd.Start, instead of adding them to the session. It will be removed before v1.0.0.
func WithFakeTimeFilter(_ FakeTimeFilter) SessionOption { return func(*Session) {} }

func (h *Handle) PID() int                 { return 0 }
func (h *Handle) IsAlive() bool            { return false }
func (h *Handle) IsFrozen() bool           { return false }
func (h *Handle) EffectiveTime() time.Time { return time.Time{} }

// Deprecated: use a Session, and Session.Start. It will be removed before v1.0.0.
func Start(_ *exec.Cmd, _ time.Time) (*Handle, error) { return nil, errNotSupported }

// Deprecated: use a Session, and call Session.Freeze before Session.Start. It will be removed before v1.0.0.
func StartFrozen(_ *exec.Cmd, _ time.Time) (*Handle, error) { return nil, errNotSupported }

// Deprecated: use a Session with WithMode(ModePreload), and Session.Start. It will be removed before v1.0.0.
func StartPreload(_ *exec.Cmd, _ time.Time) (*Handle, error) {
	return nil, errNotSupported
}

// Deprecated: use a Session with WithMode(ModePreload), and call Session.Freeze
// before Session.Start. It will be removed before v1.0.0.
func StartFrozenPreload(_ *exec.Cmd, _ time.Time) (*Handle, error) {
	return nil, errNotSupported
}
func (h *Handle) Close() error { return nil }

// Deprecated: use a Session, and Session.Attach. It will be removed before v1.0.0.
func Attach(_ int, _ time.Time) (*Handle, error) { return nil, errNotSupported }

// Deprecated: use a Session, and call Session.Freeze before Session.Attach. It will be removed before v1.0.0.
func AttachFrozen(_ int, _ time.Time) (*Handle, error) { return nil, errNotSupported }
func (h *Handle) SetTime(_ time.Time) error            { return errNotSupported }
func (h *Handle) Freeze(_ time.Time) error             { return errNotSupported }
func (h *Handle) Reset() error                         { return errNotSupported }

func NewSession(_ time.Time, _ ...SessionOption) *Session { return &Session{} }
func (s *Session) Start(_ *exec.Cmd) error                { return errNotSupported }
func (s *Session) StartMode(_ *exec.Cmd, _ Mode) error    { return errNotSupported }
func (s *Session) Attach(_ int) error                     { return errNotSupported }
func (s *Session) SetTime(_ time.Time) error              { return errNotSupported }
func (s *Session) Freeze(_ time.Time) error               { return errNotSupported }
func (s *Session) Reset() error                           { return errNotSupported }
func (s *Session) Close() error                           { return nil }
func (s *Session) Prune() int                             { return 0 }
func (s *Session) ForgetWait(int) bool                    { return false }
func (s *Session) IsFrozen() bool                         { return false }
func (s *Session) EffectiveTime() time.Time               { return time.Time{} }

// PreloadAttached reports how many processes loaded the preload library. There are none on
// this platform.
func (s *Session) PreloadAttached() (n int, ok bool) { return 0, false }

func (s *Session) PIDs() []int { return nil }

// Deprecated: use len(s.PIDs()). It will be removed before v1.0.0.
func (s *Session) Len() int { return 0 }

// WithProcess skips the test on non-Linux platforms.
//
// Deprecated: use NewTestSession, and Session.Start. It will be removed before v1.0.0.
func WithProcess(t *testing.T, _ *exec.Cmd, _ time.Time, _ func(*testing.T, *Handle)) {
	t.Helper()
	t.Skip("faketime: not supported on this platform (Linux only)")
}

// WithFrozenProcess skips the test on non-Linux platforms.
//
// Deprecated: use NewTestSession, and call Session.Freeze before Session.Start. It will be removed before v1.0.0.
func WithFrozenProcess(t *testing.T, _ *exec.Cmd, _ time.Time, _ func(*testing.T, *Handle)) {
	t.Helper()
	t.Skip("faketime: not supported on this platform (Linux only)")
}

// WithPID skips the test on non-Linux platforms.
//
// Deprecated: use NewTestSession, and Session.Attach. It will be removed before v1.0.0.
func WithPID(t *testing.T, _ int, _ time.Time, _ func(*testing.T, *Handle)) {
	t.Helper()
	t.Skip("faketime: not supported on this platform (Linux only)")
}

// WithFrozenPID skips the test on non-Linux platforms.
//
// Deprecated: use NewTestSession, and call Session.Freeze before Session.Attach. It will be removed before v1.0.0.
func WithFrozenPID(t *testing.T, _ int, _ time.Time, _ func(*testing.T, *Handle)) {
	t.Helper()
	t.Skip("faketime: not supported on this platform (Linux only)")
}

// WithFrozenChildTracker skips the test on non-Linux platforms.
//
// Deprecated: use NewTestSession, which tracks child processes, and call
// Session.Freeze before Session.Start. It will be removed before v1.0.0.
func WithFrozenChildTracker(t *testing.T, _ *exec.Cmd, _ time.Time, _ func(*testing.T, *ChildTracker)) {
	t.Helper()
	t.Skip("faketime: not supported on this platform (Linux only)")
}

// WithChildTracker skips the test on non-Linux platforms.
//
// Deprecated: use NewTestSession, which tracks child processes, and Session.Start. It will be removed before v1.0.0.
func WithChildTracker(t *testing.T, _ *exec.Cmd, _ time.Time, _ func(*testing.T, *ChildTracker)) {
	t.Helper()
	t.Skip("faketime: not supported on this platform (Linux only)")
}

// NewTestSession skips the test on non-Linux platforms.
func NewTestSession(tb testing.TB, _ time.Time, _ ...SessionOption) *Session {
	tb.Helper()
	tb.Skip("faketime: not supported on this platform (Linux only)")
	return nil
}

// WithSession skips the test on non-Linux platforms.
//
// Deprecated: use NewTestSession. It will be removed before v1.0.0.
func WithSession(t *testing.T, _ time.Time, _ func(*Session) error, _ func(*testing.T, *Session), _ ...SessionOption) {
	t.Helper()
	t.Skip("faketime: not supported on this platform (Linux only)")
}

// ChildTracker stubs — on non-Linux platforms construction always returns an error.
//
// Deprecated: use a Session with WithTracking. It will be removed before v1.0.0.
type ChildTracker struct{ Handle *Handle }

// Deprecated: use a Session with WithTracking, and Session.Start. It will be removed before v1.0.0.
func StartWithTracking(_ *exec.Cmd, _ time.Time) (*ChildTracker, error) {
	return nil, errNotSupported
}

// Deprecated: use a Session with WithTracking, and call Session.Freeze before
// Session.Start. It will be removed before v1.0.0.
func StartFrozenWithTracking(_ *exec.Cmd, _ time.Time) (*ChildTracker, error) {
	return nil, errNotSupported
}

// Deprecated: use a Session with WithTracking, and Session.Attach. It will be removed before v1.0.0.
func AttachWithTracking(_ int, _ time.Time) (*ChildTracker, error) {
	return nil, errNotSupported
}

// Deprecated: use a Session with WithTracking, and call Session.Freeze before
// Session.Attach. It will be removed before v1.0.0.
func AttachFrozenWithTracking(_ int, _ time.Time) (*ChildTracker, error) {
	return nil, errNotSupported
}
func (c *ChildTracker) IsFrozen() bool                { return false }
func (c *ChildTracker) PIDs() []int                   { return nil }
func (c *ChildTracker) Children() []*Handle           { return nil }
func (c *ChildTracker) SetTime(_ time.Time) error     { return errNotSupported }
func (c *ChildTracker) Freeze(_ time.Time) error      { return errNotSupported }
func (c *ChildTracker) Advance(_ time.Duration) error { return errNotSupported }
func (c *ChildTracker) Reset() error                  { return errNotSupported }
func (c *ChildTracker) Err() error                    { return errNotSupported }
func (c *ChildTracker) Close() error                  { return nil }

// WithAutoMode returns a SessionOption that picks the mode per process. On
// platforms without injection it is accepted but has no effect.
func WithAutoMode() SessionOption { return func(*Session) {} }

// WithAutoModeLenient is the lenient variant of WithAutoMode. On platforms
// without injection it is accepted but has no effect.
//
// Deprecated: use WithAutoMode, with Session.StartMode for the programs that need
// another mode, or WithModeFilter. It will be removed before v1.0.0.
func WithAutoModeLenient() SessionOption { return func(*Session) {} }

// WithPreloadDir sets where the preload library is extracted. On platforms
// without injection it is accepted but has no effect.
func WithPreloadDir(_ string) SessionOption { return func(*Session) {} }

// WithLogger makes the session log what it does. On platforms without injection it is
// accepted but has no effect.
func WithLogger(_ *slog.Logger) SessionOption { return func(*Session) {} }
func WithChildWarnings() SessionOption        { return func(*Session) {} }

// Diagnose reports that the fake clock does not exist on this platform.
func Diagnose(opts diag.Options) diag.Report { return diag.Run(opts) }

// Advance shifts the clock. It is not supported on this platform.
func (h *Handle) Advance(_ time.Duration) error { return errNotSupported }

// PreloadAttached reports how many processes loaded the preload library; on
// this platform there is no preload clock, so ok is false.
func (h *Handle) PreloadAttached() (n int, ok bool) { return 0, false }

// Advance shifts the session's clock. It is not supported on this platform.
func (s *Session) Advance(_ time.Duration) error { return errNotSupported }

// WaitPID waits for a process the session started. It is not supported on this
// platform. The status type is syscall.WaitStatus here and unix.WaitStatus on
// Linux; both have the same methods (Exited, ExitStatus, Signaled, ...).
func (s *Session) WaitPID(_ int) (ws syscall.WaitStatus, err error) { return ws, errNotSupported }

// Stop stops a program that the session started. It is not supported on this platform.
func (s *Session) Stop(_ *exec.Cmd, _ os.Signal) error { return errNotSupported }

// Wait waits for the tracked process to exit. It is not supported on this
// platform; see Session.WaitPID for the status type.
func (c *ChildTracker) Wait() (ws syscall.WaitStatus, err error) { return ws, errNotSupported }
