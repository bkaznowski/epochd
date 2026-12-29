//go:build linux

package inject

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestInjectHelperSignalledClock reads the clock on several threads, which are sent
// signals all the time, as the Go runtime and profilers do.
func TestInjectHelperSignalledClock(t *testing.T) {
	if os.Getenv(helperEnv) != "signals" {
		t.Skip()
	}
	for i := 0; i < 4; i++ {
		go func() {
			for {
				_ = time.Now()
			}
		}()
	}
	pid := os.Getpid()
	go func() {
		for {
			tasks, _ := os.ReadDir("/proc/self/task")
			for range 200 {
				for _, task := range tasks {
					var tid int
					fmt.Sscan(task.Name(), &tid)          //nolint:errcheck
					unix.Tgkill(pid, tid, syscall.SIGURG) //nolint:errcheck
				}
			}
		}
	}()
	fmt.Println("ready")
	time.Sleep(time.Minute)
}

// A thread in a signal handler goes back to where the signal found it. That can be in the
// hook, long after Uninstall made sure that no thread was running there.
func TestUninstallWhileSignalsArrive(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestInjectHelperSignalledClock$", "-test.v")
	cmd.Env = append(os.Environ(), helperEnv+"=signals")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	for sc := bufio.NewScanner(out); sc.Scan() && sc.Text() != "ready"; {
	}

	pid := cmd.Process.Pid
	for end, i := time.Now().Add(3*time.Second), 0; time.Now().Before(end); i++ {
		h := injectOrSkip(t, pid, time.Now().Add(24*time.Hour))
		time.Sleep(time.Millisecond)
		if err := h.Uninstall(); err != nil {
			t.Fatalf("Uninstall %d: %v", i, err)
		}
		time.Sleep(time.Millisecond)
		requireAlive(t, pid, fmt.Sprintf("its clock was changed and restored (time %d)", i+1))
	}
	if n := rwxPages(t, pid); n != 1 {
		t.Errorf("%d trampoline pages in the end, want 1 that was used every time", n)
	}
}
