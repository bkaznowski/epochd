//go:build linux && (amd64 || arm64)

package faketime

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"testing"
)

type failedOutput struct{ err error }

func (w failedOutput) Write([]byte) (int, error) { return 0, w.err }

func TestWriterErrorsSurviveWaitAndStop(t *testing.T) {
	needTool(t, "echo", "false")
	downstream := exec.Command("false").Run()
	var exit *exec.ExitError
	if !errors.As(downstream, &exit) {
		t.Fatalf("expected downstream exit error, got %v", downstream)
	}
	for _, cause := range []error{fmt.Errorf("output: %w", downstream), fmt.Errorf("output: %w", context.DeadlineExceeded), context.Canceled, context.DeadlineExceeded, fmt.Errorf("output: %w", syscall.ECHILD)} {
		t.Run(cause.Error(), func(t *testing.T) {
			s := NewSession(in2030, WithMode(ModePreload))
			defer s.Close() //nolint:errcheck
			cmd := exec.Command("echo", "data")
			if cause == context.Canceled || cause == context.DeadlineExceeded {
				cmd = exec.CommandContext(t.Context(), "echo", "data")
			}
			cmd.Stdout = failedOutput{cause}
			if err := s.Start(cmd); err != nil {
				t.Fatal(err)
			}
			status, err := s.WaitPID(cmd.Process.Pid)
			if status.ExitStatus() != 0 || !errors.Is(err, cause) {
				t.Errorf("WaitPID returned %v, %v, want exit 0 and %v", status, err, cause)
			}
			if err := s.Stop(cmd, syscall.SIGTERM); !errors.Is(err, cause) {
				t.Errorf("Stop returned %v, want %v", err, cause)
			}
		})
	}
}
