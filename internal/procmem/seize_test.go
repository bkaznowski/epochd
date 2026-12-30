//go:build linux

package procmem

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const seizeHelperEnv = "EPOCHD_SEIZE_HELPER"

// The helpers run here, before the tests, because this is the program's first thread.
func init() {
	switch os.Getenv(seizeHelperEnv) {
	case "signals":
		usr1 := make(chan os.Signal, 1)
		signal.Notify(usr1, unix.SIGUSR1)
		for range 3 { // threads that are asleep in the kernel
			go func() { unix.Poll(nil, -1) }() //nolint:errcheck
		}
		time.Sleep(50 * time.Millisecond)
		os.Stdout.WriteString("ready\n") //nolint:errcheck
		<-usr1
		os.Stdout.WriteString("got SIGUSR1\n") //nolint:errcheck
		select {}
	case "first thread exits":
		os.Stdout.WriteString("ready\n") //nolint:errcheck
		go func() {
			for {
				time.Sleep(10 * time.Millisecond)
			}
		}()
		syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0) //nolint:errcheck
	case "vfork":
		os.Stdout.WriteString("ready\n") //nolint:errcheck
		// The child has memory of its own (no CLONE_VM), so all that it shares with a
		// real vfork is that the parent cannot be stopped until it is gone.
		pid, _, _ := syscall.RawSyscall(syscall.SYS_CLONE, unix.CLONE_VFORK|uintptr(unix.SIGCHLD), 0, 0)
		if pid == 0 {
			syscall.RawSyscall(syscall.SYS_PRCTL, unix.PR_SET_PDEATHSIG, uintptr(unix.SIGKILL), 0) //nolint:errcheck
			for {
				syscall.RawSyscall6(syscall.SYS_PPOLL, 0, 0, 0, 0, 0, 0) //nolint:errcheck
			}
		}
		select {}
	}
}

// startSeizeHelper starts one of the helpers, and returns once it is ready. What it prints
// after that comes from lines.
func startSeizeHelper(t *testing.T, name string) (cmd *exec.Cmd, lines <-chan string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command(exe)
	cmd.Env = append(os.Environ(), seizeHelperEnv+"="+name)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	printed := make(chan string, 10)
	go func() {
		for sc := bufio.NewScanner(out); sc.Scan(); {
			printed <- sc.Text()
		}
	}()
	requireLine(t, printed, "ready")
	return cmd, printed
}

// requireLine checks what a helper prints next.
func requireLine(t *testing.T, lines <-chan string, want string) {
	t.Helper()
	select {
	case l := <-lines:
		if l != want {
			t.Errorf("the helper printed %q, want %q", l, want)
		}
	case <-time.After(20 * time.Second):
		t.Errorf("the helper never printed %q", want)
	}
}

// signalWhileSeizing makes the next Seize send sig to a thread between attaching to it and
// asking it to stop, and wait until the signal has stopped it. pick chooses the thread.
func signalWhileSeizing(t *testing.T, sig unix.Signal, pick func(tid int) bool) {
	t.Helper()
	sent := false
	testAfterSeize = func(tid int) {
		if sent || !pick(tid) {
			return
		}
		sent = true
		if err := unix.Tgkill(ThreadGroup(tid), tid, sig); err != nil {
			t.Errorf("tgkill: %v", err)
		}
		if !waitThreadStateIn(tid, "t", 10*time.Second) {
			t.Error("the signal did not stop the thread")
		}
	}
	t.Cleanup(func() {
		testAfterSeize = nil
		if !sent {
			t.Error("no signal was sent: the scenario did not arise")
		}
	})
}

// A signal that arrives between attaching to a thread and stopping it must have its effect,
// whichever of the threads it was for.
func TestSeizeDeliversASignalThatArrivesMeanwhile(t *testing.T) {
	// It would be a mistake to let the thread enter the handler now: see waitInterrupt.
	for _, tt := range []struct {
		name string
		pick func(pid, tid int) bool
	}{
		{"first thread", func(pid, tid int) bool { return tid == pid }},
		{"another thread", func(pid, tid int) bool { return tid != pid }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd, lines := startSeizeHelper(t, "signals")
			pid := cmd.Process.Pid
			signalWhileSeizing(t, unix.SIGUSR1, func(tid int) bool { return tt.pick(pid, tid) })
			tr := seizeForTest(t, pid)
			pending := 0
			for _, tid := range allThreads(t, pid) {
				if st := threadState(t, pid, tid); st != "t" {
					t.Errorf("thread %d is in state %q after Seize, want t", tid, st)
				}
				if signalPending(tid, "SigPnd", unix.SIGUSR1) {
					pending++
				}
			}
			if pending != 1 {
				t.Errorf("the signal is pending for %d threads after Seize, want 1", pending)
			}
			if err := tr.Detach(); err != nil {
				t.Fatal(err)
			}
			requireLine(t, lines, "got SIGUSR1")
		})
	}
}

// When the process is killed, Seize says that it is gone, and its parent still finds out how
// it ended.
func TestSeizeOfAProcessThatDiesMeanwhile(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	pid := cmd.Process.Pid
	if !waitThreadStateIn(pid, "S", 5*time.Second) {
		t.Fatal("sleep never went to sleep")
	}
	testAfterSeize = func(tid int) {
		unix.Kill(tid, unix.SIGKILL) //nolint:errcheck
		if !waitThreadStateIn(tid, "Z", 10*time.Second) {
			t.Error("the process did not die")
		}
	}
	t.Cleanup(func() { testAfterSeize = nil })

	tr := NewTracer()
	err := tr.Seize(pid)
	tr.Close()
	if errors.Is(err, unix.EPERM) {
		t.Skipf("ptrace not permitted here: %v", err)
	}
	if !errors.Is(err, unix.ESRCH) {
		t.Errorf("Seize = %v, want ESRCH: the process has exited", err)
	}
	requireSignalled(t, cmd, unix.SIGKILL)
}

// requireSignalled checks that cmd.Wait reports that cmd was ended by sig.
func requireSignalled(t *testing.T, cmd *exec.Cmd, sig unix.Signal) {
	t.Helper()
	err := cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != sig {
		t.Errorf("cmd.Wait = %v, want an exit by %v", err, sig)
	}
}

// A process that was killed and not collected by its parent yet has exited too. The kernel
// refuses to attach to it with the error for a lack of permission.
func TestSeizeOfAZombieIsNoSuchProcess(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	cmd.Process.Kill() //nolint:errcheck
	if !waitThreadStateIn(cmd.Process.Pid, "Z", 10*time.Second) {
		t.Fatal("sleep did not die")
	}
	tr := NewTracer()
	defer tr.Close()
	if err := tr.Seize(cmd.Process.Pid); !errors.Is(err, unix.ESRCH) {
		t.Errorf("Seize = %v, want ESRCH", err)
	}
	requireSignalled(t, cmd, unix.SIGKILL)
}

// But a process whose first thread has exited looks the same, and is not gone.
func TestSeizeOfAProcessWithoutItsFirstThread(t *testing.T) {
	cmd, _ := startSeizeHelper(t, "first thread exits")
	pid := cmd.Process.Pid
	if !waitThreadStateIn(pid, "Z", 10*time.Second) {
		t.Skip("the first thread did not exit")
	}
	tr := NewTracer()
	defer tr.Close()
	if err := tr.Seize(pid); err == nil || errors.Is(err, unix.ESRCH) {
		t.Errorf("Seize = %v, want an error that does not say that the process is gone", err)
	}
}

// With LeaveExit, a death while injected code runs is left for the parent as well.
func TestLeaveExitWhileDriving(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	pid := cmd.Process.Pid
	if !waitThreadStateIn(pid, "S", 5*time.Second) {
		t.Fatal("sleep never went to sleep")
	}
	tr := NewTracer()
	defer tr.Close()
	tr.LeaveExit = true
	if err := tr.Seize(pid); err != nil {
		t.Skipf("ptrace not permitted here: %v", err)
	}
	time.AfterFunc(100*time.Millisecond, func() { unix.Kill(pid, unix.SIGKILL) }) //nolint:errcheck
	if err := tr.ContUntilTrap(); err == nil || !strings.Contains(err.Error(), "died") {
		t.Errorf("ContUntilTrap = %v, want an error that says the process died", err)
	}
	tr.Detach() //nolint:errcheck
	requireSignalled(t, cmd, unix.SIGKILL)
}

// staysInState reports whether a thread is in a state each time that it is looked at for d.
// Any thread can be in "D" for a moment, for a page fault for example.
func staysInState(tid int, state string, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if !strings.HasPrefix(statusField(tid, "State"), state) {
			return false
		}
	}
	return true
}

// A thread that cannot be stopped must not keep the caller waiting, and the others
// stopped, for as long as that lasts.
func TestSeizeGivesUpOnAThreadThatCannotStop(t *testing.T) {
	cmd, _ := startSeizeHelper(t, "vfork")
	pid := cmd.Process.Pid
	stuck := 0
	for deadline := time.Now().Add(10 * time.Second); stuck == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no thread waits for its vfork child: the scenario did not arise")
		}
		for _, tid := range allThreads(t, pid) {
			if staysInState(tid, "D", 200*time.Millisecond) {
				stuck = tid
			}
		}
	}

	tr := NewTracer()
	defer tr.Close()
	tr.SeizeWait = 300 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- tr.Seize(pid) }()
	select {
	case err := <-done:
		if errors.Is(err, unix.EPERM) {
			t.Skipf("ptrace not permitted here: %v", err)
		}
		if err == nil || !strings.Contains(err.Error(), strconv.Itoa(stuck)) {
			t.Errorf("Seize = %v, want an error that names thread %d", err, stuck)
		}
	case <-time.After(20 * time.Second):
		cmd.Process.Kill() //nolint:errcheck // or the Tracer would never end
		t.Fatal("Seize is still waiting")
	}
	tr.Close()
	for _, tid := range allThreads(t, pid) {
		released := false
		for deadline := time.Now().Add(10 * time.Second); !released && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			st, tracer := stateAndTracer(tid)
			released = tracer == "0" && st != 't'
		}
		if !released {
			t.Errorf("thread %d is still traced or stopped after Close", tid)
		}
	}
}
