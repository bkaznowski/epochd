//go:build linux && (amd64 || arm64)

package main

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/agentpb"
	"github.com/bkaznowski/epochd/internal/ptracetest"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// groupInjector is the real injector over a process group standing in for a
// container.
type groupInjector struct{ realInjector }

func (groupInjector) pids(id string) ([]int, error) {
	pgid, err := strconv.Atoi(id)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if g, err := syscall.Getpgid(pid); err == nil && g == pgid {
			out = append(out, pid)
		}
	}
	return out, nil
}

func (g groupInjector) scan() (func(string) ([]int, error), error) { return g.pids, nil }

func (groupInjector) holds(id string, pid int) bool {
	g, err := syscall.Getpgid(pid)
	return err == nil && strconv.Itoa(g) == id
}

// A program the container exec's after the timeshift was applied must end up on
// the fake clock without anyone updating the timeshift.
func TestSyncFakesAProgramStartedLater(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("needs bash")
	}
	cmd := exec.Command("sh", "-c", `read go; exec bash -c 'while :; do sleep 0.2; printf "%(%Y)T\n" -1; done'`)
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
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})

	c, svc := startServerWith(t, groupInjector{})
	_, err = c.Inject(context.Background(), &agentpb.InjectRequest{
		ContainerId: strconv.Itoa(cmd.Process.Pid),
		TargetTime:  timestamppb.New(time.Date(2040, 6, 1, 0, 0, 0, 0, time.UTC)),
		Freeze:      true,
	})
	ptracetest.Check(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); svc.syncLoop(ctx, 100*time.Millisecond) }()
	defer func() { cancel(); <-done }()

	// Only now does the shell replace itself, which drops its hooks. bash's
	// printf reads the clock in the shell's own process; a program as short-lived
	// as date would finish between two passes.
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	found := make(chan struct{})
	go func() {
		s := bufio.NewScanner(stdout)
		for s.Scan() {
			if strings.TrimSpace(s.Text()) == "2040" {
				close(found)
				return
			}
		}
	}()
	select {
	case <-found:
	case <-time.After(15 * time.Second):
		t.Fatal("the program started after Inject never saw the fake time")
	}
}
