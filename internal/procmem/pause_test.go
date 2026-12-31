//go:build linux && (amd64 || arm64)

package procmem

import (
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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
