// Package sharedclock runs tests in parallel on one faketime.Session: one copy of your
// services, and one fake clock.
//
// Tests that share a session cannot normally run at the same time, because one test's
// SetTime is a surprise to the others. Here a test asks for a time, and waits for its turn.
// The clock moves only when every test that has joined is waiting. So each test finds the
// clock at the time it asked for, and it stays there, ticking, until the test asks for
// another. Tests that want the same time have it together.
//
//	var clock *sharedclock.Clock
//
//	func TestMain(m *testing.M) {
//		clock, err = sharedclock.New(session)
//		...
//		sharedclock.Run(m) // instead of m.Run(); os.Exit would skip deferred cleanup
//	}
//
//	func TestTrialExpires(t *testing.T) {
//		c := clock.Parallel(t) // instead of t.Parallel()
//		id := createTrial(t)
//		c.Advance(14 * 24 * time.Hour)
//		requireExpired(t, id)
//	}
//
// The tests that Parallel starts together all begin at the same time, however many there are.
// Only a few of them work at once: one for each CPU, or as many as go test's -parallel or the
// environment variable EPOCHD_MAX_WORKERS says. A test that waits for the clock does not count.
//
// A test that needs a certain date calls SetTime with it first. The clock goes to the
// earliest time that is asked for, and goes on from there. It goes
// back only once no test is waiting for a later time. So it never passes a time that a test
// still wants: what a test has created does not expire early because of another test.
//
// The clock keeps running while tests work. If it runs more than the slack (see WithSlack)
// past a date before the test that asked for it could start, it goes back to that date. If all
// tests only use Advance, and none JoinAt or SetTime, it never goes back at all. Some programs,
// such as Kafka, can stop working if it does.
//
// A test holds the clock from when Advance or SetTime returns until it calls one of them
// again, so it can make its changes in between. The call both lets go of the clock and says
// when the test wants it next, in one step: if those were two, the clock could move past
// that time in the gap. For slow work that does not care about the time, call Leave, and
// Join again afterwards.
//
// Use only one clock in a test. Tests that join two can end up waiting for each other.
//
// The tests share the service's data too, so each should use its own users or accounts. A
// job in the service that acts on everyone's data does so at every time any test asks for.
//
// This package is experimental: any release may change or remove it. The rest of faketime
// does not depend on it.
package sharedclock

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	defaultSlack = time.Minute
	defaultStall = 30 * time.Second
)

// Session is what a Clock needs of a *faketime.Session.
type Session interface {
	EffectiveTime() time.Time
	SetTime(time.Time) error
}

// Clock shares a session's clock between the tests that join it.
type Clock struct {
	session Session
	slack   time.Duration
	stall   time.Duration

	mu      sync.Mutex
	base    time.Time // the time last set, and
	setAt   time.Time // when that was; the clock runs on from there
	moves   int
	members map[*Test]struct{}
	err     error               // from SetTime; the services may disagree about the time after it
	warned  map[string]struct{} // the stall warnings so far
}

// Option changes how a Clock behaves.
type Option func(*Clock)

// WithSlack sets how far past the date it asked for a test may find the clock, so that
// tests that want nearly the same time can have it together. With Run, that is for dates up
// to half the slack apart: the rest is for the time that a test queues for a worker. More
// slack means fewer moves and more tests at once. The default is one minute.
func WithSlack(d time.Duration) Option { return func(c *Clock) { c.slack = d } }

// WithStallWarning sets how long a test waits before it logs which tests it is waiting
// for. The default is 30 seconds.
func WithStallWarning(d time.Duration) Option { return func(c *Clock) { c.stall = d } }

// New shares the clock of session, which starts from the time it has now. From then on, move
// it only through the Clock. A frozen session starts to run.
func New(session Session, opts ...Option) (*Clock, error) {
	c := &Clock{session: session, slack: defaultSlack, stall: defaultStall, members: map[*Test]struct{}{}, warned: map[string]struct{}{}}
	for _, o := range opts {
		o(c)
	}
	c.moveLocked(session.EffectiveTime())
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

// Join adds a test that can start at any time: it goes on at the time the clock has now.
// Until it ends, the clock moves only while it waits in Advance or SetTime. Most tests can
// use Parallel instead. With Join, tests that go test starts later find a later time.
//
// Call it after t.Parallel, and not from a test whose subtests use the clock: a test that
// has joined and is paused, or is waiting for its subtests, holds up all the others.
func (c *Clock) Join(tb testing.TB) *Test {
	tb.Helper()
	t := c.add(tb, false)
	t.takeTurn()
	return t
}

func (c *Clock) add(tb testing.TB, paused bool) *Test {
	tb.Helper()
	t := &Test{c: c, tb: tb, paused: paused}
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

// JoinAt adds a test that starts at the given time, and waits until the clock is there. It
// is Join and SetTime in one, without holding up the others in between.
func (c *Clock) JoinAt(tb testing.TB, at time.Time) *Test {
	tb.Helper()
	t := c.add(tb, false)
	t.SetTime(at)
	return t
}

func (c *Clock) nowLocked() time.Time { return c.base.Add(time.Since(c.setAt)) }

func (c *Clock) moveLocked(to time.Time) {
	to = to.Round(0) // the wall clock only
	if err := c.session.SetTime(to); err != nil {
		c.err = fmt.Errorf("could not move the clock to %s: %w", to.Format(time.RFC3339), err)
		return
	}
	c.base, c.setAt = to, time.Now()
	c.moves++
}

// settleLocked lets tests go on if every one of them is waiting.
func (c *Clock) settleLocked() {
	for t := range c.members {
		if t.wake == nil {
			return
		}
	}
	if len(c.members) == 0 {
		return
	}
	first := c.firstLocked()
	if first == nil {
		// Only times that have passed are left: start again from the earliest.
		for t := range c.members {
			t.back = false
		}
		first = c.firstLocked()
	}
	// The clock runs while tests work, so it can already be there. If it has run too far,
	// it goes back for a test that asked for a date, but not for one that only advances.
	now := c.nowLocked()
	for t := range c.members {
		if !t.back && t.lateAt(now) && (!first.lateAt(now) || t.want.Before(first.want)) {
			first = t
		}
	}
	limit, to := first.want.Add(c.slack), first.want
	for t := range c.members {
		// A test with a date may have to queue for its turn. Leave it half of the slack for
		// that, or the clock would soon have to go back for it.
		if l := t.want.Add(c.slack / 2); turns != nil && !t.back && t.dated && l.Before(limit) {
			limit = l
		}
	}
	for t := range c.members {
		if !t.back && !t.want.After(limit) && t.want.After(to) {
			to = t.want
		}
	}
	if c.err == nil && (to.After(now) || first.lateAt(now)) {
		c.moveLocked(to)
		now = c.base // and not a little later, which could be too late for a test again
	}
	for t := range c.members {
		if c.err != nil || (!t.back && !t.want.After(now) && !t.lateAt(now)) {
			t.takeFreeTurn()
			close(t.wake)
			t.wake = nil
		}
	}
}

// lateAt reports whether now is too long after the date that the test asked for.
func (t *Test) lateAt(now time.Time) bool { return t.dated && now.Sub(t.want) > t.c.slack }

// firstLocked returns the test that wants the earliest time, of those the clock can reach
// without going back.
func (c *Clock) firstLocked() (first *Test) {
	for t := range c.members {
		if !t.back && (first == nil || t.want.Before(first.want)) {
			first = t
		}
	}
	return first
}

// Test is one test's part in a Clock. Use it from the test's own goroutine.
type Test struct {
	c  *Clock
	tb testing.TB

	// Guarded by c.mu.
	want  time.Time
	dated bool          // want is a date the test gave, not a step from where it was
	back  bool          // want had passed when the test asked: wait until the others are done
	wake  chan struct{} // not nil while the test waits
	// The test is in t.Parallel, waiting for the tests before it.
	paused bool

	// It has a turn. Only the test's own goroutine uses this, or settleLocked while it waits.
	working bool
}

// Now returns the time on the shared clock.
func (t *Test) Now() time.Time {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	return t.c.nowLocked()
}

// Advance waits until the clock is d further on for this test, as Session.Advance does for
// a test that has the session to itself.
func (t *Test) Advance(d time.Duration) {
	t.tb.Helper()
	if d < 0 {
		t.tb.Fatalf("sharedclock: cannot advance by %s; use SetTime to go back", d)
		return
	}
	if err := t.wait(func(now time.Time) time.Time { return now.Add(d) }, false); err != nil {
		t.tb.Fatalf("sharedclock: %v", err)
	}
}

// SetTime waits until the clock is at the given time, which can be earlier than now.
func (t *Test) SetTime(at time.Time) {
	t.tb.Helper()
	if err := t.wait(func(time.Time) time.Time { return at }, true); err != nil {
		t.tb.Fatalf("sharedclock: %v", err)
	}
}

func (t *Test) wait(target func(now time.Time) time.Time, dated bool) error {
	c := t.c
	t.endTurn()
	c.mu.Lock()
	if _, ok := c.members[t]; !ok {
		c.mu.Unlock()
		return errors.New("this test has left the clock: to use it again, call Join or JoinAt, and use what that returns")
	}
	now := c.nowLocked()
	t.want, t.dated = target(now), dated
	t.back = now.Sub(t.want) > c.slack
	c.mu.Unlock()
	for {
		if err := t.waitForClock(); err != nil {
			// The test fails, but it does not end before its subtests, which may need the
			// clock and a turn.
			t.Leave()
			return err
		}
		if turns == nil || t.working {
			return nil
		}
		t.takeTurn()
		// The clock ran on while this test queued for its turn.
		c.mu.Lock()
		late := t.lateAt(c.nowLocked())
		c.mu.Unlock()
		if !late {
			return nil
		}
		// Ask for the date again, and let the others have the turn. This comes to an end:
		// each time, the tests that settleLocked finds a free turn for do not queue.
		t.endTurn()
	}
}

// waitForClock waits until the clock is where the test wants it.
func (t *Test) waitForClock() error {
	c := t.c
	wake := make(chan struct{})
	c.mu.Lock()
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
			if why := c.pausedBy(t); why != "" && t.stopWaiting() {
				return errors.New(why)
			}
			if busy := c.busy(); len(busy) > 0 {
				t.warn(t.describe(busy, ", still running or paused"))
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// stopWaiting reports whether the test was still waiting. Then it holds the clock, until it
// leaves or asks for a time again.
func (t *Test) stopWaiting() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.wake != nil
	t.wake = nil
	return was
}

// busy returns the tests that the clock is waiting for.
func (c *Clock) busy() (tests []*Test) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for t := range c.members {
		if t.wake == nil {
			tests = append(tests, t)
		}
	}
	return tests
}

// describe names the tests that t waits for, and what they are doing. If t is a subtest of
// one, that is probably why. It is not certain, as something else may still call Leave.
func (t *Test) describe(others []*Test, doing string) string {
	slices.SortFunc(others, func(a, b *Test) int { return strings.Compare(a.tb.Name(), b.tb.Name()) })
	var names []string
	hint := ""
	for _, other := range others {
		names = append(names, other.tb.Name())
		if other.isAround(t) {
			hint = fmt.Sprintf("; %s should call Leave before its subtests use the clock", other.tb.Name())
		}
	}
	return strings.Join(names, ", ") + doing + hint
}

// warn logs what the test has been waiting for. It writes that to standard error too, because
// go test does not show the log of a test that is still waiting when the run times out. With
// -v it has shown it already. It does so once for all the tests that wait for the same.
func (t *Test) warn(what string) {
	c := t.c
	t.tb.Logf("sharedclock: waited %s for %s", c.stall, what)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.warned[what]; ok {
		return
	}
	c.warned[what] = struct{}{}
	if !testing.Verbose() {
		fmt.Fprintf(os.Stderr, "sharedclock: %s waited %s for %s\n", t.tb.Name(), c.stall, what)
	}
}

// Leave stops the clock waiting for this test, which no longer counts as one of those at
// work either. It is called when the test ends, after the
// test's own cleanup. Call it earlier if what is left does not care about the time. To use
// the clock again, call Join or JoinAt again.
func (t *Test) Leave() {
	t.endTurn()
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	if _, ok := t.c.members[t]; !ok {
		return
	}
	delete(t.c.members, t)
	t.c.settleLocked()
}
