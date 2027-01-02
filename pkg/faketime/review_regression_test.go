//go:build linux && (amd64 || arm64)

package faketime

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"testing"
)

func TestStopAfterContextCancellation(t *testing.T) {
	needTool(t, "sh")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := NewTestSession(t, in2030, WithMode(ModePreload))
	cmd := exec.CommandContext(ctx, "sh", "-c", `trap 'exit 0' TERM; echo ready; while :; do :; done`)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	lines := startReading(t, s, cmd)
	if !lines.Scan() || lines.Text() != "ready" {
		t.Fatal("program did not become ready")
	}
	cancel()
	status, err := s.WaitPID(cmd.Process.Pid)
	if status.ExitStatus() != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitPID returned %v, %v", status, err)
	}
	if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
}
