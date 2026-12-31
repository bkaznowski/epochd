//go:build linux

package procmem

import (
	"os"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The helpers for the tests of signals that a thread causes itself; see startSeizeHelper.
func init() {
	switch os.Getenv(seizeHelperEnv) {
	case "faults": // the first thread does nothing but fault, and recover from it
		runtime.LockOSThread()
		os.Stdout.WriteString("ready\n") //nolint:errcheck
		for {
			dereferenceNil()
		}
	}
}

var nilPointer *int

//go:noinline
func dereferenceNil() int {
	defer func() { recover() }() //nolint:errcheck
	return *nilPointer
}

// seizeToDrive is seizeForTest for a test that expects the thread to reach its trap, which
// can take a while on a busy machine.
func seizeToDrive(t *testing.T, pid int) *Tracer {
	t.Helper()
	tr := seizeForTest(t, pid)
	tr.TrapWait, tr.StepWait = 20*time.Second, 20*time.Second
	return tr
}

// driveToTrap has the thread run into a trap instead of what it was doing, and puts it back.
func driveToTrap(t *testing.T, tr *Tracer) {
	t.Helper()
	if err := tr.SettleSyscallRestart(); err != nil {
		t.Fatal(err)
	}
	regs, err := tr.GetRegs()
	if err != nil {
		t.Fatal(err)
	}
	driven := *regs
	noRestart(&driven)
	if err := tr.SetRegs(&driven); err != nil {
		t.Fatal(err)
	}
	trapHere(t, tr, instructionPointer(regs))
	if err := tr.SetRegs(regs); err != nil {
		t.Fatal(err)
	}
}

// requireOpenToSignals checks that a thread that faults all the time does not block SIGTERM
// for good. Its handler does, for as long as it runs.
func requireOpenToSignals(t *testing.T, pid int) {
	t.Helper()
	requireReleased(t, pid) // it waits a little, and the handler that ran at first has ended by then
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if !signalPending(pid, "SigBlk", unix.SIGTERM) {
			return
		}
	}
	t.Fatalf("the thread blocks the signals %s for good", statusField(pid, "SigBlk"))
}

// The handler of a fault puts back, when it ends, the signal mask that the thread had when
// it began. That must be the mask of the program, not the one it has while it is attached to.
func TestSeizeOfAThreadThatFaultsMeanwhile(t *testing.T) {
	cmd, _ := startSeizeHelper(t, "faults")
	pid := cmd.Process.Pid
	testAfterSeize = func(tid int) {
		if tid == pid && !waitThreadStateIn(tid, "t", 10*time.Second) {
			t.Error("the fault did not stop the thread")
		}
	}
	t.Cleanup(func() { testAfterSeize = nil })
	tr := seizeForTest(t, pid)
	if st := threadState(t, pid, pid); st != "t" {
		t.Errorf("the thread is in state %q after Seize, want t", st)
	}
	if err := tr.Detach(); err != nil {
		t.Fatal(err)
	}
	requireOpenToSignals(t, pid)
}

// A thread can have a fault coming when it stops. The code that the Tracer has it run must
// not get that, and the program must get it as it was: Go ends a program that is told
// that somebody sent it a SIGSEGV.
func TestDrivingAThreadThatFaults(t *testing.T) {
	cmd, _ := startSeizeHelper(t, "faults")
	pid := cmd.Process.Pid
	for range 300 {
		tr := seizeToDrive(t, pid)
		driveToTrap(t, tr)
		if err := tr.Detach(); err != nil {
			t.Fatal(err)
		}
		tr.Close()
		time.Sleep(100 * time.Microsecond) // for it to get to the next fault
	}
	requireOpenToSignals(t, pid)
}

// When the time for Seize is up, a thread that had to go on with a signal is still waited
// for. Its signals would otherwise stay blocked.
func TestSeizeOutOfTimeLeavesNoSignalBlocked(t *testing.T) {
	for range 10 {
		cmd, lines := startSeizeHelper(t, "signals")
		pid := cmd.Process.Pid
		signalWhileSeizing(t, unix.SIGUSR1, func(tid int) bool { return tid == pid })
		tr := NewTracer()
		tr.SeizeWait = time.Nanosecond
		tr.Seize(pid) //nolint:errcheck // the other threads can be too late
		tr.Close()
		requireLine(t, lines, "got SIGUSR1")
		if t.Failed() {
			return
		}
		cmd.Process.Kill() //nolint:errcheck
	}
}

// SIGSTOP and SIGCONT cancel each other: what counts is which one came last. SIGSTOP cannot
// be blocked, so the Tracer has to send it again, by when a SIGCONT can have come.
func TestStopAndContinueWhileDriving(t *testing.T) {
	for _, tt := range []struct {
		name          string
		first, second unix.Signal // the thread is driven after each
		stopped       bool
	}{
		{"continue comes last", unix.SIGSTOP, unix.SIGCONT, false},
		{"stop comes last", unix.SIGCONT, unix.SIGSTOP, true},
		{"only a stop", unix.SIGSTOP, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pid := startSleep(t)
			tr := seizeToDrive(t, pid)
			for _, sig := range []unix.Signal{tt.first, tt.second} {
				if err := unix.Kill(pid, sig); err != nil { // 0 sends nothing
					t.Fatal(err)
				}
				driveToTrap(t, tr)
			}
			if err := tr.Detach(); err != nil {
				t.Fatal(err)
			}
			states := "S"
			if tt.stopped {
				states = "T"
			}
			if !waitThreadStateIn(pid, states, 10*time.Second) {
				t.Errorf("the process is %s, want %s", procState(pid), states)
			}
		})
	}
}
