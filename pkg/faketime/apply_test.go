//go:build linux && (amd64 || arm64)

package faketime

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/procmem"
	"github.com/bkaznowski/epochd/internal/trampoline"
	"golang.org/x/sys/unix"
)

var (
	in2030 = time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	in2040 = time.Date(2040, 6, 1, 0, 0, 0, 0, time.UTC)
)

// clockIn reads from the memory of pid what its clock says. ok is false if pid has no
// fake clock.
func clockIn(pid int) (now time.Time, ok bool) {
	h, err := inject.Adopt(pid)
	if err != nil {
		return time.Time{}, false
	}
	b := make([]byte, trampoline.StateSize)
	if _, err := procmem.ReadMem(pid, h.StateAddr, b); err != nil {
		return time.Time{}, false
	}
	sec, nsec, mask, _, err := trampoline.DecodeState(b)
	if err != nil {
		return time.Time{}, false
	}
	if mask == trampoline.MaskFrozen {
		return time.Unix(sec, nsec).UTC(), true
	}
	return shift{sec, nsec}.at(time.Now()).UTC(), true
}

func inYear(pid, year int) bool {
	now, ok := clockIn(pid)
	return ok && now.Year() == year
}

// eventually waits for something that is only a matter of time.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting: %s", what)
		}
	}
}

// startWith starts a program and returns a pipe to its standard input and one from its
// standard output.
func startWith(t *testing.T, s *Session, cmd *exec.Cmd) (io.Writer, *bufio.Reader) {
	t.Helper()
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() }) //nolint:errcheck
	cmd.Stdout = w
	err = s.Start(cmd)
	w.Close() //nolint:errcheck
	if err != nil {
		t.Fatal(err)
	}
	return in, bufio.NewReader(r)
}

// A child that was forked just before a change of the clock, and that the tracker only
// hears of after it, must be on the new clock from its first instruction. It has a copy of
// the old one, and as it does not exec, nothing else would ever correct it.
func TestClockChangeBeforeAForkIsHandled(t *testing.T) {
	for name, change := range map[string]func(*Session) error{
		"SetTime": func(s *Session) error { return s.SetTime(in2040) },
		"Freeze":  func(s *Session) error { return s.Freeze(in2040) },
		"Advance": func(s *Session) error { return s.Advance(in2040.Sub(in2030)) },
	} {
		t.Run(name, func(t *testing.T) {
			// The tracker is kept busy with the exec of sleep, so that the fork waits.
			busy, changed := make(chan struct{}), make(chan struct{})
			var once sync.Once
			hold := func(pid int, hooked bool) {
				if processName(pid) == "sleep" {
					once.Do(func() { close(busy); <-changed })
				}
			}
			testDuringRehook.Store(&hold)
			defer testDuringRehook.Store(nil)

			s := NewTestSession(t, in2030)
			release := sync.OnceFunc(func() { close(changed) })
			t.Cleanup(release) // before the session's own, which waits for the tracker
			cmd := exec.Command("sh", "-c", `sleep 60 & read x; (echo up; read y; :); exit 0`)
			in, out := startWith(t, s, cmd)
			<-busy
			fmt.Fprintln(in, "fork") //nolint:errcheck
			var child int
			eventually(t, "the fork", func() bool {
				for _, pid := range childrenOf(cmd.Process.Pid) {
					if processName(pid) == "sh" {
						child = pid
					}
				}
				return child != 0
			})

			if err := change(s); err != nil {
				t.Errorf("the change reported %v", err)
			}
			release()
			if line, err := out.ReadString('\n'); line != "up\n" {
				t.Fatalf("the child printed %q, %v", line, err)
			}
			if now, ok := clockIn(child); !ok || now.Year() != 2040 {
				t.Errorf("the child runs on %v (hooked: %t), want 2040", now, ok)
			}
			fmt.Fprintln(in, "exit") //nolint:errcheck
			if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
				t.Error(err)
			}
		})
	}
}

// The same without holding anything up: a program that forks all the time, and never
// execs, while the clock keeps changing.
func TestClockChangesWhileForking(t *testing.T) {
	const children = 150
	s := NewTestSession(t, in2030)
	// Each child waits for the end of its standard input.
	cmd := exec.Command("sh", "-c", fmt.Sprintf(`
i=0
while [ $i -lt %d ]; do
	(read x) <&3 &
	i=$((i+1))
done 3<&0
echo forked
wait`, children))
	_, out := startWith(t, s, cmd)
	forked := make(chan error, 1)
	go func() {
		_, err := out.ReadString('\n')
		forked <- err
	}()
	year := 2030
	for done := false; !done; {
		select {
		case err := <-forked:
			if err != nil {
				t.Fatal(err)
			}
			done = true
		default:
			if year++; year > 2090 {
				year = 2030
			}
			if err := s.SetTime(in2030.AddDate(year-2030, 0, 0)); err != nil {
				t.Error(err)
			}
		}
	}
	got := s.trackers[0].Children()
	if len(got) != children {
		t.Errorf("the tracker follows %d children, want %d", len(got), children)
	}
	for _, h := range got {
		if now, ok := clockIn(h.PID()); !ok || now.Year() != year {
			t.Errorf("a child is on %v (hooked: %t), want the year %d", now, ok, year)
		}
	}
}

// A process found by the sweep is running already. If the clock changes after the sweep has
// read it and before the process is in the books, neither may leave it on the old one.
func TestClockChangeWhileAStrayIsAdopted(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := NewTestSession(t, in2030, WithMainThreadTracking())
	found := make(chan int, 1)
	var once sync.Once
	change := func(pid int) {
		// Go also starts a child that exits at once, to try out what the kernel can do.
		if processName(pid) != "sh" {
			return
		}
		once.Do(func() {
			if err := s.SetTime(in2040); err != nil {
				t.Errorf("SetTime: %v", err)
			}
			found <- pid
		})
	}
	testBeforeStrayKnown.Store(&change)
	defer testBeforeStrayKnown.Store(nil)

	cmd := exec.Command(exe, "-test.run=TestFaketimeForkerHelper", "-test.v")
	cmd.Env = append(os.Environ(), forkerEnv+"=1", forkerShellEnv+"=1")
	killGroup(t, cmd)
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	select {
	case pid := <-found:
		eventually(t, "the child to be on the new clock", func() bool { return inYear(pid, 2040) })
	case <-time.After(30 * time.Second):
		t.Skip("every child happened to fork from an attached thread; nothing to exercise")
	}
}

const execThreadEnv = "EPOCHD_FAKETIME_EXEC_THREAD"

// TestFaketimeExecThreadHelper replaces its program from a thread that is not the main one.
func TestFaketimeExecThreadHelper(t *testing.T) {
	if os.Getenv(execThreadEnv) != "1" {
		t.Skip()
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	for {
		go func() {
			runtime.LockOSThread()
			if unix.Gettid() == os.Getpid() {
				select {} // the main thread: keep it, and let the next goroutine have another
			}
			syscall.Exec(sleep, []string{"sleep", "60"}, os.Environ()) //nolint:errcheck
		}()
		time.Sleep(50 * time.Millisecond)
	}
}

// With only the main thread followed, no event reports an exec from another one, which
// takes over the pid. The sweep must notice that, for the program itself and for a child.
func TestMainThreadTrackingFollowsExecFromAnotherThread(t *testing.T) {
	needTool(t, "sleep")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"itself", "child"} {
		t.Run(who, func(t *testing.T) {
			s := NewTestSession(t, in2030, WithMainThreadTracking())
			cmd := exec.Command(exe, "-test.run=TestFaketimeExecThreadHelper")
			if who == "child" {
				cmd = exec.Command("sh", "-c", `"$0" -test.run=TestFaketimeExecThreadHelper & wait`, exe)
			}
			cmd.Env = append(os.Environ(), execThreadEnv+"=1")
			killGroup(t, cmd)
			if err := s.Start(cmd); err != nil {
				t.Fatal(err)
			}
			var pid int
			eventually(t, "the new program to be hooked", func() bool {
				for _, p := range s.trackers[0].trackedPIDs() {
					if processName(p) == "sleep" && inYear(p, 2030) {
						pid = p
					}
				}
				return pid != 0
			})
			if err := s.SetTime(in2040); err != nil {
				t.Errorf("SetTime: %v", err)
			}
			// Not at once: the sweep may not have recorded the new hooks yet.
			eventually(t, "the new program to follow SetTime", func() bool { return inYear(pid, 2040) })
		})
	}
}

// A change is worked out once. One process that takes long to reach must not leave the
// session, and with it all that is started later, behind the others.
func TestSlowProcessDoesNotDelayTheSession(t *testing.T) {
	needTool(t, "sleep")
	s := NewSession(in2030)
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	for range 2 {
		cmd := exec.Command("sleep", "60")
		if err := s.Start(cmd); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Stop(cmd, syscall.SIGKILL) }) //nolint:errcheck
	}
	slow, fast := s.handles[0], s.handles[1]

	const held = time.Second
	slow.mu.Lock() // the write to it waits for this
	done := make(chan error, 1)
	go func() { done <- s.SetTime(in2040) }()
	eventually(t, "the other process", func() bool { return inYear(fast.PID(), 2040) })
	time.Sleep(held)
	slow.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s.clock != fast.clock || s.clock != slow.clock {
		t.Errorf("the session is on %+v, and its processes on %+v and %+v", s.clock, fast.clock, slow.clock)
	}
	a, _ := clockIn(fast.PID())
	b, _ := clockIn(slow.PID())
	if d := a.Sub(b).Abs(); d > held/2 {
		t.Errorf("the processes are %v apart", d)
	}

	// Nor does a change that is relative to the clock lose anything, however often.
	before := s.offset
	for range 50 {
		if err := errors.Join(s.Advance(1500*time.Millisecond), s.Advance(-1500*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	if now := time.Now(); !s.offset.at(now).Equal(before.at(now)) {
		t.Errorf("advancing there and back moved the clock from %+v to %+v", before, s.offset)
	}

	cmd := exec.Command("sleep", "60")
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Stop(cmd, syscall.SIGKILL) }) //nolint:errcheck
	if h := s.handles[2]; h.clock != s.clock {
		t.Errorf("a new process was started on %+v, and the session is on %+v", h.clock, s.clock)
	}
}

func TestClockAdd(t *testing.T) {
	now := time.Now()
	for _, start := range []time.Time{in2030, {}, time.Date(2600, 1, 1, 0, 0, 0, 999999999, time.UTC)} {
		for _, d := range []time.Duration{0, 1, -1, 999999999, -999999999, 36 * time.Hour, -400 * 24 * time.Hour, 1<<63 - 1} {
			running := clock{offset: shiftTo(start)}
			frozen := clockAt(start, true)
			for range 3 {
				want, wantFrozen := running.offset.at(now).Add(d), frozen.frozenAt.Add(d)
				running, frozen = running.shifted(d), frozen.shifted(d)
				if got := running.offset.at(now); !got.Equal(want) {
					t.Fatalf("%v + %v = %v, want %v", start, d, got, want)
				}
				if !frozen.frozenAt.Equal(wantFrozen) || !frozen.frozen {
					t.Fatalf("frozen %v + %v = %+v", start, d, frozen)
				}
			}
		}
	}
}

// Whatever has been closed already can be closed again: a deferred Close beside the cleanup
// of NewTestSession, for one.
func TestCloseTwice(t *testing.T) {
	needTool(t, "sleep")
	t.Run("NewTestSession", func(t *testing.T) {
		s := NewTestSession(t, in2030)
		defer s.Close() //nolint:errcheck
		if err := s.Start(exec.Command("sleep", "60")); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("Prune", func(t *testing.T) {
		s := NewSession(in2030, WithTracking())
		cmd := exec.Command("true")
		if err := s.Start(cmd); err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(s.Close(), s.Close()); err != nil {
			t.Error(err)
		}
		if n := s.Prune(); n != 1 {
			t.Errorf("Prune() = %d, want 1", n)
		}
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
}

func TestWaitPIDAfterClose(t *testing.T) {
	s := NewSession(in2030, WithTracking())
	cmd := exec.Command("sh", "-c", "exit 3")
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for range 100 { // a wrong answer was a matter of chance
		if ws, err := s.WaitPID(cmd.Process.Pid); err != nil || ws.ExitStatus() != 3 {
			t.Fatalf("WaitPID = %d, %v, want 3", ws.ExitStatus(), err)
		}
	}
}

// A short program can be over before Start finds that the clock has changed meanwhile.
func TestStartOfAProgramThatHasExited(t *testing.T) {
	for _, tracking := range []bool{false, true} {
		t.Run(fmt.Sprintf("tracking=%t", tracking), func(t *testing.T) {
			s := NewSession(in2030)
			t.Cleanup(func() { s.Close() }) //nolint:errcheck
			gen0 := s.gen
			cmd := exec.Command("true")
			var h *handle
			var err error
			var apply func(clock) (bool, error)
			if tracking {
				var ct *childTracker
				if ct, err = startTracked(cmd, clockAt(in2030, false), false); err == nil {
					defer ct.Close() //nolint:errcheck
					h, apply = ct.parent, ct.applyToTree
				}
			} else if h, err = startUntracked(cmd, clockAt(in2030, false)); err == nil {
				defer cmd.Wait() //nolint:errcheck
				apply = h.apply
			}
			if err != nil {
				t.Fatal(err)
			}
			pid := cmd.Process.Pid
			eventually(t, "the program to exit", func() bool { return !processRunning(pid) })
			if err := s.SetTime(in2040); err != nil {
				t.Fatal(err)
			}
			if err := s.publish(gen0, pid, func() { s.handles = append(s.handles, h) }, apply); err != nil {
				t.Errorf("Start would report %v", err)
			}
		})
	}
}

// The session still has the tracker of a program that has exited when it starts another one
// that was given the same pid.
func TestWaitPIDOfAReusedPID(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 7")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	exited := func(status int) *childTracker {
		ct := &childTracker{
			parent:       &handle{h: &inject.Handle{PID: pid}},
			parentPID:    pid,
			parentGone:   true,
			parentExitWS: unix.WaitStatus(status << 8),
			parentExitCh: make(chan struct{}),
			done:         make(chan struct{}),
		}
		close(ct.parentExitCh)
		return ct
	}
	old := exited(3)
	s := NewSession(in2030)
	s.trackers, s.handles = []*childTracker{old}, []*handle{old.parent}
	s.addCmdLocked(cmd)
	if len(s.handles) != 0 {
		t.Error("the handle of the old program is still there")
	}
	if ws, err := s.WaitPID(pid); err != nil || ws.ExitStatus() != 7 {
		t.Errorf("WaitPID = %d, %v, want 7, the status of the new program", ws.ExitStatus(), err)
	}

	// The same if the new program is tracked too.
	s.trackers = append(s.trackers, exited(8))
	if ws, err := s.WaitPID(pid); err != nil || ws.ExitStatus() != 8 {
		t.Errorf("WaitPID = %d, %v, want 8, the status of the new tracked program", ws.ExitStatus(), err)
	}

	// Attaching does not mark the older ones, but the newest counts all the same.
	s.trackers = append(s.trackers, exited(9))
	if ws, err := s.WaitPID(pid); err != nil || ws.ExitStatus() != 9 {
		t.Errorf("WaitPID = %d, %v, want 9, the status of the program attached to", ws.ExitStatus(), err)
	}
}

// A child can be given the pid of the parent once that has exited. Its exit is not a second
// exit of the parent, which used to panic with a lock held.
func TestChildWithThePIDOfTheParent(t *testing.T) {
	child := &handle{h: &inject.Handle{PID: 4242}}
	tr := procmem.NewTracer()
	defer tr.Close()
	c := &childTracker{
		parent:       &handle{h: &inject.Handle{PID: 4242}},
		tracer:       tr,
		parentPID:    4242,
		parentExitCh: make(chan struct{}),
		children:     map[int]*handle{},
		done:         make(chan struct{}),
	}
	c.handleEvent(4242, unix.WaitStatus(3<<8))
	c.children[4242] = child
	if h := c.handleOf(4242); h != child {
		t.Errorf("handleOf = %p, want the child's %p", h, child)
	}
	c.handleEvent(4242, unix.WaitStatus(4<<8))
	if len(c.children) != 0 {
		t.Error("the child is still in the books")
	}
	if ws, err := c.Wait(); err != nil || ws.ExitStatus() != 3 {
		t.Errorf("Wait = %d, %v, want 3, the status of the parent", ws.ExitStatus(), err)
	}
}

// The first program of a session in a preload mode creates the clock that all of them
// share. If that happens during a change, it must not be created with the old time.
func TestPreloadClockCreatedDuringAChange(t *testing.T) {
	needTool(t, "sleep", "date")
	s := NewSession(in2030, WithMode(ModePreload))
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	slow := exec.Command("sleep", "60")
	if err := s.StartMode(slow, ModeVDSO); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Stop(slow, syscall.SIGKILL) }) //nolint:errcheck

	h := s.handles[0]
	h.mu.Lock() // the change waits for this
	done := make(chan error, 1)
	go func() { done <- s.SetTime(in2040) }()
	eventually(t, "the change to begin", func() bool {
		if s.opMu.TryLock() {
			s.opMu.Unlock()
			return false
		}
		return true
	})
	time.Sleep(50 * time.Millisecond) // time to look up what there is to change
	if _, err := s.sharedPreload(); err != nil {
		t.Error(err)
	}
	h.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	cmd := exec.Command("date", "-u", "+%Y")
	cmd.Stdout = &out
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "2040" {
		t.Errorf("a new program sees the year %s, want 2040", got)
	}
}

// Once closed, a tracker does not hook a program again that calls exec. A change of the
// clock that cannot reach it must say so.
func TestClockChangeAfterCloseReportsALostProgram(t *testing.T) {
	needTool(t, "sleep")
	s := NewSession(in2030, WithTracking())
	cmd := exec.Command("sh", "-c", "read x; exec sleep 60")
	in, _ := startWith(t, s, cmd)
	t.Cleanup(func() { s.Stop(cmd, syscall.SIGKILL) }) //nolint:errcheck
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTime(in2030); err != nil {
		t.Errorf("SetTime of a program that still has its hooks: %v", err)
	}
	fmt.Fprintln(in, "go") //nolint:errcheck
	eventually(t, "the exec", func() bool {
		return errors.Is(s.handles[0].backend().Verify(), inject.ErrHooksLost)
	})
	if err := s.SetTime(in2040); !errors.Is(err, inject.ErrHooksLost) {
		t.Errorf("SetTime = %v, want an error that names the program", err)
	}
}

// A SIGTRAP of the program's own must do to it what it does without a tracker.
func TestTrackedProgramGetsItsOwnSIGTRAP(t *testing.T) {
	s := NewTestSession(t, in2030)
	cmd := exec.Command("sh", "-c", "kill -TRAP $$; exit 7")
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	ws, err := s.WaitPID(cmd.Process.Pid)
	if err != nil || !ws.Signaled() || ws.Signal() != syscall.SIGTRAP {
		t.Errorf("the program ended with %#x, %v, want SIGTRAP", ws, err)
	}
}

// Prune must not let go of a child that a program left behind: it stays on the session's
// clock, and is stopped with the session.
func TestPruneKeepsTheChildrenOfAnExitedProgram(t *testing.T) {
	needTool(t, "sleep")
	var child int
	t.Run("session", func(t *testing.T) {
		s := NewTestSession(t, in2030)
		cmd := exec.Command("sh", "-c", "sleep 60 & exit 0")
		if err := s.Start(cmd); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		if _, err := s.WaitPID(pid); err != nil {
			t.Fatal(err)
		}
		ct := s.trackers[0]
		eventually(t, "the child", func() bool {
			hs := ct.Children()
			if len(hs) == 1 && processName(hs[0].PID()) == "sleep" && inYear(hs[0].PID(), 2030) {
				child = hs[0].PID()
			}
			return child != 0
		})
		if n := s.Prune(); n != 1 {
			t.Errorf("Prune() = %d, want 1, the program", n)
		}
		if n := s.Prune(); n != 0 {
			t.Errorf("the second Prune() = %d, want 0", n)
		}
		if pids := s.PIDs(); len(pids) != 0 {
			t.Errorf("PIDs() = %v, want none", pids)
		}
		if err := s.SetTime(in2040); err != nil {
			t.Error(err)
		}
		eventually(t, "the child to follow SetTime", func() bool { return inYear(child, 2040) })

		// A tracker with nothing left to follow goes.
		short := exec.Command("true")
		if err := s.Start(short); err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitPID(short.Process.Pid); err != nil {
			t.Fatal(err)
		}
		s.Prune()
		if !slices.Equal(s.trackers, []*childTracker{ct}) {
			t.Errorf("Prune left %d trackers, want only the one that still has a child", len(s.trackers))
		}
	})
	if child != 0 && processRunning(child) {
		t.Error("the child is still running after the test")
		syscall.Kill(child, syscall.SIGKILL) //nolint:errcheck
	}
}

// A relative path is relative to cmd.Dir.
func TestAutoModeWithDir(t *testing.T) {
	needTool(t, "date")
	date, err := exec.LookPath("date")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(date)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "program"), b, 0o755); err != nil { //nolint:gosec // it has to be executable
		t.Fatal(err)
	}
	s := NewSession(in2030, WithAutoMode())
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	cmd := exec.Command("./program")
	cmd.Args, cmd.Dir = []string{"date", "-u", "+%Y"}, dir
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if n, ok := s.PreloadAttached(); !ok || n != 1 {
		t.Errorf("PreloadAttached = %d, %t, want 1, true: a dynamic program is to be started in ModePreload", n, ok)
	}
}

// Taking our variables out of the environment must not change what else is in it: PWD is
// the directory the program is started in.
func TestScrubbedEnvironmentHasTheRightPWD(t *testing.T) {
	needTool(t, "env")
	t.Setenv("EPOCHD_STATE_FILE", "/nonexistent")
	dir := t.TempDir()
	s := NewSession(in2030)
	var out strings.Builder
	cmd := exec.Command("env")
	cmd.Dir, cmd.Stdout = dir, &out
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	env := strings.Split(out.String(), "\n")
	if !slices.Contains(env, "PWD="+dir) || strings.Contains(out.String(), "EPOCHD_STATE_FILE") {
		t.Errorf("the environment is\n%swant PWD=%s and no EPOCHD_STATE_FILE", out.String(), dir)
	}
}

// A change drops the programs that have exited, and only those.
func TestClockChangeDropsWhatHasExited(t *testing.T) {
	needTool(t, "sleep")
	for _, exited := range []int{0, 1, 3} {
		t.Run(fmt.Sprint(exited), func(t *testing.T) {
			s := NewSession(in2030)
			var want []int
			for i := range 3 {
				cmd := exec.Command("sleep", "60")
				killGroup(t, cmd)
				if err := s.Start(cmd); err != nil {
					t.Fatal(err)
				}
				if i >= exited {
					want = append(want, cmd.Process.Pid)
					continue
				}
				cmd.Process.Kill() //nolint:errcheck
				cmd.Wait()         //nolint:errcheck
			}
			if err := s.SetTime(in2040); err != nil {
				t.Error(err)
			}
			if got := s.PIDs(); !slices.Equal(got, want) {
				t.Errorf("PIDs() = %v, want %v", got, want)
			}
		})
	}
}

// Advance moves the clock even if a process cannot be reached. The way to try again without
// moving it further is Advance(0), and it has to work on a frozen clock and a running one.
// So is setting the same time again.
func TestAnotherTryReachesWhatWasMissed(t *testing.T) {
	needTool(t, "sleep")
	first := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	second := first.Add(24 * time.Hour)
	for _, c := range []struct {
		name       string
		frozen     bool
		try, again func(*Session) error
	}{
		{"Advance, frozen", true,
			func(s *Session) error { return s.Advance(24 * time.Hour) },
			func(s *Session) error { return s.Advance(0) }},
		{"Advance, running", false,
			func(s *Session) error { return s.Advance(24 * time.Hour) },
			func(s *Session) error { return s.Advance(0) }},
		{"Freeze", true,
			func(s *Session) error { return s.Freeze(second) },
			func(s *Session) error { return s.Freeze(second) }},
		{"SetTime", false,
			func(s *Session) error { return s.SetTime(second) },
			func(s *Session) error { return s.SetTime(second) }},
	} {
		frozen := c.frozen
		t.Run(c.name, func(t *testing.T) {
			s := NewSession(first)
			if frozen {
				if err := s.Freeze(first); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				cmd := exec.Command("sleep", "60")
				killGroup(t, cmd)
				if err := s.Start(cmd); err != nil {
					t.Fatal(err)
				}
			}
			missed := s.handles[0]
			pid, works := missed.PID(), missed.h
			missed.h = &inject.Handle{PID: pid, StateAddr: 1 << 20} // nothing is there
			err := c.try(s)
			var m *MissedError
			if !errors.As(err, &m) {
				t.Fatalf("the error of the first try is %v, want a MissedError", err)
			}
			if len(m.Processes) != 1 || m.Processes[0].PID != pid || m.Processes[0].Program == "" {
				t.Errorf("missed %+v, want only process %d", m.Processes, pid)
			}
			if why := m.Processes[0].Err; why == nil || !errors.Is(err, why) {
				t.Errorf("%v does not wrap the reason %v", err, why)
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("pid %d (%s): ", pid, m.Processes[0].Program)) {
				t.Errorf("the message %q does not name the process", err)
			}
			if now, _ := clockIn(pid); now.Day() != 1 {
				t.Fatalf("the process that was to be missed is on %v", now)
			}
			missed.h = works
			if err := c.again(s); err != nil {
				t.Errorf("the second try: %v", err)
			}

			if s.IsFrozen() != frozen {
				t.Errorf("IsFrozen() = %t", !frozen)
			}
			for _, pid := range s.PIDs() {
				now, ok := clockIn(pid)
				if late := now.Sub(second); !ok || late < 0 || late > 12*time.Hour || frozen && late != 0 {
					t.Errorf("process %d is on %v, want %v", pid, now, second)
				}
			}
			if late := s.EffectiveTime().Sub(second); late < 0 || late > 12*time.Hour {
				t.Errorf("the session is on %v, want %v", s.EffectiveTime(), second)
			}
		})
	}
}
