//go:build linux && (amd64 || arm64)

package procmem

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const signalledEnv = "PROCMEM_TEST_SIGNALLED"

// Not a test: a process that starts threads and is sent signals all the time.
func TestSignalledHelper(t *testing.T) {
	if os.Getenv(signalledEnv) == "" {
		t.Skip("only runs as a child process")
	}
	for range 3 {
		go func() {
			for {
				done := make(chan struct{})
				go func() {
					runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
					close(done)
				}()
				<-done
			}
		}()
	}
	for {
		syscall.Kill(os.Getpid(), syscall.SIGURG) //nolint:errcheck // Go ignores it
	}
}

// The kernel forgets a request to stop if the tracee stops for another reason first, such
// as a signal or having started a thread. Asking only once left the tracee attached, after waiting in vain.
func TestDetachFromABusyProcess(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestSignalledHelper$")
	cmd.Env = append(os.Environ(), signalledEnv+"=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	time.Sleep(100 * time.Millisecond)

	for i := range 100 {
		tr := NewTracer()
		if err := tr.Seize(cmd.Process.Pid); err != nil {
			tr.Close()
			t.Fatal(err)
		}
		threads, err := tr.KeepThreads(unix.PTRACE_O_TRACECLONE)
		if err == nil {
			err = tr.Cont(0)
		}
		if err == nil {
			err = tr.DetachAll(append(threads, cmd.Process.Pid))
		}
		tr.Close()
		if err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
	}
}
