//go:build linux && (amd64 || arm64)

package faketime

import (
	"errors"
	"fmt"
	"os/exec"

	"github.com/bkaznowski/epochd/internal/preload"
)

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
func (s *Session) startSessionPreload(cmd *exec.Cmd, k clock, unchecked bool) (*handle, error) {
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
	return newPreloadHandle(pre, cmd.Process.Pid, k), nil
}

// ErrNotInterposable is returned (wrapped) by Session.Start in ModePreload, for a program that
// LD_PRELOAD cannot affect: a Go or static binary, or one for another architecture. Go and
// static binaries need ModeVDSO. A script is not refused, as most of them run programs that
// load the library. Nor is a setuid program, as whether it does depends on who starts it.
var ErrNotInterposable = preload.ErrNotInterposable

// ErrPreloadLoaded is returned (wrapped) by Session.Attach for a process that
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
