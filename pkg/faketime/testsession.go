//go:build linux && (amd64 || arm64)

package faketime

import (
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"
)

// leftoverTimeout is how long NewTestSession's cleanup gives child processes that their
// program left behind to stop, before it kills them.
const leftoverTimeout = 2 * time.Second

// NewTestSession returns a session for one test, with its clock at target:
//
//	s := faketime.NewTestSession(t, target)
//	if err := s.Start(exec.Command("./myservice")); err != nil {
//		t.Fatal(err)
//	}
//	s.Advance(24 * time.Hour)
//
// It has tracking on, so the processes that a program starts are on the same clock. See
// WithTracking for what that changes. To choose for each program, pass WithTrackingFilter.
//
// When the test ends, the programs that the session started are stopped with SIGTERM, and
// so are the child processes it tracks that are still there. A program that has not exited
// 10 seconds later is killed. Processes that the session attached to go back to the real
// clock and keep running. To stop a program in another way, or in a certain order, call
// Stop yourself, before the test ends or in a tb.Cleanup.
func NewTestSession(tb testing.TB, target time.Time, opts ...SessionOption) *Session {
	tb.Helper()
	s := NewSession(target, append([]SessionOption{WithTracking()}, opts...)...)
	tb.Cleanup(func() { s.cleanUpTest(tb) })
	return s
}

func (s *Session) cleanUpTest(tb testing.TB) {
	tb.Helper()
	s.mu.Lock()
	var cmds []*exec.Cmd
	for _, cmd := range s.cmds {
		cmds = append(cmds, cmd)
	}
	var started []*ChildTracker
	for _, ct := range s.trackers {
		if ct.started {
			started = append(started, ct)
		}
	}
	s.mu.Unlock()

	errs := make([]error, len(cmds))
	var wg sync.WaitGroup
	for i, cmd := range cmds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.Stop(cmd, syscall.SIGTERM)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			tb.Logf("faketime.NewTestSession: cleanup: %v", err)
		}
	}
	stopLeftovers(started)

	if err := s.Reset(); err != nil {
		tb.Logf("faketime.NewTestSession: cleanup Reset: %v", err)
	}
	if err := s.Close(); err != nil {
		tb.Logf("faketime.NewTestSession: cleanup Close: %v", err)
	}
}

// stopLeftovers stops the child processes that these trackers still follow. A process stays
// on its tracker's list until the tracker has seen it exit, so none of the pids can have
// been given to another process.
func stopLeftovers(trackers []*ChildTracker) {
	signal := func(sig syscall.Signal) (n int) {
		for _, ct := range trackers {
			for _, h := range ct.Children() {
				if processRunning(h.PID()) {
					n++
					if sig != 0 {
						syscall.Kill(h.PID(), sig) //nolint:errcheck
					}
				}
			}
		}
		return n
	}
	if signal(syscall.SIGTERM) == 0 {
		return
	}
	for end := time.Now().Add(leftoverTimeout); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if signal(0) == 0 {
			return
		}
	}
	signal(syscall.SIGKILL)
}
