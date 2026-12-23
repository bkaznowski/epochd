//go:build linux

package procmem

import (
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A tracee can be asked to stop before a stop it was already due has been reported, as
// with a just-forked child and its initial SIGSTOP. Detaching from that first stop used
// to leave our SIGSTOP pending, which then stopped the process with nobody left to
// resume it. This arranges exactly that: two SIGSTOPs, one collected and one pending.
func TestDetachDoesNotLeaveItsOwnSigstopPending(t *testing.T) {
	tr, _ := newTracerOffMainThread(t)
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	pid, err := tr.StartAndFollowChild(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck

	err = tr.do(func() error {
		// One for the thread and one for the process, so that they do not merge.
		if err := unix.Tgkill(pid, pid, unix.SIGSTOP); err != nil {
			return err
		}
		if err := unix.Kill(pid, unix.SIGSTOP); err != nil {
			return err
		}
		if err := unix.PtraceCont(pid, 0); err != nil {
			return err
		}
		if !waitThreadStateIn(pid, "t", 3*time.Second) || !sigstopPending(pid) {
			t.Fatal("the scenario did not arise: no stop with a second SIGSTOP pending")
		}
		target := &detachTarget{pid: pid, asked: true, signalled: true}
		var found []int
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			done, err := stepDetach(target, &found)
			if done || err != nil {
				return err
			}
		}
		t.Fatal("never detached")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(200 * time.Millisecond)
	if st, tracer := stateAndTracer(pid); st == 'T' || st == 't' || tracer != "0" {
		t.Errorf("the process is left in state %c, tracer %s", st, tracer)
	}
}
