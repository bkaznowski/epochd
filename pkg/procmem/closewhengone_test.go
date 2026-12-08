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

// avoidMainThread makes sure the next Tracer's pinned goroutine will not be
// scheduled onto the process's main thread. Go never lets the main thread exit
// (it wedges it when a goroutine that locked it returns), so a Tracer that lands
// there neither ends its thread on Close nor delivers a death signal to its
// children, which makes any test of that behaviour depend on how warm the process
// happens to be. Tracers that do land on it are closed, which wedges it for good.
func avoidMainThread(t *testing.T) {
	t.Helper()
	for i := 0; i < 50; i++ {
		tr := NewTracer()
		tid, err := tr.TID()
		tr.Close()
		if err != nil {
			t.Fatal(err)
		}
		if tid != os.Getpid() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("could not get a Tracer off the main thread")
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
		avoidMainThread(t)
		tr := NewTracer()
		tid, err := tr.TID()
		if err != nil {
			t.Fatal(err)
		}
		tr.Close()
		if !waitThreadGone(tid, 5*time.Second) {
			t.Fatal("the pinned thread is still alive 5s after Close")
		}
	})

	t.Run("CloseWhenGone holds it until the child exits", func(t *testing.T) {
		avoidMainThread(t)
		tr := NewTracer()
		tid, err := tr.TID()
		if err != nil {
			t.Fatal(err)
		}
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
