//go:build linux && (amd64 || arm64)

package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/agentpb"
	"github.com/bkaznowski/epochd/internal/ptracetest"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// startGroup runs a bash script in a process group of its own, which groupInjector takes
// for a container, and puts it on a clock frozen in 2040. The script runs up to its first
// `read` until something is written to stdin.
func startGroup(t *testing.T, script string) (cmd *exec.Cmd, stdin io.Writer, lines <-chan string, svc *server, handle string) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("needs bash")
	}
	cmd = exec.Command("bash", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	out := make(chan string)
	go func() {
		s := bufio.NewScanner(stdout)
		for s.Scan() {
			select {
			case out <- s.Text():
			case <-done:
				return
			}
		}
	}()

	svc = newServerWith(testLogger(), groupInjector{})
	resp, err := svc.Inject(context.Background(), &agentpb.InjectRequest{
		ContainerId: strconv.Itoa(cmd.Process.Pid),
		TargetTime:  timestamppb.New(time.Date(2040, 6, 1, 0, 0, 0, 0, time.UTC)),
		Freeze:      true,
	})
	ptracetest.Check(t, err)
	return cmd, stdin, out, svc, resp.HandleId
}

func waitForLine(t *testing.T, lines <-chan string, want string) {
	t.Helper()
	timeout := time.After(60 * time.Second)
	last := "nothing"
	for {
		select {
		case last = <-lines:
			if last == want {
				return
			}
		case <-timeout:
			t.Fatalf("never saw %q; the last line was %q", want, last)
		}
	}
}

// No sync pass runs here, so the agent first hears of the forked shell when it stops.
func TestDrainPutsAForkedProcessOnTheRealClock(t *testing.T) {
	_, stdin, lines, svc, _ := startGroup(t,
		`read go; (while :; do sleep 0.1; TZ=UTC printf "%(%Y)T\n" -1; done) & wait`)
	if _, err := io.WriteString(stdin, "go\n"); err != nil {
		t.Fatal(err)
	}
	waitForLine(t, lines, "2040")
	svc.drain(context.Background())
	waitForLine(t, lines, strconv.Itoa(time.Now().UTC().Year()))
}

func TestReleaseAfterTheProcessExecd(t *testing.T) {
	cmd, stdin, _, svc, handle := startGroup(t, `read go; exec sleep 1000`)
	if _, err := io.WriteString(stdin, "go\n"); err != nil {
		t.Fatal(err)
	}
	comm := "/proc/" + strconv.Itoa(cmd.Process.Pid) + "/comm"
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(comm); err == nil && strings.TrimSpace(string(b)) == "sleep" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the shell never exec'd sleep")
		}
	}
	if _, err := svc.Release(context.Background(), &agentpb.ReleaseRequest{HandleId: handle}); err != nil {
		t.Errorf("Release: %v", err)
	}
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("the process did not survive: %v", err)
	}
}

func TestReleaseAfterTheProcessBecameAZombie(t *testing.T) {
	cmd, _, _, svc, handle := startGroup(t, `read go`)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// Wait until it has exited, without reaping it.
	for {
		err := unix.Waitid(unix.P_PID, cmd.Process.Pid, nil, unix.WEXITED|unix.WNOWAIT, nil)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EINTR) {
			t.Fatal(err)
		}
	}
	if _, err := svc.Release(context.Background(), &agentpb.ReleaseRequest{HandleId: handle}); err != nil {
		t.Errorf("Release: %v", err)
	}
}
