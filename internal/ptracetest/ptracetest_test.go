//go:build linux

package ptracetest

import (
	"errors"
	"fmt"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

// recorder notes how a test ended.
type recorder struct {
	testing.TB
	ended string
}

func (*recorder) Helper()                 {}
func (r *recorder) Skipf(string, ...any)  { r.ended = "skipped"; runtime.Goexit() }
func (r *recorder) Fatalf(string, ...any) { r.ended = "failed"; runtime.Goexit() }

func TestCheck(t *testing.T) {
	refused := fmt.Errorf("procmem: attach: %w", unix.EPERM)
	overGRPC := errors.New("rpc error: code = Internal desc = inject container 12: procmem: attach: operation not permitted")
	for _, c := range []struct {
		name    string
		err     error
		require string
		want    string
	}{
		{"attached", nil, "", "went on"},
		{"attached, required", nil, "1", "went on"},
		{"refused", refused, "", "skipped"},
		{"refused, over gRPC", overGRPC, "", "skipped"},
		{"refused, required", refused, "1", "failed"},
		{"refused, over gRPC, required", overGRPC, "1", "failed"},
		{"another error", errors.New("injection is broken"), "", "failed"},
		{"another error of the kernel", fmt.Errorf("attach: %w", unix.ESRCH), "", "failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(RequireEnv, c.require)
			r := &recorder{ended: "went on"}
			done := make(chan struct{})
			go func() { defer close(done); Check(r, c.err) }()
			<-done
			if r.ended != c.want {
				t.Errorf("the test %s, want %s", r.ended, c.want)
			}
		})
	}
}
