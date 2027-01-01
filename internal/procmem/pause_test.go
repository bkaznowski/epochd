//go:build linux && (amd64 || arm64)

package procmem

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/bkaznowski/epochd/internal/ptracetest"
)

// A stop can be reported after the SIGCONT that ended it, and a thread was then left stopped
// for good. Only the threads that go on show that there is no pause.
func TestAThreadIsNotLeftStoppedWhenOthersRun(t *testing.T) {
	for name, start := range map[string]func(*testing.T) int{"busy": startBusyChild, "asleep": startIdleChild} {
		t.Run(name, func(t *testing.T) {
			pid := start(t)
			tr := seizeForTest(t, pid)
			if err := tr.ReleaseThreads(); err != nil { // all but the main thread
				t.Fatal(err)
			}
			leaveStopped(tr, pid)
			for deadline := time.Now().Add(10 * time.Second); tr.HasPaused(); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the main thread is still held")
				}
				tr.ContinuePaused()
			}
			for deadline := time.Now().Add(10 * time.Second); threadState(t, pid, pid) == "t"; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the main thread was let go, but does not run")
				}
				if tid, ws, err := tr.WaitAnyNonBlocking(); err == nil && tid != 0 { // a signal of its own
					tr.ContPID(tid, int(ws.StopSignal())) //nolint:errcheck
				}
			}
		})
	}
}

func TestAPausedProgramIsNotResumed(t *testing.T) {
	pid := startBusyChild(t)
	tr := seizeForTest(t, pid)
	if err := tr.ReleaseThreads(); err != nil {
		t.Fatal(err)
	}
	if err := unix.Kill(pid, unix.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	for _, tid := range allThreads(t, pid) {
		if tid != pid && !waitThreadStateIn(tid, "T", 10*time.Second) {
			t.Fatalf("thread %d has not stopped", tid)
		}
	}
	leaveStopped(tr, pid)
	for end := time.Now().Add(10 * PauseInterval); time.Now().Before(end); time.Sleep(time.Millisecond) {
		tr.ContinuePaused()
	}
	if !tr.HasPaused() {
		t.Error("the main thread was resumed")
	}
}

// TestHelperIdle is a program whose threads all sleep.
func TestHelperIdle(t *testing.T) {
	if os.Getenv("EPOCHD_TRACER_HELPER") != "idle" {
		t.Skip("a helper of other tests")
	}
	time.Sleep(time.Minute)
}

func startIdleChild(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperIdle$")
	cmd.Env = append(os.Environ(), "EPOCHD_TRACER_HELPER=idle")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	time.Sleep(200 * time.Millisecond)                   // let the runtime start its threads
	return cmd.Process.Pid
}

// leaveStopped makes the Tracer take the main thread, which is stopped, for paused, in a
// program that has had a SIGCONT before.
func leaveStopped(tr *Tracer, pid int) {
	tr.do(func() error { //nolint:errcheck // it returns none
		tr.paused.threads = map[int]int{pid: pid}
		tr.paused.resumedOnce = map[int]bool{pid: true}
		return nil
	})
}

// Each thread reports its own stops, in no order: a SIGCONT can be reported after the SIGSTOP
// that was sent later. A program that is paused was then resumed, for good.
func TestALateSIGCONTDoesNotEndAPause(t *testing.T) {
	pid := startBusyChild(t)
	tr := seizeForTest(t, pid)
	if _, err := tr.KeepThreads(0); err != nil {
		t.Fatal(err)
	}
	if err := tr.Cont(0); err != nil {
		t.Fatal(err)
	}
	if err := unix.Kill(pid, unix.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	paused := func() bool {
		held := 0
		tr.do(func() error { held = len(tr.paused.threads); return nil }) //nolint:errcheck // it returns none
		return held == len(allThreads(t, pid))
	}
	follow := func() {
		tid, ws, err := tr.WaitAnyNonBlocking()
		if err == nil && tid != 0 && !tr.JobControl(tid, ws) {
			sig := ws.StopSignal()
			if int(ws)>>16 != 0 {
				sig = 0
			}
			tr.ContPID(tid, int(sig)) //nolint:errcheck // it may have gone
		}
		tr.ContinuePaused()
	}
	for deadline := time.Now().Add(10 * time.Second); !paused(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the program is not paused")
		}
		follow()
	}

	tr.JobControl(pid, unix.WaitStatus(0x7f|int(unix.SIGCONT)<<8))
	for end := time.Now().Add(10 * PauseInterval); time.Now().Before(end); time.Sleep(time.Millisecond) {
		follow()
		if !paused() {
			t.Fatal("the program was resumed")
		}
	}

	if err := unix.Kill(pid, unix.SIGCONT); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); tr.HasPaused(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the program is still held after SIGCONT")
		}
		follow()
	}
}

// A thread has one birth stop at most, and the program gets one SIGSTOP here. If it is paused
// while a thread starts, that thread can make its group stop first.
func TestIsBirthStop(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperIdle$")
	cmd.Env = append(os.Environ(), "EPOCHD_TRACER_HELPER=idle")
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	tr := NewTracer()
	defer tr.Close()
	pid, err := tr.StartAndFollowChild(cmd)
	ptracetest.Check(t, err)
	defer func() {
		cmd.Process.Kill() //nolint:errcheck // it runs
		tr.Close()         // or Wait would wait for the exits of its threads to be collected
		cmd.Wait()         //nolint:errcheck // killed
	}()
	if err := tr.SetOptions(unix.PTRACE_O_TRACECLONE); err != nil {
		t.Fatal(err)
	}
	if err := tr.Cont(0); err != nil {
		t.Fatal(err)
	}
	born := map[int]bool{pid: true}
	births, signals, groupStops := 0, 0, 0
	for deadline := time.Now().Add(20 * time.Second); births == 0 || signals == 0 || groupStops == 0; {
		if time.Now().After(deadline) {
			t.Fatalf("saw %d births, %d signals and %d group stops", births, signals, groupStops)
		}
		tid, ws, err := tr.WaitAnyNonBlocking()
		if err != nil {
			t.Fatal(err)
		}
		if tid == 0 {
			time.Sleep(time.Millisecond)
			continue
		}
		sig := 0
		if ws.StopSignal() == unix.SIGSTOP {
			birth := tr.IsBirthStop(tid)
			var groupStop bool
			tr.do(func() error { groupStop = inGroupStop(tid); return nil }) //nolint:errcheck // it returns none
			if birth && (born[tid] || groupStop) {
				t.Errorf("thread %d: a birth stop that is not one (born before: %v, group stop: %v)", tid, born[tid], groupStop)
			}
			switch {
			case birth:
				born[tid] = true
				if births++; births == 1 {
					cmd.Process.Signal(unix.SIGSTOP) //nolint:errcheck // the loop waits for it
				}
			case groupStop:
				groupStops++
			default:
				if signals++; signals > 1 {
					t.Errorf("thread %d: a SIGSTOP that nobody sent is not taken for a birth stop", tid)
				}
				sig = int(unix.SIGSTOP)
			}
		} else if ws.StopSignal() != unix.SIGTRAP {
			sig = int(ws.StopSignal())
		}
		tr.ContPID(tid, sig) //nolint:errcheck // it may have gone
	}
}
