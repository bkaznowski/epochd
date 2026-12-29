//go:build linux

package inject

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/vdso"
	"golang.org/x/sys/unix"
)

// TestInjectHelperReadsClock reads the clock on a few threads, and says that it is well.
func TestInjectHelperReadsClock(t *testing.T) {
	if os.Getenv(helperEnv) != "reads-clock" {
		t.Skip()
	}
	for range 2 {
		go func() {
			for {
				_ = time.Now()
			}
		}()
	}
	for {
		fmt.Println("well")
		time.Sleep(20 * time.Millisecond)
	}
}

// The first instruction of clock_gettime signs the return address and a later one checks
// the signature, so a thread that a signal stopped between the two must find the address
// as it left it, whichever way the hook changed while it was in the handler.
func TestHookChangesWhileAThreadIsInASignalHandler(t *testing.T) {
	for _, uninstall := range []bool{false, true} {
		name := "inject"
		if uninstall {
			name = "uninstall"
		}
		t.Run(name, func(t *testing.T) {
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(exe, "-test.run=^TestInjectHelperReadsClock$", "-test.v")
			cmd.Env = append(os.Environ(), helperEnv+"=reads-clock", "GODEBUG=asyncpreemptoff=1")
			cmd.Stderr = os.Stderr
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
			lines := bufio.NewScanner(out)
			for lines.Scan() && lines.Text() != "well" {
			}

			pid := cmd.Process.Pid
			info, err := vdso.Locate(pid)
			if err != nil {
				t.Fatal(err)
			}
			var h *Handle
			if uninstall {
				h = injectOrSkip(t, pid, time.Now().Add(24*time.Hour))
			}
			stopInHandlerAt(t, pid, info.ClockGettimeAddr+4)
			if uninstall {
				err = h.Uninstall()
			} else {
				_, err = InjectAtTime(pid, time.Now().Add(24*time.Hour))
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := unix.Kill(pid, unix.SIGCONT); err != nil {
				t.Fatal(err)
			}
			// What it wrote before it was stopped may still be in the pipe.
			alive := time.AfterFunc(10*time.Second, func() { cmd.Process.Kill() }) //nolint:errcheck
			defer alive.Stop()
			for changed := time.Now(); time.Since(changed) < 500*time.Millisecond; {
				if !lines.Scan() {
					t.Fatalf("the process died: %v", cmd.Wait())
				}
			}
		})
	}
}

// stopInHandlerAt stops process pid with one of its threads at the start of a signal
// handler that will return to addr.
func stopInHandlerAt(t *testing.T, pid int, addr uintptr) {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// wait for the thread's next stop, and return its signal
	stop := func(tid int) unix.Signal {
		var ws unix.WaitStatus
		if _, err := unix.Wait4(tid, &ws, unix.WALL, nil); err != nil || !ws.Stopped() {
			t.Fatalf("waiting for thread %d: %v, status %#x", tid, err, ws)
		}
		return ws.StopSignal()
	}
	var tids []int
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); {
		if len(tids) == 0 {
			tasks, err := os.ReadDir("/proc/" + strconv.Itoa(pid) + "/task")
			if err != nil {
				t.Fatal(err)
			}
			for _, task := range tasks {
				tid, _ := strconv.Atoi(task.Name())
				tids = append(tids, tid)
			}
		}
		tid := tids[0]
		tids = tids[1:]
		if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/syscall", tid)); err != nil || string(b) != "running\n" {
			continue // asleep
		}
		if err := unix.PtraceSeize(tid); err != nil {
			t.Fatal(err)
		}
		if err := unix.PtraceInterrupt(tid); err != nil {
			t.Fatal(err)
		}
		stop(tid)
		var regs unix.PtraceRegs
		for range 2000 {
			if err := unix.PtraceGetRegs(tid, &regs); err != nil {
				t.Fatal(err)
			}
			if regs.Pc == uint64(addr) {
				break
			}
			if err := unix.PtraceSingleStep(tid); err != nil {
				t.Fatal(err)
			}
			stop(tid)
		}
		if regs.Pc != uint64(addr) {
			unix.PtraceDetach(tid) //nolint:errcheck
			continue
		}
		if err := unix.Tgkill(pid, tid, unix.SIGURG); err != nil {
			t.Fatal(err)
		}
		if err := unix.PtraceCont(tid, 0); err != nil {
			t.Fatal(err)
		}
		if sig := stop(tid); sig != unix.SIGURG {
			t.Fatalf("stopped by %v, want SIGURG", sig)
		}
		// Deliver it, and run no further than the start of the handler.
		if _, _, e := unix.Syscall6(unix.SYS_PTRACE, unix.PTRACE_SINGLESTEP, uintptr(tid), 0, uintptr(unix.SIGURG), 0, 0); e != 0 {
			t.Fatal(e)
		}
		stop(tid)
		if err := unix.Kill(pid, syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		if err := unix.PtraceDetach(tid); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond) // for every thread to stop
		return
	}
	t.Fatalf("no thread got to %#x", addr)
}
