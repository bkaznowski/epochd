//go:build linux && (amd64 || arm64)

package faketime

import (
	"bytes"
	"os/exec"
	"syscall"
	"testing"
)

func TestDirectWaitReleasesCommand(t *testing.T) {
	needTool(t, "true")
	for _, action := range []string{"Prune", "Stop"} {
		t.Run(action, func(t *testing.T) {
			s := NewSession(in2030, WithMode(ModePreload))
			defer s.Close() //nolint:errcheck
			cmd := exec.CommandContext(t.Context(), "true")
			cmd.Stdout = new(bytes.Buffer)
			if err := s.Start(cmd); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			if action == "Prune" {
				s.Prune()
			} else if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			if len(s.cmds) != 0 || len(s.cmdWaiters) != 0 {
				t.Fatalf("retained %d commands and %d waits", len(s.cmds), len(s.cmdWaiters))
			}
			if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPruneBeforeWaitPID(t *testing.T) {
	needTool(t, "sh")
	s := NewTestSession(t, in2030, WithMode(ModePreload))
	cmd := exec.Command("sh", "-c", "exit 7")
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	eventually(t, "program to exit", func() bool { return !processRunning(pid) })
	s.Prune()
	status, err := s.WaitPID(pid)
	if err != nil || status.ExitStatus() != 7 {
		t.Fatalf("want exit 7, got %v, %v", status, err)
	}
}
