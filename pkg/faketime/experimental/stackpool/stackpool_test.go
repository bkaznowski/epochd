package stackpool

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stack struct {
	id    int
	inUse atomic.Bool
	dead  atomic.Bool
}

// counts makes stacks and keeps track of them.
type counts struct{ started, stopped atomic.Int32 }

func (c *counts) pool(size int) *Pool[*stack] {
	return &Pool[*stack]{
		Size:  size,
		Start: func() (*stack, error) { return &stack{id: int(c.started.Add(1))}, nil },
		Stop:  func(s *stack) error { s.dead.Store(true); c.stopped.Add(1); return nil },
	}
}

// fakeTB stands in for a test, so that one can fail or end when we like.
type fakeTB struct {
	testing.TB
	name    string
	mu      sync.Mutex
	log     string
	failed  bool
	cleanup []func()
}

func (f *fakeTB) Helper()          {}
func (f *fakeTB) Name() string     { return f.name }
func (f *fakeTB) Failed() bool     { return f.failed }
func (f *fakeTB) Cleanup(c func()) { f.cleanup = append(f.cleanup, c) }
func (f *fakeTB) Logf(s string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log += fmt.Sprintf(s, a...)
}
func (f *fakeTB) Fatalf(s string, a ...any) { f.failed = true; f.Logf(s, a...) }
func (f *fakeTB) text() string              { f.mu.Lock(); defer f.mu.Unlock(); return f.log }
func (f *fakeTB) end() {
	for _, c := range f.cleanup {
		c()
	}
}

func TestOneTestToACopy(t *testing.T) {
	var c counts
	p := c.pool(4)
	t.Run("all", func(t *testing.T) {
		for i := range 100 {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				s := p.Get(t)
				if s.dead.Load() || !s.inUse.CompareAndSwap(false, true) {
					t.Errorf("copy %d is stopped or with another test", s.id)
				}
				time.Sleep(time.Millisecond)
				s.inUse.Store(false)
			})
		}
	})
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if n := c.started.Load(); n > 4 || n != c.stopped.Load() {
		t.Fatalf("started %d copies and stopped %d, want at most 4 and all of them", n, c.stopped.Load())
	}
}

func TestStartsOnlyWhatIsNeeded(t *testing.T) {
	var c counts
	p := c.pool(4)
	for range 3 {
		f := &fakeTB{}
		p.Get(f)
		f.end()
	}
	if n := c.started.Load(); n != 1 {
		t.Fatalf("started %d copies for tests that ran one by one", n)
	}
}

func TestDoesNotReuseAfterAFailure(t *testing.T) {
	var c counts
	p := c.pool(1)
	f := &fakeTB{}
	first := p.Get(f)
	f.failed = true
	f.end()
	g := &fakeTB{}
	if second := p.Get(g); second == first || !first.dead.Load() {
		t.Fatal("a copy whose test failed was used again, or not stopped")
	}
}

func TestReset(t *testing.T) {
	var c counts
	p := c.pool(1)
	var resetErr error
	resets := 0
	p.Reset = func(*stack) error { resets++; return resetErr }
	f := &fakeTB{}
	first := p.Get(f)
	f.end()
	g := &fakeTB{}
	if p.Get(g) != first || resets != 1 {
		t.Fatalf("want the same copy after one reset, had %d", resets)
	}
	resetErr = errors.New("still busy")
	g.end()
	if p.Get(&fakeTB{}) == first || !strings.Contains(g.text(), "still busy") {
		t.Fatalf("a copy that could not be reset was used again, or nothing said why: %q", g.text())
	}
}

func TestStartFailureGivesUpTheSlot(t *testing.T) {
	var c counts
	p := c.pool(1)
	ok := p.Start
	p.Start = func() (*stack, error) { return nil, errors.New("port in use") }
	f := &fakeTB{}
	p.Get(f)
	if !strings.Contains(f.text(), "port in use") {
		t.Fatalf("the test was not told: %q", f.text())
	}
	f.end()
	p.Start = ok
	if p.Get(&fakeTB{}) == nil {
		t.Fatal("no copy")
	}
}

func TestCloseWhileInUse(t *testing.T) {
	var c counts
	p := c.pool(1)
	p.Stop = func(*stack) error { c.stopped.Add(1); return errors.New("would not stop") }
	f := &fakeTB{}
	p.Get(f)
	if err := p.Close(); err != nil || c.stopped.Load() != 0 {
		t.Fatalf("stopped a copy that is in use: %v", err)
	}
	f.end()
	if err := p.Close(); err == nil || c.stopped.Load() != 1 {
		t.Fatalf("stopped %d copies, err %v; want 1 and its error", c.stopped.Load(), err)
	}
	g := &fakeTB{}
	if p.Get(g); !strings.Contains(g.text(), "closed") {
		t.Fatalf("got a copy from a closed pool: %q", g.text())
	}
}

func TestStallNamesTheTest(t *testing.T) {
	var c counts
	p := c.pool(1)
	p.StallWarning = 20 * time.Millisecond
	holder, f := &fakeTB{name: "TestHolder"}, &fakeTB{}
	p.Get(holder)
	done := make(chan struct{})
	go func() { p.Get(f); close(done) }()
	for end := time.Now().Add(5 * time.Second); !strings.Contains(f.text(), "TestHolder"); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no warning: %q", f.text())
		}
	}
	holder.end()
	<-done
}

// go test does not show the log of a test that is still running at the timeout.
func TestStallIsShownWhenTheRunTimesOut(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestChildStuck$", "-test.timeout=5s")
	cmd.Env = append(os.Environ(), "STACKPOOL_CHILD=1")
	b, err := cmd.CombinedOutput()
	out := string(b)
	if err == nil || !strings.Contains(out, "test timed out") ||
		strings.Count(out, "waited 200ms for a copy; all 1 are with TestHolder") != 1 {
		t.Error(out)
	}
}

func TestChildStuck(t *testing.T) {
	if os.Getenv("STACKPOOL_CHILD") == "" {
		t.Skip("run by another test")
	}
	var c counts
	p := c.pool(1)
	p.StallWarning = 200 * time.Millisecond
	p.Get(&fakeTB{name: "TestHolder"})
	for i := range 3 {
		t.Run(fmt.Sprint(i), func(t *testing.T) { t.Parallel(); p.Get(t) })
	}
}
