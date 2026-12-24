// Package sharedclock lets parallel tests share one service, and one fake clock.
//
// Tests that move the clock of a service they share cannot normally run at the same
// time: one test's jump is a surprise to the others. Here a test does not set the clock.
// It asks for a time, and waits. The clock moves only when every test that has joined is
// waiting, and then only to the earliest time that was asked for. So each test sees the
// time it asked for, no test sees the clock move while it is working, and the clock never
// goes back, which would confuse a database.
//
//	func TestTrialExpires(t *testing.T) {
//		t.Parallel()
//		clock := shared.Join(t) // after t.Parallel
//		id := createTrial(t)
//		clock.Advance(14 * 24 * time.Hour)
//		requireExpired(t, id)
//	}
//
// A test holds the clock still from when Advance returns until it calls Advance again, so
// it can make its changes in between. Calling Advance both lets go of the clock and says
// when the test wants it next, in one step: if those were two, the clock could move past
// that time in the gap. For slow work that does not care about the time, call Leave, and
// Join again afterwards. The clock may be much later by then.
//
// The tests still share the service's data, so each should use its own users or accounts.
// A job in the service that acts on everyone's data does so at every time any test asks for.
//
// This package is experimental: any release may change or remove it. The rest of faketime
// does not depend on it.
package sharedclock

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	defaultSlack = time.Minute
	defaultStall = 30 * time.Second
)

// Clock is a fake clock shared by the tests that Join it.
type Clock struct {
	set   func(time.Time) error
	slack time.Duration
	stall time.Duration

	mu      sync.Mutex
	base    time.Time // the time last set, and
	setAt   time.Time // when that was; the clock runs on from there
	moves   int
	members map[*Test]struct{}
	err     error // from set; the services may disagree about the time after it
}

// Option changes how a Clock behaves.
type Option func(*Clock)

// WithSlack sets how far past the time it asked for a test may find the clock, so that
// tests that want nearly the same time can have it together. More slack means fewer moves
// and more tests at once. The default is one minute.
func WithSlack(d time.Duration) Option { return func(c *Clock) { c.slack = d } }

// WithStallWarning sets how long a test waits before it logs which tests it is waiting
// for. The default is 30 seconds.
func WithStallWarning(d time.Duration) Option { return func(c *Clock) { c.stall = d } }

// New returns a clock that starts at start. It calls set to move the clock of everything
// the tests share, such as the SetTime method of a faketime.Session, and once before New
// returns. The clock must run on by itself between calls, as a Session's does.
func New(start time.Time, set func(time.Time) error, opts ...Option) (*Clock, error) {
	c := &Clock{set: set, slack: defaultSlack, stall: defaultStall, members: map[*Test]struct{}{}}
	for _, o := range opts {
		o(c)
	}
	c.moveLocked(start)
	if c.err != nil {
		return nil, c.err
	}
	c.moves = 0
	return c, nil
}

// Moves returns how many times the clock has moved since New.
func (c *Clock) Moves() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.moves
}

// Join adds a test. Until it ends, the clock moves only while it waits in Advance or
// AdvanceTo.
//
// Call it after t.Parallel, and not from a test whose subtests use the clock: a test that
// has joined and is paused, or is waiting for its subtests, holds up all the others.
func (c *Clock) Join(tb testing.TB) *Test {
	tb.Helper()
	t := &Test{c: c, tb: tb}
	c.mu.Lock()
	err := c.err
	if err == nil {
		c.members[t] = struct{}{}
	}
	c.mu.Unlock()
	if err != nil {
		tb.Fatalf("sharedclock: %v", err)
	}
	tb.Cleanup(t.Leave)
	return t
}

func (c *Clock) nowLocked() time.Time { return c.base.Add(time.Since(c.setAt)) }

func (c *Clock) moveLocked(to time.Time) {
	to = to.Round(0) // the wall clock only
	if err := c.set(to); err != nil {
		c.err = fmt.Errorf("could not move the clock to %s: %w", to.Format(time.RFC3339), err)
		return
	}
	c.base, c.setAt = to, time.Now()
	c.moves++
}

// settleLocked lets tests go on if every one of them is waiting.
func (c *Clock) settleLocked() {
	var first time.Time
	for t := range c.members {
		if t.wake == nil {
			return
		}
		if first.IsZero() || t.want.Before(first) {
			first = t.want
		}
	}
	if len(c.members) == 0 {
		return
	}
	limit, to := first.Add(c.slack), first
	for t := range c.members {
		if !t.want.After(limit) && t.want.After(to) {
			to = t.want
		}
	}
	// The clock runs while tests work, so it can already be there.
	if now := c.nowLocked(); c.err == nil && to.After(now) {
		c.moveLocked(to)
	}
	now := c.nowLocked()
	for t := range c.members {
		if c.err != nil || !t.want.After(now) {
			close(t.wake)
			t.wake = nil
		}
	}
}

// Test is one test's part in a Clock. Use it from the test's own goroutine.
type Test struct {
	c  *Clock
	tb testing.TB

	want time.Time
	wake chan struct{} // not nil while the test waits; guarded by c.mu, as want is
}

// Now returns the time on the shared clock.
func (t *Test) Now() time.Time {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	return t.c.nowLocked()
}

// Advance waits until the clock has moved on by d.
func (t *Test) Advance(d time.Duration) {
	t.tb.Helper()
	if err := t.wait(func(now time.Time) time.Time { return now.Add(d) }); err != nil {
		t.tb.Fatalf("sharedclock: %v", err)
	}
}

// AdvanceTo waits until the clock has reached at. The clock cannot go back, so the test
// fails if other tests have already taken it further.
func (t *Test) AdvanceTo(at time.Time) {
	t.tb.Helper()
	if err := t.wait(func(time.Time) time.Time { return at }); err != nil {
		t.tb.Fatalf("sharedclock: %v", err)
	}
}

func (t *Test) wait(target func(now time.Time) time.Time) error {
	c := t.c
	c.mu.Lock()
	now := c.nowLocked()
	t.want = target(now)
	if c.err == nil && t.want.Before(now) {
		c.mu.Unlock()
		return fmt.Errorf("asked for %s, but the clock is already at %s and cannot go back", t.want.Format(time.RFC3339), now.Format(time.RFC3339))
	}
	wake := make(chan struct{})
	t.wake = wake
	c.settleLocked()
	c.mu.Unlock()

	timer := time.NewTimer(c.stall)
	defer timer.Stop()
	for waiting := true; waiting; {
		select {
		case <-wake:
			waiting = false
		case <-timer.C:
			if busy := c.busy(); len(busy) > 0 {
				t.tb.Logf("sharedclock: waited %s for %s, still running or paused", c.stall, strings.Join(busy, ", "))
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *Clock) busy() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var names []string
	for t := range c.members {
		if t.wake == nil {
			names = append(names, t.tb.Name())
		}
	}
	return names
}

// Leave stops the clock waiting for this test. It is called when the test ends, after the
// test's own cleanup. Call it earlier if what is left does not care about the time. To use
// the clock again, call Join again.
func (t *Test) Leave() {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	if _, ok := t.c.members[t]; !ok {
		return
	}
	delete(t.c.members, t)
	t.c.settleLocked()
}
