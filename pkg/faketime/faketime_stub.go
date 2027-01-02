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

// ErrPreloadLoaded is returned by Session.Attach on Linux for a process that
// already has the epochd preload library loaded. It exists here so that code that
// tests for it compiles everywhere.
var ErrPreloadLoaded = errors.New("faketime: the process already has the epochd preload library loaded, so its clock is faked; attaching would shift it twice")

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

func NewSession(_ time.Time, _ ...SessionOption) *Session { return &Session{} }
func (s *Session) Start(_ *exec.Cmd) error                { return errNotSupported }
func (s *Session) StartMode(_ *exec.Cmd, _ Mode) error    { return errNotSupported }
func (s *Session) Attach(_ int) error                     { return errNotSupported }
func (s *Session) SetTime(_ time.Time) error              { return errNotSupported }
func (s *Session) Freeze(_ time.Time) error               { return errNotSupported }
func (s *Session) Reset() error                           { return errNotSupported }
func (s *Session) Close() error                           { return nil }
func (s *Session) Prune() int                             { return 0 }
func (s *Session) IsFrozen() bool                         { return false }
func (s *Session) EffectiveTime() time.Time               { return time.Time{} }

// PreloadAttached reports how many processes loaded the preload library. There are none on
// this platform.
func (s *Session) PreloadAttached() (n int, ok bool) { return 0, false }

func (s *Session) PIDs() []int { return nil }

// NewTestSession skips the test on non-Linux platforms.
func NewTestSession(tb testing.TB, _ time.Time, _ ...SessionOption) *Session {
	tb.Helper()
	tb.Skip("faketime: not supported on this platform (Linux only)")
	return nil
}

// WithAutoMode returns a SessionOption that picks the mode per process. On
// platforms without injection it is accepted but has no effect.
func WithAutoMode() SessionOption { return func(*Session) {} }

// WithPreloadDir sets where the preload library is extracted. On platforms
// without injection it is accepted but has no effect.
func WithPreloadDir(_ string) SessionOption { return func(*Session) {} }

// WithLogger makes the session log what it does. On platforms without injection it is
// accepted but has no effect.
func WithLogger(_ *slog.Logger) SessionOption { return func(*Session) {} }
func WithChildWarnings() SessionOption        { return func(*Session) {} }

// Diagnose reports that the fake clock does not exist on this platform.
func Diagnose(opts diag.Options) diag.Report { return diag.Run(opts) }

// Advance shifts the session's clock. It is not supported on this platform.
func (s *Session) Advance(_ time.Duration) error { return errNotSupported }

// WaitPID waits for a process the session started. It is not supported on this
// platform. The status type is syscall.WaitStatus here and unix.WaitStatus on
// Linux; both have the same methods (Exited, ExitStatus, Signaled, ...).
func (s *Session) WaitPID(_ int) (ws syscall.WaitStatus, err error) { return ws, errNotSupported }

// Stop stops a program that the session started. It is not supported on this platform.
func (s *Session) Stop(_ *exec.Cmd, _ os.Signal) error { return errNotSupported }
