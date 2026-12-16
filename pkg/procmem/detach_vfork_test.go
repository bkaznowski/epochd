//go:build linux

package procmem

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func stateAndTracer(pid int) (state byte, tracer string) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, "gone"
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "State:"); ok {
			state = strings.TrimSpace(v)[0]
		}
		if v, ok := strings.CutPrefix(l, "TracerPid:"); ok {
			tracer = strings.TrimSpace(v)
		}
	}
	return state, tracer
}

// A vfork parent cannot be stopped (it sleeps, uninterruptibly, until its child execs
// or exits) and its child is stopped by the tracer until the tracer lets it go. Detaching
// the parent first and waiting for it used to deadlock until the 2 s timeout, and then
// left the parent traced and stopped for good. Both must be released at once.
func TestDetachAllReleasesAVforkParentAndItsStoppedChild(t *testing.T) {
	cc, err := exec.LookPath("gcc")
	if err != nil {
		t.Skip("gcc not available")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "v.c")
	os.WriteFile(src, []byte(`
#include <unistd.h>
#include <time.h>
int main(void) {
    for (;;) {
        pid_t p = vfork();
        if (p == 0) { struct timespec t = {0, 700000000}; nanosleep(&t, 0); _exit(0); }
        usleep(10000);
    }
}
`), 0o644) //nolint:errcheck
	bin := filepath.Join(dir, "v")
	if out, err := exec.Command(cc, "-O1", "-o", bin, src).CombinedOutput(); err != nil {
		t.Skipf("cannot build the test program: %v\n%s", err, out)
	}

	tr, _ := newTracerOffMainThread(t)
	cmd := exec.Command(bin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	parent, err := tr.StartAndFollowChild(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	if err := tr.SetOptions(unix.PTRACE_O_TRACEVFORK | unix.PTRACE_O_TRACEFORK); err != nil {
		t.Fatal(err)
	}
	if err := tr.Cont(0); err != nil {
		t.Fatal(err)
	}

	// Wait for the parent's vfork event; the child it created is attached to us and
	// sits in its initial stop. Resume only the parent, which then blocks in vfork.
	var child int
	deadline := time.Now().Add(10 * time.Second)
	for child == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no vfork event")
		}
		ws, ok, err := tr.WaitPIDNonBlocking(parent)
		if err != nil {
			t.Fatal(err)
		}
		if ok && ws.Stopped() && ws.StopSignal() == syscall.SIGTRAP && (int(ws)>>16)&0xff == unix.PTRACE_EVENT_VFORK {
			msg, err := tr.GetEventMsgPID(parent)
			if err != nil {
				t.Fatal(err)
			}
			child = int(msg)
			if err := tr.ContPID(parent, 0); err != nil {
				t.Fatal(err)
			}
		} else if ok && ws.Stopped() {
			tr.ContPID(parent, int(ws.StopSignal())) //nolint:errcheck
		}
		time.Sleep(time.Millisecond)
	}
	// the parent is now asleep in vfork, which is what makes it unstoppable
	if !waitThreadStateIn(parent, "D", 3*time.Second) {
		st, _ := stateAndTracer(parent)
		t.Fatalf("the parent is in state %q, want D (blocked in vfork): the scenario did not arise", st)
	}

	began := time.Now()
	if err := tr.DetachAll([]int{parent, child}); err != nil {
		t.Errorf("DetachAll: %v", err)
	}
	took := time.Since(began)
	if took > 1500*time.Millisecond {
		t.Errorf("DetachAll took %v: it waited for the vfork parent, which cannot stop until its child is released", took)
	}
	// Give the child its 700 ms to finish and the parent time to carry on.
	time.Sleep(1200 * time.Millisecond)
	for name, pid := range map[string]int{"parent": parent, "child": child} {
		st, tracer := stateAndTracer(pid)
		if name == "child" && st == 0 {
			continue // it has exited, which is fine
		}
		if tracer != "0" && tracer != "gone" {
			t.Errorf("the %s is still traced by %s", name, tracer)
		}
		if name == "parent" && (st == 't' || st == 'T') {
			t.Errorf("the parent is left in state %c", st)
		}
	}
}

func waitThreadStateIn(pid int, states string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if st, _ := stateAndTracer(pid); st != 0 && strings.IndexByte(states, st) >= 0 {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}
