//go:build linux && (amd64 || arm64)

package procmem

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const floodedEnv = "PROCMEM_TEST_FLOODED"

// Not a test: a process whose main thread always has another signal waiting for it.
func TestFloodedHelper(t *testing.T) {
	if os.Getenv(floodedEnv) == "" {
		t.Skip("only runs as a child process")
	}
	pid := os.Getpid()
	for range 3 {
		go func() {
			runtime.LockOSThread()
			for {
				unix.Tgkill(pid, pid, unix.SIGURG) //nolint:errcheck // Go ignores it
			}
		}()
	}
	time.Sleep(time.Hour)
}

// Resuming the thread at each signal, and asking it to stop once none is waiting, never
// got to the asking: there is always one more.
func TestDetachFromAThreadFloodedWithSignals(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestFloodedHelper$")
	cmd.Env = append(os.Environ(), floodedEnv+"=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	time.Sleep(100 * time.Millisecond)

	for i := range 200 {
		tr := NewTracer()
		var threads []int
		err := tr.Seize(cmd.Process.Pid)
		if err == nil {
			threads, err = tr.KeepThreads(unix.PTRACE_O_TRACECLONE)
		}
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
	// Detached, and running: neither stopped nor traced.
	state := procState(cmd.Process.Pid)
	if !strings.Contains(state, "TracerPid: 0") || strings.Contains(state, "stop") {
		t.Fatalf("after detaching: %s", state)
	}
}
