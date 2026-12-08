//go:build linux

package procmem

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func threadExists(tid int) bool {
	_, err := os.Stat(fmt.Sprintf("/proc/self/task/%d", tid))
	return err == nil
}

// newTracerOffMainThread returns a Tracer whose pinned goroutine is known not to be
// on the process's main thread, and its thread id.
//
// Go never lets the main thread exit (it wedges it when a goroutine that locked it
// returns), so a Tracer that lands there neither ends its thread on Close nor
// delivers a death signal to its children, and a test of that behaviour would
// depend on how warm the process happens to be. Which thread a new goroutine gets
// is up to the scheduler, so the Tracer itself has to be checked, not one made
// earlier for the purpose. One found on the main thread is closed, which retires
// that thread for good, and another is tried.
func newTracerOffMainThread(t *testing.T) (*Tracer, int) {
	t.Helper()
	for i := 0; i < 100; i++ {
		tr := NewTracer()
		tid, err := tr.TID()
		if err != nil {
			t.Fatal(err)
		}
		if tid != os.Getpid() {
			return tr, tid
		}
		tr.Close()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("could not get a Tracer off the main thread")
	return nil, 0
}

func waitThreadGone(tid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if !threadExists(tid) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return !threadExists(tid)
}

// A child's death signal fires when the thread that created it exits, and the
// child of StartAndFollowChild is created on the Tracer's thread. Close ends that
// thread; CloseWhenGone must keep it until the child has exited, and only then.
func TestCloseWhenGoneKeepsTheThreadUntilTheChildExits(t *testing.T) {
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("sleep not available")
	}

	t.Run("Close ends the thread", func(t *testing.T) {
		tr, tid := newTracerOffMainThread(t)
		tr.Close()
		if !waitThreadGone(tid, 5*time.Second) {
			t.Fatal("the pinned thread is still alive 5s after Close")
		}
	})

	t.Run("CloseWhenGone holds it until the child exits", func(t *testing.T) {
		tr, tid := newTracerOffMainThread(t)
		cmd := exec.Command("sleep", "30")
		cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true, Pdeathsig: syscall.SIGKILL}
		pid, err := tr.StartAndFollowChild(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if err := tr.Detach(); err != nil {
			t.Fatal(err)
		}
		tr.CloseWhenGone(pid)

		// Closed for use...
		if _, err := tr.TID(); err != ErrTracerClosed {
			t.Errorf("TID after CloseWhenGone = %v, want ErrTracerClosed", err)
		}
		// ...but the thread, and with it the child, lives on.
		time.Sleep(700 * time.Millisecond)
		if !threadExists(tid) {
			t.Fatal("the pinned thread exited while its child was still running")
		}
		if !processRunning(pid) {
			t.Fatal("the child was killed by its death signal")
		}

		cmd.Process.Kill() //nolint:errcheck
		cmd.Wait()         //nolint:errcheck
		if !waitThreadGone(tid, 5*time.Second) {
			t.Fatal("the pinned thread was not released after the child exited")
		}
	})
}
