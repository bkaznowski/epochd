//go:build linux && (amd64 || arm64)

package faketime

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/ptracetest"
)

// TestStopAfterEverything calls Stop after every order of the other ways to end, wait for
// or let go of a program, for each way that a session can hold one. Fixes in this code have
// broken orders that nobody thought of. A failure names its order; repeat it with -run, as in
//
//	go test -run 'TestStopAfterEverything/tracking/exit_0/^close,quit,wait$'
//
// The steps are:
//
//	cancel   cancel the context, which asks the program to exit
//	quit     ask the program to exit, without the session
//	wait     cmd.Wait
//	waitpid  Session.WaitPID
//	close    Session.Close
//	prune    Session.Prune
func TestStopAfterEverything(t *testing.T) {
	needTool(t, "sh", "sleep")
	for mode, opts := range stopModes {
		tracked := mode == "tracking" || mode == "main thread"
		for _, status := range []int{0, 7} { // a program that failed hides other errors
			for _, steps := range stopOrders(tracked) {
				t.Run(fmt.Sprintf("%s/exit %d/%s", mode, status, orderName(steps)), func(t *testing.T) {
					t.Parallel()
					testStopAfter(t, opts, tracked, false, status, steps)
				})
			}
		}
	}
	for _, steps := range stopOrders(true) {
		t.Run("attached/"+orderName(steps), func(t *testing.T) {
			t.Parallel()
			testStopAfter(t, stopModes["tracking"], true, true, 0, steps)
		})
	}
}

func orderName(steps []string) string {
	if len(steps) == 0 {
		return "nothing"
	}
	return strings.Join(steps, ",")
}

// stopOrders returns every order of up to four steps that a caller may use.
func stopOrders(tracked bool) [][]string {
	orders := [][]string{nil}
	for next := orders; len(next[0]) < 4; {
		var longer [][]string
		for _, steps := range next {
			ended := slices.Contains(steps, "cancel") || slices.Contains(steps, "quit")
			for _, step := range []string{"cancel", "quit", "wait", "waitpid", "close", "prune"} {
				switch {
				case slices.Contains(steps, step):
				case ended && (step == "cancel" || step == "quit"):
				case !ended && (step == "wait" || step == "waitpid"): // would wait forever
				case step == "wait" && slices.Contains(steps, "waitpid"): // use one or the other
				case step == "waitpid" && slices.Contains(steps, "wait"):
				case step == "wait" && tracked && !slices.Contains(steps, "close"): // the tracker waits
				case step == "waitpid" && tracked && slices.Contains(steps, "prune"):
					// Prune forgets the program, so the documentation rules this out. WaitPID then
					// fails, and once in a while a cmd.Wait after it does not return.
				default:
					longer = append(longer, append(slices.Clone(steps), step))
				}
			}
		}
		orders = append(orders, longer...)
		next = longer
	}
	return orders
}

func testStopAfter(t *testing.T, opts []SessionOption, tracked, attach bool, status int, steps []string) {
	s := NewSession(in2030, opts...)
	defer s.Close() //nolint:errcheck
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// It takes a moment to exit, so that a Stop that does not wait is noticed.
	cmd := exec.CommandContext(ctx, "sh", "-c",
		fmt.Sprintf(`trap "sleep 0.03; exit %d" TERM; echo; while :; do sleep 0.01; done`, status))
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if attach {
		err = cmd.Start()
	} else {
		err = s.Start(cmd)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill() //nolint:errcheck // normally it has exited
	pid := cmd.Process.Pid
	if _, err := out.Read(make([]byte, 1)); err != nil {
		t.Fatalf("waiting for the program: %v", err)
	}
	if attach {
		ptracetest.Check(t, s.Attach(pid))
	}

	for i, step := range steps {
		before := steps[:i]
		inTime(t, step, func() {
			switch step {
			case "cancel":
				cancel()
			case "quit":
				cmd.Process.Signal(syscall.SIGTERM) //nolint:errcheck
			case "wait":
				cmd.Wait() //nolint:errcheck // the status, or the cancelled context
			case "waitpid":
				ws, err := s.WaitPID(pid)
				// A tracker that is closed may not have seen the exit, even if it came first.
				if err != nil && tracked && slices.Contains(before, "close") {
					break // it may say so
				}
				if ws.ExitStatus() != status {
					t.Errorf("WaitPID = %d, %v, want exit status %d", ws.ExitStatus(), err, status)
				}
			case "close":
				if err := s.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			case "prune":
				s.Prune()
			}
		})
		if step == "cancel" || step == "quit" {
			eventually(t, "the program to exit", func() bool { return !processRunning(pid) })
		}
	}

	stop := func(what string) {
		err := s.Stop(cmd, syscall.SIGTERM)
		// Stop is for programs that the session started. For another one it may say so.
		if err != nil && !attach {
			t.Errorf("%s: %v", what, err)
		}
		if err == nil && processRunning(pid) {
			t.Errorf("%s returned nil while the program is still running", what)
		}
	}
	inTime(t, "Stop", func() {
		second := make(chan struct{})
		go func() {
			defer close(second)
			stop("a second Stop at the same time")
		}()
		stop("Stop")
		<-second
		stop("another Stop")
	})
	if !slices.Contains(steps, "wait") { // the documentation asks for it, but once
		inTime(t, "cmd.Wait after Stop", func() { cmd.Wait() }) //nolint:errcheck
	}
}

// inTime fails the test if f does not return.
func inTime(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}
