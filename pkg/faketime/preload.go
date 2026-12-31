//go:build linux && (amd64 || arm64)

package faketime

import (
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/bkaznowski/epochd/internal/preload"
)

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
