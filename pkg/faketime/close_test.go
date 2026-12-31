//go:build linux && (amd64 || arm64)

package faketime

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/ptracetest"
	"golang.org/x/sys/unix"
)

// holdTracker keeps the tracker of a program busy once a child of it called name has called
// exec. It returns a channel that is closed when that has happened, and a function that
// lets the tracker go on.
func holdTracker(t *testing.T, name string) (held chan struct{}, release func()) {
	t.Helper()
	held, released := make(chan struct{}), make(chan struct{})
	var once sync.Once
	hold := func(pid int, _ bool) {
		if processName(pid) == name {
			once.Do(func() { close(held); <-released })
		}
	}
	testDuringRehook.Store(&hold)
	release = sync.OnceFunc(func() { close(released) })
	t.Cleanup(func() { release(); testDuringRehook.Store(nil) })
	return held, release
}

// A program that has just exited is gone for Prune before its tracker has collected the
// exit status. A WaitPID that is waiting must still get that.
func TestPruneLeavesWaitPIDItsResult(t *testing.T) {
	needTool(t, "sleep")
	old := exitSeenTimeout
	exitSeenTimeout = time.Minute
	t.Cleanup(func() { exitSeenTimeout = old })

	s := NewSession(in2030, WithTracking())
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	held, release := holdTracker(t, "sleep")
	cmd := exec.Command("sh", "-c", "sleep 60 & read x; exit 3")
	killGroup(t, cmd)
	in, _ := startWith(t, s, cmd)
	pid := cmd.Process.Pid
	<-held
	ct := s.trackers[0]
	child := ct.Children()[0].PID()

	type result struct {
		ws  unix.WaitStatus
		err error
	}
	waited := make(chan result, 1)
	go func() {
		ws, err := s.WaitPID(pid)
		waited <- result{ws, err}
	}()
	syscall.Kill(child, syscall.SIGKILL) //nolint:errcheck
	fmt.Fprintln(in, "exit")             //nolint:errcheck
	eventually(t, "both to exit", func() bool { return !processRunning(pid) && !processRunning(child) })
	pruned := make(chan int, 1)
	go func() { pruned <- s.Prune() }()
	eventually(t, "Prune to take out the tracker", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.trackers) == 0
	})
	select { // it must not close the tracker yet
	case <-ct.done:
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if n := <-pruned; n != 1 {
		t.Errorf("Prune() = %d, want 1", n)
	}
	if r := <-waited; r.err != nil || r.ws.ExitStatus() != 3 {
		t.Errorf("WaitPID = %d, %v, want 3", r.ws.ExitStatus(), r.err)
	}
}

// A program that is being started when the session is closed must not be missed: it would
// stay traced, or leave the directory of the preload library behind.
func TestCloseWaitsForAStart(t *testing.T) {
	needTool(t, "sleep")
	for name, mode := range map[string]Mode{"tracked": ModeVDSO, "preload": ModePreload} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			starting, proceed := make(chan struct{}), make(chan struct{})
			s := NewSession(in2030, WithTracking(), WithPreloadDir(dir), WithModeFilter(func(string) Mode {
				close(starting)
				<-proceed
				return mode
			}))
			cmd := exec.Command("sleep", "60")
			killGroup(t, cmd)
			started, closed := make(chan error, 1), make(chan error, 1)
			go func() { started <- s.Start(cmd) }()
			<-starting
			go func() { closed <- s.Close() }()
			select {
			case err := <-closed:
				t.Error("Close did not wait for the Start")
				closed <- err
			case <-time.After(100 * time.Millisecond):
			}
			close(proceed)
			if err := <-started; err != nil {
				t.Errorf("Start: %v", err)
			}
			if err := <-closed; err != nil {
				t.Errorf("Close: %v", err)
			}
			if tracer := tracerOf(cmd.Process.Pid); tracer != 0 {
				t.Errorf("the program is still traced, by %d", tracer)
			}
			if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
			if err := s.Stop(cmd, syscall.SIGKILL); err != nil {
				t.Errorf("Stop: %v", err)
			}
		})
	}
}

// A session refuses programs while it is being closed, and can be used again afterwards.
func TestStartDuringAndAfterClose(t *testing.T) {
	needTool(t, "sleep")
	s := NewSession(in2030, WithTracking())
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	held, release := holdTracker(t, "sleep")
	first := exec.Command("sh", "-c", "sleep 60 & wait")
	killGroup(t, first)
	if err := s.Start(first); err != nil {
		t.Fatal(err)
	}
	<-held
	ct := s.trackers[0]
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	<-ct.done // Close has begun, and waits for the tracker

	refused := exec.Command("sleep", "60")
	killGroup(t, refused)
	if err := s.Start(refused); err == nil || refused.Process != nil {
		t.Errorf("Start during Close = %v, and the program is %v", err, refused.Process)
	}
	if err := s.Attach(first.Process.Pid); err == nil || !strings.Contains(err.Error(), "being closed") {
		t.Errorf("Attach during Close = %v", err)
	}
	release()
	if err := <-closed; err != nil {
		t.Errorf("Close: %v", err)
	}

	again := exec.Command("sleep", "60")
	killGroup(t, again)
	if err := s.Start(again); err != nil {
		t.Fatalf("Start after Close: %v", err)
	}
	if !inYear(again.Process.Pid, 2030) {
		t.Error("a program started after Close is not on the clock")
	}
	if err := s.Close(); err != nil {
		t.Errorf("the second Close: %v", err)
	}
	if tracer := tracerOf(again.Process.Pid); tracer != 0 {
		t.Errorf("the program is still traced, by %d", tracer)
	}
}

// Nothing would stop a program that is started once the test is over.
func TestNewTestSessionStartsNothingAfterTheTest(t *testing.T) {
	needTool(t, "sleep")
	var s *Session
	t.Run("test", func(t *testing.T) { s = NewTestSession(t, in2030) })
	cmd := exec.Command("sleep", "60")
	killGroup(t, cmd)
	if err := s.Start(cmd); err == nil || cmd.Process != nil {
		t.Errorf("Start = %v, and the program is %v", err, cmd.Process)
	}
}

// Close puts the children on the real clock, and lets go of them. A later change of the
// clock must not put them back.
func TestClockChangeAfterCloseLeavesTheChildren(t *testing.T) {
	needTool(t, "sleep")
	s := NewSession(in2030, WithTracking())
	cmd := exec.Command("sh", "-c", "sleep 60 & wait")
	killGroup(t, cmd)
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	var child int
	eventually(t, "the child", func() bool {
		for _, h := range s.trackers[0].Children() {
			if pid := h.PID(); processName(pid) == "sleep" && inYear(pid, 2030) {
				child = pid
			}
		}
		return child != 0
	})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	onRealTime := func() bool {
		now, ok := clockIn(child)
		return ok && time.Since(now).Abs() < time.Hour
	}
	if !onRealTime() {
		t.Fatal("the child is not on real time after Close")
	}
	if err := s.SetTime(in2040); err != nil {
		t.Errorf("SetTime: %v", err)
	}
	if !onRealTime() {
		t.Error("SetTime after Close put the child back on fake time")
	}
	if !inYear(cmd.Process.Pid, 2040) {
		t.Error("the program itself does not follow the clock any more")
	}
}

// When Attach returns, everything below the program is on the clock, not only the program.
func TestAttachIncludesTheChildrenThereAre(t *testing.T) {
	needTool(t, "sleep")
	for name, tracking := range map[string]SessionOption{"every thread": WithTracking(), "main thread": WithMainThreadTracking()} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("sh", "-c", `sleep 60 & sh -c "sleep 60 & wait" & wait`)
			killGroup(t, cmd)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
			var below []int
			eventually(t, "the children", func() bool {
				below = nil
				sleeps := 0
				for todo := childrenOf(cmd.Process.Pid); len(todo) > 0; todo = todo[1:] {
					below = append(below, todo[0])
					todo = append(todo, childrenOf(todo[0])...)
					if processName(todo[0]) == "sleep" {
						sleeps++
					}
				}
				return len(below) == 3 && sleeps == 2
			})
			slow := func(int) { time.Sleep(50 * time.Millisecond) }
			testBeforeStrayKnown.Store(&slow)
			defer testBeforeStrayKnown.Store(nil)

			s := NewTestSession(t, in2030, tracking)
			ptracetest.Check(t, s.Attach(cmd.Process.Pid))
			for _, pid := range below {
				if now, ok := clockIn(pid); !ok || now.Year() != 2030 {
					t.Errorf("%s is on %v (hooked: %t), want 2030", processName(pid), now, ok)
				}
			}
			if n := len(s.trackers[0].Children()); n != len(below) {
				t.Errorf("the tracker follows %d children, want %d", n, len(below))
			}
		})
	}
}

// A child that cannot be stopped must not hold up Attach, and with it Close.
func TestAttachDoesNotWaitForAStuckChild(t *testing.T) {
	needTool(t, "sleep")
	cmd := exec.Command("sh", "-c", `sleep 60 & wait`)
	killGroup(t, cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	eventually(t, "the child", func() bool {
		c := childrenOf(cmd.Process.Pid)
		return len(c) == 1 && processName(c[0]) == "sleep"
	})
	stuck := make(chan struct{})
	hold := func(int) { <-stuck }
	testBeforeStrayKnown.Store(&hold)
	defer testBeforeStrayKnown.Store(nil)
	defer func(d time.Duration) { sweepTimeout = d }(sweepTimeout)
	sweepTimeout = 50 * time.Millisecond

	s := NewTestSession(t, in2030)
	attached := make(chan error, 1)
	go func() { attached <- s.Attach(cmd.Process.Pid) }()
	select {
	case err := <-attached:
		close(stuck)
		ptracetest.Check(t, err)
	case <-time.After(20 * time.Second):
		close(stuck)
		<-attached
		t.Fatal("Attach waits for a child that cannot be hooked")
	}
	child := onlyChild(t, cmd.Process.Pid)
	eventually(t, "the child to follow later", func() bool {
		now, ok := clockIn(child)
		return ok && now.Year() == 2030
	})
}

func onlyChild(t *testing.T, pid int) int {
	t.Helper()
	children := childrenOf(pid)
	if len(children) != 1 {
		t.Fatalf("expected one child of pid %d in /proc, got %v", pid, children)
	}
	return children[0]
}

// lockedBuffer is a buffer that a logger can write to while a test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A child that cannot be hooked stays on the wrong time. The log says so, once.
func TestLogNamesAChildThatCannotBeHooked(t *testing.T) {
	bin := buildC(t, "novdso", `
#include <sys/auxv.h>
#include <sys/mman.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>
int main(void) {
    if (fork() == 0) {
        char line[256]; unsigned long from, to;
        FILE *maps = fopen("/proc/self/maps", "r");
        while (fgets(line, sizeof line, maps))
            if (strstr(line, "[vdso]") && sscanf(line, "%lx-%lx", &from, &to) == 2) munmap((void *)from, to - from);
        puts("ready");
        fflush(stdout);
    }
    for (;;) pause();
}
`)
	cmd := exec.Command(bin)
	killGroup(t, cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	if _, err := fmt.Fscanln(out, new(string)); err != nil {
		t.Fatal(err)
	}
	child := onlyChild(t, cmd.Process.Pid)
	if _, err := inject.Adopt(child); err == nil || errors.Is(err, inject.ErrNotInjected) {
		t.Skipf("the child still has its vDSO: %v", err)
	}

	var log lockedBuffer
	s := NewSession(in2030, WithTracking(), func(s *Session) { s.log = slog.New(slog.NewTextHandler(&log, nil)) })
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	ptracetest.Check(t, s.Attach(cmd.Process.Pid))
	warning := fmt.Sprintf(`msg="a child process does not follow the clock" pid=%d`, child)
	eventually(t, "the warning", func() bool { return strings.Contains(log.String(), warning) })
	time.Sleep(3 * strayScanInterval)
	if n := strings.Count(log.String(), warning); n != 1 {
		t.Errorf("%d warnings, want 1:\n%s", n, log.String())
	}
}
