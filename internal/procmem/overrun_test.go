//go:build linux

package procmem

import (
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/ptracetest"
	"golang.org/x/sys/unix"
)

// seizeForTest attaches to pid with limits short enough for a test.
func seizeForTest(t *testing.T, pid int) *Tracer {
	t.Helper()
	tr := NewTracer()
	t.Cleanup(func() { tr.Close() })
	tr.TrapWait, tr.StepWait = 200*time.Millisecond, 200*time.Millisecond
	if err := tr.Seize(pid); err != nil {
		if errors.Is(err, unix.EPERM) {
			ptracetest.Check(t, err)
		}
		t.Fatalf("Seize: %v", err)
	}
	return tr
}

// requireReleased checks that pid is alive, and that nothing traces or stops it any more.
func requireReleased(t *testing.T, pid int) {
	t.Helper()
	time.Sleep(100 * time.Millisecond)
	st, tracer := stateAndTracer(pid)
	if tracer != "0" || st == 't' || st == 'T' || st == 'Z' {
		t.Errorf("after Detach the process is in state %q, traced by %s; want it running and untraced", st, tracer)
	}
}

// startSleep starts a program with one thread, and returns once it is asleep.
func startSleep(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	pid := cmd.Process.Pid
	if !waitThreadStateIn(pid, "S", 5*time.Second) {
		t.Fatal("sleep never went to sleep")
	}
	time.Sleep(100 * time.Millisecond) // past its start-up, in the sleep itself
	return pid
}

// Code that never reaches its trap must not keep the caller waiting, nor run on unwatched:
// the thread is stopped again, so that the caller can put things right and let it go.
func TestContUntilTrapGivesUpOnCodeThatNeverTraps(t *testing.T) {
	pid := startBusyChild(t)
	tr := seizeForTest(t, pid)

	began := time.Now()
	err := tr.ContUntilTrap()
	if !errors.Is(err, errStopTimeout) {
		t.Fatalf("ContUntilTrap = %v, want errStopTimeout", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("giving up took %v", took)
	}
	if st := threadState(t, pid, pid); st != "t" {
		t.Errorf("the thread is in state %q after the timeout, want t (stopped by us)", st)
	}
	if _, err := tr.GetRegs(); err != nil {
		t.Errorf("GetRegs after the timeout: %v", err)
	}
	if err := tr.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	requireReleased(t, pid)
}

// Stepping a thread over a system call that blocks must end the same way. The trap of the
// abandoned step used to be delivered after the detach, which killed the process.
func TestStepOutOfGivesUpOnABlockingSystemCall(t *testing.T) {
	pid := startSleep(t)
	tr := seizeForTest(t, pid)

	// The whole address space, so that there is no way out of the range.
	err := tr.StepOutOf(AddrRange{0, ^uintptr(0)})
	if !errors.Is(err, errStopTimeout) {
		t.Fatalf("StepOutOf = %v, want errStopTimeout", err)
	}
	if st := threadState(t, pid, pid); st != "t" {
		t.Errorf("the thread is in state %q after the timeout, want t (stopped by us)", st)
	}
	if err := tr.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	requireReleased(t, pid)
}

// A process that is killed while its thread is driven is reported as dead, not as slow, and
// its exit is kept for the caller: the kernel reports it only once.
func TestContUntilTrapReportsADeath(t *testing.T) {
	pid := startSleep(t) // with more threads, the kernel reports the exit only once all are gone
	tr := seizeForTest(t, pid)
	tr.TrapWait = 10 * time.Second
	time.AfterFunc(100*time.Millisecond, func() { unix.Kill(pid, unix.SIGKILL) }) //nolint:errcheck

	err := tr.ContUntilTrap()
	if err == nil || errors.Is(err, errStopTimeout) {
		t.Fatalf("ContUntilTrap = %v, want an error that says the process died", err)
	}
	deaths, alive := tr.Survived(pid)
	if len(deaths) != 1 || deaths[0].PID != pid || !deaths[0].Status.Signaled() || alive {
		t.Errorf("Survived = %+v, %v, want the death of %d and false", deaths, alive, pid)
	}
}
