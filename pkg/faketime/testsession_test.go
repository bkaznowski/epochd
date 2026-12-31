//go:build linux && (amd64 || arm64)

package faketime

import (
	"bufio"
	"bytes"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/ptracetest"
)

// startReading starts cmd in s and returns the lines it writes.
func startReading(t *testing.T, s *Session, cmd *exec.Cmd) *bufio.Scanner {
	t.Helper()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	return bufio.NewScanner(out)
}

func readPID(t *testing.T, lines *bufio.Scanner) int {
	t.Helper()
	if !lines.Scan() {
		t.Fatal("no pid written")
	}
	pid, err := strconv.Atoi(lines.Text())
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func requireGone(t *testing.T, what string, pid int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); processRunning(pid); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck
			t.Errorf("%s (pid %d) still runs after the test", what, pid)
			return
		}
	}
}

func TestNewTestSessionFollowsChildren(t *testing.T) {
	needTool(t, "sh", "date")
	s := NewTestSession(t, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	cmd := exec.Command("sh", "-c", "while read x; do date -u +%Y; done")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	lines := startReading(t, s, cmd)
	for _, year := range []string{"2030", "2035"} {
		target, _ := time.Parse("2006", year)
		if err := s.SetTime(target); err != nil {
			t.Fatal(err)
		}
		in.Write([]byte("\n")) //nolint:errcheck
		if lines.Scan(); lines.Text() != year {
			t.Errorf("a child process sees the year %q, want %s", lines.Text(), year)
		}
	}
}

// Whatever a test leaves running has to go when it ends, and quickly.
func TestNewTestSessionCleansUp(t *testing.T) {
	needTool(t, "sh", "sleep")
	for name, script := range map[string]string{
		"program and child":         "sleep 300 & echo $!; echo $$; wait",
		"child of a finished one":   "sleep 300 >/dev/null & echo $!; echo $$",
		"child that ignores a stop": "sh -c 'trap \"\" TERM; echo $$; while :; do sleep 0.05; done' & sleep 0.2; echo $$; wait",
	} {
		t.Run(name, func(t *testing.T) {
			var child, parent int
			var ended time.Time
			if !t.Run("test", func(t *testing.T) {
				s := NewTestSession(t, time.Now().Add(24*time.Hour))
				lines := startReading(t, s, exec.Command("sh", "-c", script))
				child, parent = readPID(t, lines), readPID(t, lines)
				time.Sleep(50 * time.Millisecond)
				ended = time.Now()
			}) {
				return
			}
			if took := time.Since(ended); took > leftoverTimeout+3*time.Second {
				t.Errorf("cleanup took %v", took)
			}
			requireGone(t, "the child", child)
			requireGone(t, "the program", parent)
		})
	}
}

// The session keeps no list of the children of a program that it does not track.
func TestNewTestSessionStopsChildrenItDoesNotTrack(t *testing.T) {
	needTool(t, "sh", "sleep")
	for name, opt := range map[string]SessionOption{
		"preload": WithMode(ModePreloadEnv),
		"vdso":    WithTrackingFilter(func(string) bool { return false }),
	} {
		t.Run(name, func(t *testing.T) {
			var child, grandchild int
			t.Run("test", func(t *testing.T) {
				s := NewTestSession(t, time.Now().Add(24*time.Hour), opt)
				lines := startReading(t, s, exec.Command("sh", "-c",
					"sh -c 'trap \"\" TERM; echo $$; sleep 300 >/dev/null & echo $!; while :; do wait; done' & wait"))
				child, grandchild = readPID(t, lines), readPID(t, lines)
			})
			requireGone(t, "the child", child)
			requireGone(t, "the grandchild", grandchild)
		})
	}
}

func TestNewTestSessionLetsAProgramShutDown(t *testing.T) {
	needTool(t, "sh", "sleep")
	var lines *bufio.Scanner
	if !t.Run("test", func(t *testing.T) {
		s := NewTestSession(t, time.Now().Add(24*time.Hour))
		lines = startReading(t, s, exec.Command("sh", "-c", "trap 'echo bye; exit' TERM; echo ready; while :; do sleep 0.05; done"))
		if !lines.Scan() {
			t.Fatal("the program wrote nothing")
		}
	}) {
		return
	}
	if lines.Scan(); lines.Text() != "bye" {
		t.Errorf("the program was not asked to stop: it wrote %q", lines.Text())
	}
}

func TestNewTestSessionLeavesAttachedProcessesRunning(t *testing.T) {
	needTool(t, "sh", "sleep")
	cmd := exec.Command("sh", "-c", "read x; sleep 300 & echo $!; wait")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	child := 0
	t.Run("test", func(t *testing.T) {
		s := NewTestSession(t, time.Now().Add(24*time.Hour))
		ptracetest.Check(t, s.Attach(cmd.Process.Pid))
		in.Write([]byte("\n")) //nolint:errcheck
		child = readPID(t, bufio.NewScanner(out))
		time.Sleep(50 * time.Millisecond)
	})
	if child == 0 {
		return
	}
	defer syscall.Kill(child, syscall.SIGKILL) //nolint:errcheck
	time.Sleep(50 * time.Millisecond)
	if !processRunning(cmd.Process.Pid) {
		t.Error("the process that the session attached to was stopped")
	}
	if !processRunning(child) {
		t.Error("a child of the process that the session attached to was stopped")
	}
}

func TestWithChildWarnings(t *testing.T) {
	needTool(t, "sh", "sleep")
	// By its full path, because BusyBox's shell can run its own sleep without an exec.
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	child := sleep + " 300 & echo $!; wait"
	const warning = "do not follow the session's clock"
	for _, c := range []struct {
		name string
		opts []SessionOption
		cmd  string
		want int
	}{
		{"untracked", []SessionOption{WithChildWarnings()}, child, 1},
		{"no children", []SessionOption{WithChildWarnings()}, "echo 0; read x", 0},
		{"tracked", []SessionOption{WithChildWarnings(), WithTracking()}, child, 0},
		{"preload", []SessionOption{WithChildWarnings(), WithMode(ModePreloadEnv)}, child, 0},
		{"not asked for", nil, child, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			opts := append(c.opts, func(s *Session) { s.log = slog.New(slog.NewTextHandler(&buf, nil)) })
			s := NewSession(time.Now().Add(time.Hour), opts...)
			cmd := exec.Command("sh", "-c", c.cmd)
			if _, err := cmd.StdinPipe(); err != nil { // so that read waits
				t.Fatal(err)
			}
			child := readPID(t, startReading(t, s, cmd))
			t.Cleanup(func() {
				if child != 0 {
					syscall.Kill(child, syscall.SIGKILL) //nolint:errcheck
				}
				s.Stop(cmd, syscall.SIGKILL) //nolint:errcheck
				s.Close()                    //nolint:errcheck
			})
			// The shell writes the pid before the child has become sleep.
			for end := time.Now().Add(5 * time.Second); child != 0 && processName(child) != "sleep"; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("the child is %q, not sleep", processName(child))
				}
			}
			for range 3 {
				if err := s.Advance(time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			got := buf.String()
			if n := strings.Count(got, warning); n != c.want {
				t.Errorf("%d warnings for three clock changes, want %d:\n%s", n, c.want, got)
			}
			if want := "sleep (pid " + strconv.Itoa(child) + ")"; c.want > 0 && !strings.Contains(got, want) {
				t.Errorf("the warning does not name the child, %s:\n%s", want, got)
			}
		})
	}
}
