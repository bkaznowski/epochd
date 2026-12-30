//go:build linux

package inject

import (
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/bkaznowski/epochd/internal/procmem"
)

// A signal that reaches a child while it is hooked again after its exec must still have its
// effect. The Tracer's own process is the parent then, not the child.
func TestSignalDuringRehookReachesTheChild(t *testing.T) {
	for _, tt := range []struct {
		sig    unix.Signal
		landed func(ws unix.WaitStatus) bool
	}{
		{unix.SIGTERM, func(ws unix.WaitStatus) bool { return ws.Signaled() && ws.Signal() == unix.SIGTERM }},
		// This one cannot be blocked, so it always arrives in the middle of the injection.
		{unix.SIGSTOP, func(ws unix.WaitStatus) bool {
			return ws.Stopped() && int(ws)>>16 == 0 && ws.StopSignal() == unix.SIGSTOP
		}},
	} {
		t.Run(tt.sig.String(), func(t *testing.T) {
			// Two commands, so that the shell starts a child rather than becoming it.
			cmd := exec.Command("/bin/sh", "-c", "/bin/sleep 60; exit 7")
			cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
			_, tr, err := StartFollowingAll(cmd, time.Unix(1e9, 0), true)
			if err != nil {
				t.Fatal(err)
			}
			defer tr.Close()
			parent, child := cmd.Process.Pid, 0
			defer func() {
				unix.Kill(parent, unix.SIGKILL) //nolint:errcheck
				if child != 0 {
					unix.Kill(child, unix.SIGKILL) //nolint:errcheck
				}
			}()

			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
				pid, ws, err := tr.WaitAnyNonBlocking()
				if err != nil {
					t.Fatal(err)
				}
				if pid == 0 {
					time.Sleep(time.Millisecond)
					continue
				}
				if pid == child && tt.landed(ws) {
					return
				}
				if !ws.Stopped() {
					continue
				}
				if int(ws)>>16 == unix.PTRACE_EVENT_EXEC && pid != parent {
					child = pid
					rehookWithSignal(t, tr, parent, child, tt.sig)
				}
				sig := int(ws.StopSignal())
				if sig == int(unix.SIGTRAP) || sig == int(unix.SIGSTOP) {
					sig = 0
				}
				tr.ContPID(pid, sig) //nolint:errcheck
			}
			t.Errorf("%v never reached the child (%d) that was being hooked", tt.sig, child)
		})
	}
}

// rehookWithSignal hooks the child, stopped at its exec, with sig already on its way to it.
func rehookWithSignal(t *testing.T, tr *procmem.Tracer, parent, child int, sig unix.Signal) {
	t.Helper()
	if err := unix.Kill(child, sig); err != nil {
		t.Fatal(err)
	}
	if _, err := ReInjectFrozenAfterExec(tr, parent, child, time.Unix(1e9, 0)); err != nil {
		t.Fatal(err)
	}
}
