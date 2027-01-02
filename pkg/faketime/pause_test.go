//go:build linux && (amd64 || arm64)

package faketime

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/ptracetest"
)

const tickerThreads = 6

// TestPauseHelper is not a test: it is a program whose threads each keep adding a letter of
// their own to a file.
func TestPauseHelper(t *testing.T) {
	path := os.Getenv("PAUSE_HELPER")
	if path == "" {
		t.Skip("a helper of other tests")
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := range tickerThreads {
		go func() {
			runtime.LockOSThread()
			for {
				f.Write([]byte{byte('a' + i)}) //nolint:errcheck
				time.Sleep(time.Millisecond)
			}
		}()
	}
	select {}
}

type ticker struct {
	t    *testing.T
	path string
	cmd  *exec.Cmd
}

func newTicker(t *testing.T) *ticker {
	t.Helper()
	k := &ticker{t: t, path: filepath.Join(t.TempDir(), "ticks")}
	if err := os.WriteFile(k.path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	k.cmd = exec.Command(os.Args[0], "-test.run=^TestPauseHelper$")
	k.cmd.Env = append(os.Environ(), "PAUSE_HELPER="+k.path)
	t.Cleanup(func() {
		if k.cmd.Process != nil {
			k.cmd.Process.Kill() //nolint:errcheck
			k.cmd.Wait()         //nolint:errcheck // killed, or collected already
		}
	})
	return k
}

func (k *ticker) read() string {
	k.t.Helper()
	b, err := os.ReadFile(k.path)
	if err != nil {
		k.t.Fatal(err)
	}
	return string(b)
}

func (k *ticker) signal(sig syscall.Signal) {
	k.t.Helper()
	if err := syscall.Kill(k.cmd.Process.Pid, sig); err != nil {
		k.t.Fatal(err)
	}
}

// wantRunning waits until every thread has written something more.
func (k *ticker) wantRunning(when string) {
	k.t.Helper()
	from := len(k.read())
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		letters := map[rune]bool{}
		for _, r := range k.read()[from:] {
			letters[r] = true
		}
		if len(letters) == tickerThreads {
			return
		}
		if time.Now().After(deadline) {
			k.t.Fatalf("%s: %d of %d threads run", when, len(letters), tickerThreads)
		}
	}
}

// wantPaused fails unless the program stops writing soon, and stays that way for a while.
func (k *ticker) wantPaused(when string, still time.Duration) {
	k.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		before := k.read()
		time.Sleep(still)
		after := k.read()
		if before == after {
			return
		}
		if time.Now().After(deadline) {
			k.t.Fatalf("%s: the program does not stay paused", when)
		}
	}
}

func TestAFollowedProgramStaysPaused(t *testing.T) {
	target := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, mode := range []struct {
		name string
		opt  SessionOption
	}{{"every thread", WithTracking()}, {"main thread", WithMainThreadTracking()}} {
		for _, attach := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/attach=%v", mode.name, attach), func(t *testing.T) {
				s := NewSession(target, mode.opt)
				defer s.Close() //nolint:errcheck
				k := newTicker(t)
				if attach {
					if err := k.cmd.Start(); err != nil {
						t.Fatal(err)
					}
					k.wantRunning("before it is attached to")
					ptracetest.Check(t, s.Attach(k.cmd.Process.Pid))
				} else if err := s.Start(k.cmd); err != nil {
					t.Fatal(err)
				}
				k.wantRunning("at first")
				for range 3 {
					k.signal(syscall.SIGSTOP)
					k.wantPaused("after SIGSTOP", 150*time.Millisecond)
					if err := s.Advance(time.Hour); err != nil {
						t.Errorf("moving the clock of a paused program: %v", err)
					}
					k.wantPaused("after its clock moved", 50*time.Millisecond)
					k.signal(syscall.SIGCONT)
					k.wantRunning("after SIGCONT")
				}
				// However close together they come, the last one counts.
				for i := range 60 {
					k.signal(syscall.SIGSTOP)
					time.Sleep(time.Duration(i%6) * time.Millisecond)
					k.signal(syscall.SIGCONT)
					if i%3 == 0 {
						time.Sleep(time.Millisecond)
					}
				}
				k.wantRunning("after the last of many SIGCONTs")
				for i := range 60 {
					k.signal(syscall.SIGCONT)
					time.Sleep(time.Duration(i%6) * time.Millisecond)
					k.signal(syscall.SIGSTOP)
				}
				k.wantPaused("after the last of many SIGSTOPs", 150*time.Millisecond)
				k.signal(syscall.SIGCONT)
				k.wantRunning("at the end")
			})
		}
	}
}

func TestCloseLeavesAPausedProgramPaused(t *testing.T) {
	s := NewSession(time.Now().Add(time.Hour), WithTracking())
	k := newTicker(t)
	if err := s.Start(k.cmd); err != nil {
		t.Fatal(err)
	}
	k.wantRunning("at first")
	k.signal(syscall.SIGSTOP)
	k.wantPaused("after SIGSTOP", 100*time.Millisecond)
	began := time.Now()
	if err := s.Close(); err != nil {
		t.Error(err)
	}
	if took := time.Since(began); took > time.Second {
		t.Errorf("Close took %v", took)
	}
	k.wantPaused("after Close", 100*time.Millisecond)
	k.signal(syscall.SIGCONT)
	k.wantRunning("after SIGCONT")
}

func TestStopEndsAPausedProgram(t *testing.T) {
	for _, opts := range [][]SessionOption{nil, {WithTracking()}} {
		s := NewSession(time.Now(), opts...)
		k := newTicker(t)
		if err := s.Start(k.cmd); err != nil {
			t.Fatal(err)
		}
		k.wantRunning("at first")
		k.signal(syscall.SIGSTOP)
		k.wantPaused("after SIGSTOP", 50*time.Millisecond)
		began := time.Now()
		if err := s.Stop(k.cmd, syscall.SIGTERM); err != nil {
			t.Error(err)
		}
		if took := time.Since(began); took > 5*time.Second {
			t.Errorf("Stop took %v", took)
		}
		s.Close() //nolint:errcheck
	}
}

// Go's goroutine for a command with a context ends as the documentation of Stop says.
func TestWaitAfterStopEndsTheContextGoroutine(t *testing.T) {
	watchers := func() int {
		var b bytes.Buffer
		pprof.Lookup("goroutine").WriteTo(&b, 2) //nolint:errcheck
		return strings.Count(b.String(), "os/exec.(*Cmd).watchCtx(")
	}
	before := watchers()
	s := NewSession(time.Now(), WithTracking())
	defer s.Close() //nolint:errcheck
	for range 5 {
		cmd := exec.CommandContext(t.Context(), "sleep", "100")
		if err := s.Start(cmd); err != nil {
			t.Fatal(err)
		}
		if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
			t.Error(err)
		}
		cmd.Wait() //nolint:errcheck
	}
	for deadline := time.Now().Add(5 * time.Second); watchers() > before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines are left", watchers()-before)
		}
	}
}

func TestAttachLeavesAPausedProgramPaused(t *testing.T) {
	for _, opts := range [][]SessionOption{nil, {WithTracking()}, {WithMainThreadTracking()}} {
		s := NewSession(time.Now().Add(time.Hour), opts...)
		k := newTicker(t)
		if err := k.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		k.wantRunning("at first")
		k.signal(syscall.SIGSTOP)
		k.wantPaused("after SIGSTOP", 50*time.Millisecond)
		ptracetest.Check(t, s.Attach(k.cmd.Process.Pid))
		k.wantPaused("once attached to", 150*time.Millisecond)
		k.signal(syscall.SIGCONT)
		k.wantRunning("after SIGCONT")
		s.Close() //nolint:errcheck
	}
}

// The thread that epochd patches the program with is the main one, and was resumed after.
func TestAttachLeavesAPausedMainThreadPaused(t *testing.T) {
	for name, opts := range map[string][]SessionOption{
		"untracked": nil, "every thread": {WithTracking()}, "main thread": {WithMainThreadTracking()},
	} {
		t.Run(name, func(t *testing.T) {
			s := NewSession(time.Now().Add(time.Hour), opts...)
			defer s.Close() //nolint:errcheck // its error is not what this is about
			k := newTicker(t)
			k.cmd = exec.Command("sh", "-c", `while :; do printf x >> "$1"; done`, "sh", k.path)
			if err := k.cmd.Start(); err != nil {
				t.Fatal(err)
			}
			wantGrowing := func(when string) {
				t.Helper()
				from := len(k.read())
				for deadline := time.Now().Add(10 * time.Second); len(k.read()) == from; time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("%s: the program does not run", when)
					}
				}
			}
			wantGrowing("at first")
			k.signal(syscall.SIGSTOP)
			k.wantPaused("after SIGSTOP", 50*time.Millisecond)
			before := len(k.read())
			ptracetest.Check(t, s.Attach(k.cmd.Process.Pid))
			time.Sleep(150 * time.Millisecond)
			if after := len(k.read()); after != before {
				t.Fatalf("once attached to, the paused program wrote %d bytes", after-before)
			}
			k.signal(syscall.SIGCONT)
			wantGrowing("after SIGCONT")

			k.signal(syscall.SIGSTOP)
			k.wantPaused("after another SIGSTOP", 50*time.Millisecond)
			k.signal(syscall.SIGCONT)
			wantGrowing("after another SIGCONT")
		})
	}
}

// However close together SIGSTOP and SIGCONT come, the one sent last counts.
func TestTheLastOfManyPausesCounts(t *testing.T) {
	for name, opt := range map[string]SessionOption{"every thread": WithTracking(), "main thread": WithMainThreadTracking()} {
		t.Run(name, func(t *testing.T) {
			s := NewSession(time.Now().Add(time.Hour), opt)
			defer s.Close() //nolint:errcheck // its error is not what this is about
			k := newTicker(t)
			ptracetest.Check(t, s.Start(k.cmd))
			k.wantRunning("at first")
			pause := func() { time.Sleep(time.Duration(rand.Intn(400)) * time.Microsecond) }
			for range 30 {
				for range 1 + rand.Intn(12) {
					k.signal(syscall.SIGSTOP)
					pause()
					k.signal(syscall.SIGCONT)
					pause()
				}
				k.signal(syscall.SIGSTOP)
				k.wantPaused("after the last SIGSTOP", 50*time.Millisecond)
				k.signal(syscall.SIGCONT)
				k.wantRunning("after the last SIGCONT")
			}
		})
	}
}

// A new thread begins with a SIGSTOP that the tracker swallows. A SIGCONT can take that away,
// and the tracker then swallowed the next, which paused nothing.
func TestAPauseIsNotTakenForTheStartOfAThread(t *testing.T) {
	k := newTicker(t)
	ct, err := startTracked(k.cmd, clockAt(time.Now().Add(time.Hour), false), false)
	ptracetest.Check(t, err)
	defer ct.Close() //nolint:errcheck // its error is not what this is about
	k.wantRunning("at first")
	ct.mu.Lock()
	ct.pendingStop[ct.parentPID] = true
	for tid := range ct.threads {
		ct.pendingStop[tid] = true
	}
	ct.mu.Unlock()
	k.signal(syscall.SIGSTOP)
	k.wantPaused("after SIGSTOP", 50*time.Millisecond)
	k.signal(syscall.SIGCONT)
	k.wantRunning("after SIGCONT")
}
