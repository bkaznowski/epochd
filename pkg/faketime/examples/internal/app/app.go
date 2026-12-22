// Package app builds an example's program, runs it on a fake clock and waits for
// what it prints. It exists to keep the examples short.
package app

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/faketime"
)

// App is a running example program.
type App struct {
	// Clock controls the time the program sees.
	Clock *faketime.Handle

	lines chan string
}

// Start builds the program in the current directory and starts it with its clock
// set to at. The program is killed when the test ends.
func Start(t *testing.T, at time.Time, args ...string) *App {
	t.Helper()

	bin := filepath.Join(t.TempDir(), "app")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	cmd := exec.Command(bin, args...)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	clock, err := faketime.Start(cmd, at)
	if err != nil {
		t.Fatalf("faketime.Start: %v", err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill() //nolint:errcheck
		cmd.Wait()         //nolint:errcheck
	})

	a := &App{Clock: clock, lines: make(chan string, 1000)}
	go func() {
		defer close(a.lines)
		for s := bufio.NewScanner(stdout); s.Scan(); {
			a.lines <- s.Text()
		}
	}()
	return a
}

// Expect reads the program's output until it prints want, and fails the test if
// that does not happen within five seconds.
func (a *App) Expect(t *testing.T, want string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	last := ""
	for {
		select {
		case line, ok := <-a.lines:
			if !ok {
				t.Fatalf("program exited before printing %q (last line %q)", want, last)
			}
			if line == want {
				return
			}
			last = line
		case <-timeout:
			t.Fatalf("timed out waiting for %q (last line %q)", want, last)
		}
	}
}
