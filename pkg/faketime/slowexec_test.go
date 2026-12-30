//go:build linux && (amd64 || arm64)

package faketime

import (
	"bytes"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A child that is still being hooked after its exec when the clock changes, for longer
// than the change waits for it, must run on the new clock all the same. It used to keep
// the old one for good, and nothing said so.
func TestClockChangeDuringASlowExec(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Session) error
	}{
		{"SetTime", func(s *Session) error { return s.SetTime(time.Date(2040, 6, 1, 0, 0, 0, 0, time.UTC)) }},
		{"Freeze", func(s *Session) error { return s.Freeze(time.Date(2040, 6, 1, 0, 0, 0, 0, time.UTC)) }},
	} {
		// The change comes either before the tracker has read which time the child is to
		// get, or between that and the child's new hooks being recorded.
		for _, script := range []string{"sh -c 'read x; exec date -u +%Y'; exit 0", "read x; exec date -u +%Y"} {
			for _, late := range []bool{false, true} {
				who := "child"
				if strings.HasPrefix(script, "read") {
					who = "itself"
				}
				t.Run(fmt.Sprintf("%s/%s/late=%t", tc.name, who, late), func(t *testing.T) {
					inExec, changed := make(chan struct{}), make(chan struct{})
					held := false
					stop := func(pid int, hooked bool) {
						if !held && hooked == late && processName(pid) == "date" {
							held = true
							close(inExec)
							<-changed
						}
					}
					testDuringRehook.Store(&stop)
					defer testDuringRehook.Store(nil)

					s := NewTestSession(t, time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC))
					// Runs before the session's cleanup, which waits for the tracker.
					release := func() {
						select {
						case <-changed:
						default:
							close(changed)
						}
					}
					t.Cleanup(release)

					var out bytes.Buffer
					cmd := exec.Command("sh", "-c", script)
					cmd.Stdout = &out
					in, err := cmd.StdinPipe()
					if err != nil {
						t.Fatal(err)
					}
					if err := s.Start(cmd); err != nil {
						t.Fatal(err)
					}
					if _, err := io.WriteString(in, "go\n"); err != nil {
						t.Fatal(err)
					}
					select {
					case <-inExec:
					case <-time.After(10 * time.Second):
						t.Fatal("nothing ran date")
					}
					if err := tc.change(s); err != nil {
						t.Errorf("the change reported %v", err)
					}
					release()
					if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
						t.Fatal(err)
					}
					_ = cmd.Wait() // the tracker reaped it; this waits for the output
					if got := strings.TrimSpace(out.String()); got != "2040" {
						t.Errorf("the program saw the year %s, want 2040", got)
					}
				})
			}
		}
	}
}
