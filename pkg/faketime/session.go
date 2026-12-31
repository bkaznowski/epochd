//go:build linux && (amd64 || arm64)

package faketime

import (
	"log/slog"
	"os/exec"
	"sync"
	"time"

	"github.com/bkaznowski/epochd/internal/preload"
)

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
	cmdWaiters     map[int]*cmdWaiter // keyed by pid, allocated on cancellation setup or first wait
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
