//go:build linux

package procmem

import (
	"os/exec"
	"runtime"
	"testing"
	"time"
)

// Go gives a Tracer a thread that has been used before. If the program started a process
// from that thread, wait4 there also reports what happens to that process, WNOTHREAD or
// not, and then its owner never hears of it.
func TestTracerDoesNotTakeOtherProcessesExits(t *testing.T) {
	for i := 0; i < 50; i++ {
		var cmds []*exec.Cmd
		started := make(chan *exec.Cmd)
		for range 4 {
			go func() {
				cmd := exec.Command("true")
				if err := cmd.Start(); err != nil {
					t.Error(err)
				}
				started <- cmd
			}()
		}
		for range 4 {
			cmds = append(cmds, <-started)
		}
		var tracers []*Tracer
		for range 2 * runtime.GOMAXPROCS(0) {
			tracers = append(tracers, NewTracer())
		}
		time.Sleep(5 * time.Millisecond) // the processes exit
		for _, tr := range tracers {
			if pid, _, err := tr.WaitAnyNonBlocking(); err == nil && pid != 0 {
				t.Errorf("round %d: a Tracer with no tracee got an event for pid %d", i, pid)
			}
			tr.Close()
		}
		for _, cmd := range cmds {
			if err := cmd.Wait(); err != nil {
				t.Errorf("round %d: Wait: %v", i, err)
			}
		}
		if t.Failed() {
			return
		}
	}
}
