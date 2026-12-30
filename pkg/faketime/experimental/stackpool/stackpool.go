// Package stackpool gives each parallel test its own copy of a service and what it needs,
// such as a database, so that each test can move the clock as it likes.
//
//	var stacks = &stackpool.Pool[*stack]{Size: 4, Start: startStack, Stop: (*stack).stop}
//
//	func TestMain(m *testing.M) {
//		code := m.Run()
//		if err := stacks.Close(); err != nil {
//			log.Print(err)
//		}
//		os.Exit(code)
//	}
//
//	func TestTrialExpires(t *testing.T) {
//		t.Parallel()
//		s := stacks.Get(t) // after t.Parallel; goes back when the test ends
//		id := s.createTrial(t)
//		s.session.Advance(14 * 24 * time.Hour)
//		s.requireExpired(t, id)
//	}
//
// Copies are started when they are first needed and used again by later tests. A later
// test finds the clock and the data as the last one left them, unless Reset is set.
//
// If a copy is too heavy to run several of, see package sharedclock.
//
// This package is experimental: any release may change or remove it. The rest of faketime
// does not depend on it.
package stackpool

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Pool lends copies of T to tests, one test to a copy. Set the fields before the first Get.
type Pool[T any] struct {
	// Size is the most copies to run at once. Zero means GOMAXPROCS, which is also how
	// many tests go test runs at once by default.
	Size int

	// Start makes a copy. Several may start at the same time, so each needs its own
	// ports and directories.
	Start func() (T, error)

	// Stop ends a copy. It may be nil.
	Stop func(T) error

	// Reset, if set, prepares a copy for the next test. If it fails, the copy is stopped
	// and another started when one is needed. Setting a clock back is safe only if the
	// data is cleared too: a database that sees time go backwards can misbehave.
	Reset func(T) error

	// StallWarning is how long a test waits before it logs which tests have the copies.
	// Zero means 30 seconds.
	StallWarning time.Duration

	once  sync.Once
	slots chan struct{}

	mu      sync.Mutex
	idle    []T
	users   []string // the tests that have a copy
	closed  bool
	errs    []error // from Stop
	stalled string  // the last stall warning written to standard error
}

func (p *Pool[T]) init() {
	if p.Size <= 0 {
		p.Size = runtime.GOMAXPROCS(0)
	}
	if p.StallWarning <= 0 {
		p.StallWarning = 30 * time.Second
	}
	p.slots = make(chan struct{}, p.Size)
}

// Get returns a copy that no other test is using, waiting for one if it has to. It goes
// back to the pool when tb ends. A copy whose test failed is stopped and not used again.
//
// Call it after t.Parallel: a paused test would keep its copy from the others. For the
// same reason, a test should not get a second copy.
func (p *Pool[T]) Get(tb testing.TB) T {
	tb.Helper()
	p.once.Do(p.init)
	p.acquire(tb)

	var stack T
	var err error
	p.mu.Lock()
	closed, reuse := p.closed, len(p.idle) > 0
	if !closed && reuse {
		stack = p.idle[len(p.idle)-1]
		p.idle = p.idle[:len(p.idle)-1]
	}
	if !closed {
		p.users = append(p.users, tb.Name())
	}
	p.mu.Unlock()
	switch {
	case closed:
		<-p.slots
		tb.Fatalf("stackpool: the pool is closed")
		return stack
	case !reuse:
		if stack, err = p.Start(); err != nil {
			p.release(tb.Name())
			tb.Fatalf("stackpool: could not start a copy: %v", err)
			return stack
		}
	}
	tb.Cleanup(func() { p.put(tb, stack) })
	return stack
}

func (p *Pool[T]) acquire(tb testing.TB) {
	timer := time.NewTimer(p.StallWarning)
	defer timer.Stop()
	for {
		select {
		case p.slots <- struct{}{}:
			return
		case <-timer.C:
			p.mu.Lock()
			users := strings.Join(p.users, ", ")
			// go test does not show the log of a test that is still waiting when the run
			// times out, except with -v. So say it on standard error too, but only once
			// for all the tests that wait for the same ones.
			show := !testing.Verbose() && users != p.stalled
			if show {
				p.stalled = users
			}
			p.mu.Unlock()
			tb.Logf("stackpool: waited %s for a copy; all %d are with %s", p.StallWarning, p.Size, users)
			if show {
				fmt.Fprintf(os.Stderr, "stackpool: %s waited %s for a copy; all %d are with %s\n", tb.Name(), p.StallWarning, p.Size, users)
			}
		}
	}
}

func (p *Pool[T]) put(tb testing.TB, stack T) {
	keep := !tb.Failed()
	if keep && p.Reset != nil {
		if err := p.Reset(stack); err != nil {
			tb.Logf("stackpool: not using this copy again, as it could not be reset: %v", err)
			keep = false
		}
	}
	p.mu.Lock()
	if keep = keep && !p.closed; keep {
		p.idle = append(p.idle, stack)
	}
	p.mu.Unlock()
	if !keep {
		p.stop(stack)
	}
	p.release(tb.Name())
}

func (p *Pool[T]) release(name string) {
	p.mu.Lock()
	if i := slices.Index(p.users, name); i >= 0 {
		p.users = slices.Delete(p.users, i, i+1)
	}
	p.mu.Unlock()
	<-p.slots
}

func (p *Pool[T]) stop(stack T) {
	if p.Stop == nil {
		return
	}
	if err := p.Stop(stack); err != nil {
		p.mu.Lock()
		p.errs = append(p.errs, err)
		p.mu.Unlock()
	}
}

// Close stops every copy, and returns what Stop returned over the life of the pool. Call it
// from TestMain after m.Run. A copy that a test still has is stopped when that test ends.
func (p *Pool[T]) Close() error {
	p.mu.Lock()
	idle := p.idle
	p.idle, p.closed = nil, true
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range idle {
		wg.Go(func() { p.stop(s) })
	}
	wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := errors.Join(p.errs...); err != nil {
		return fmt.Errorf("stackpool: stopping copies: %w", err)
	}
	return nil
}
