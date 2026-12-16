//go:build linux

package faketime

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A tracked process that forks and whose child execs: the shell runs date (fork +
// exec) and then keeps going. The exec'd child must be on the fake clock, must not
// crash, and the shell must survive to print the rest of its output and exit
// normally. The older fork-and-exec tests tolerate a failed re-injection after the
// exec, which is how this stayed broken.
func TestTrackedShellForksAndExecsDate(t *testing.T) {
	needTool(t, "sh", "date")
	target := time.Now().Add(72 * time.Hour)

	s := NewSession(target, WithTracking())
	t.Cleanup(func() { s.Close() }) //nolint:errcheck

	cmd := exec.Command("/bin/sh", "-c", "/bin/date -u +%s; echo hi")
	// A file, not a bytes.Buffer: for a tracked process nothing calls cmd.Wait, so
	// nothing would wait for the goroutine exec uses to copy into a Buffer.
	outPath := filepath.Join(t.TempDir(), "out")
	outFile, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer outFile.Close()
	cmd.Stdout = outFile
	if err := s.Start(cmd); err != nil {
		t.Fatalf("Start: %v", err)
	}

	output := func() string { b, _ := os.ReadFile(outPath); return string(b) }

	type result struct {
		ws  syscall.WaitStatus
		err error
	}
	done := make(chan result, 1)
	go func() {
		ws, err := s.WaitPID(cmd.Process.Pid)
		done <- result{syscall.WaitStatus(ws), err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("WaitPID: %v", r.err)
		}
		if !r.ws.Exited() || r.ws.ExitStatus() != 0 {
			t.Fatalf("the shell did not exit cleanly: %v (output %q)", r.ws, output())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the shell never finished (output so far %q)", output())
	}

	lines := strings.Fields(output())
	if len(lines) != 2 || lines[1] != "hi" {
		t.Fatalf("output = %q, want the date and then \"hi\"", output())
	}
	if got := parseEpoch(t, lines[0]); !near(got, target.Unix()) {
		t.Errorf("the exec'd date printed %d, want ~%d: it was not re-injected after its exec", got, target.Unix())
	}
	for _, ct := range s.trackers {
		if err := ct.Err(); err != nil && !strings.Contains(err.Error(), "exited unexpectedly") {
			t.Errorf("tracker error: %v", err)
		}
	}
}
