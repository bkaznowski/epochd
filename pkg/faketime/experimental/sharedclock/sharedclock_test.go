package sharedclock

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"
)

const day = 24 * time.Hour

var start = time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)

type recorder struct {
	mu  sync.Mutex
	set []time.Time
}

func (r *recorder) SetTime(t time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.set = append(r.set, t)
	return nil
}

func newClock(t *testing.T, opts ...Option) (*Clock, *recorder) {
	t.Helper()
	r := &recorder{}
	c, err := New(start, r.SetTime, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c, r
}

func near(got, want time.Time) bool { return !got.Before(want) && got.Sub(want) < 2*time.Second }

func waiting(c *Clock) (n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for t := range c.members {
		if t.wake != nil {
			n++
		}
	}
	return n
}

func untilWaiting(t *testing.T, c *Clock, n int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); waiting(c) != n; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d tests are waiting, want %d", waiting(c), n)
		}
	}
}

func TestEarliestFirstAndOnlyWhenAllWait(t *testing.T) {
	c, _ := newClock(t)
	a, b := c.Join(t), c.Join(t)
	got := make(chan time.Time, 1)
	go func() { a.Advance(30 * day); got <- a.Now() }()
	untilWaiting(t, c, 1)
	if now := b.Now(); !near(now, start) {
		t.Fatalf("the clock moved to %s while a test was working", now)
	}
	b.Advance(day) // the earlier one goes first
	if now := b.Now(); !near(now, start.Add(day)) {
		t.Fatalf("got %s, want a day later", now)
	}
	select {
	case at := <-got:
		t.Fatalf("the later test went on at %s, before the earlier one was done", at)
	default:
	}
	b.Leave()
	if at := <-got; !near(at, start.Add(30*day)) {
		t.Fatalf("got %s, want 30 days later", at)
	}
}

func TestLeaveAndJoinAgain(t *testing.T) {
	c, _ := newClock(t)
	a, b := c.Join(t), c.Join(t)
	a.Leave() // does not hold up b, however far it goes
	b.Advance(30 * day)
	a = c.Join(t)
	if now := a.Now(); !near(now, start.Add(30*day)) {
		t.Fatalf("joined again at %s, want 30 days later", now)
	}
	done := make(chan struct{})
	go func() { b.Advance(day); close(done) }()
	untilWaiting(t, c, 1)
	if now := a.Now(); !near(now, start.Add(30*day)) {
		t.Fatalf("the clock moved to %s while a test that joined again was working", now)
	}
	a.Leave()
	<-done
}

func TestNearlyTheSameTimeIsOneMove(t *testing.T) {
	c, _ := newClock(t, WithSlack(time.Minute))
	a, b, d := c.Join(t), c.Join(t), c.Join(t)
	var wg sync.WaitGroup
	for _, x := range []struct {
		m *Test
		d time.Duration
	}{{a, day}, {b, day + 30*time.Second}, {d, day + 2*time.Minute}} {
		wg.Go(func() { x.m.Advance(x.d); x.m.Leave() })
	}
	wg.Wait()
	if c.Moves() != 2 {
		t.Fatalf("%d moves, want 2: one shared, and one for the test beyond the slack", c.Moves())
	}
}

// fakeTB stands in for a test that is expected to fail.
type fakeTB struct {
	testing.TB
	mu  sync.Mutex
	log string
}

func (f *fakeTB) Helper()        {}
func (f *fakeTB) Name() string   { return "TestFake" }
func (f *fakeTB) Cleanup(func()) {}
func (f *fakeTB) Logf(s string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log += fmt.Sprintf(s, a...)
}
func (f *fakeTB) Fatalf(s string, a ...any) { f.Logf(s, a...) }
func (f *fakeTB) text() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.log
}

func TestCannotGoBack(t *testing.T) {
	c, r := newClock(t)
	f := &fakeTB{}
	m := c.Join(f)
	m.Advance(10 * day)
	m.AdvanceTo(start.Add(day))
	if !strings.Contains(f.text(), "cannot go back") {
		t.Fatalf("no failure for a time that has passed: %q", f.text())
	}
	if len(r.set) != 2 {
		t.Fatalf("clock set to %v", r.set)
	}
}

func TestFailedMoveFailsEveryone(t *testing.T) {
	calls := 0
	c, err := New(start, func(time.Time) error {
		if calls++; calls > 1 {
			return errors.New("no such process")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fs := []*fakeTB{{}, {}}
	a, b := c.Join(fs[0]), c.Join(fs[1])
	var wg sync.WaitGroup
	wg.Go(func() { a.Advance(day) })
	wg.Go(func() { b.Advance(30 * day) })
	wg.Wait()
	late := &fakeTB{}
	c.Join(late)
	for _, f := range append(fs, late) {
		if !strings.Contains(f.text(), "no such process") {
			t.Errorf("a test was not told: %q", f.text())
		}
	}
}

func TestStallNamesTheTest(t *testing.T) {
	c, _ := newClock(t, WithStallWarning(20*time.Millisecond))
	busy, f := c.Join(&fakeTB{}), &fakeTB{}
	m := c.Join(f)
	done := make(chan struct{})
	go func() { m.Advance(day); close(done) }()
	for end := time.Now().Add(5 * time.Second); !strings.Contains(f.text(), "TestFake"); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no warning: %q", f.text())
		}
	}
	busy.Leave()
	<-done
}

// Many tests that come, go and ask for all sorts of times: each must get its own.
func TestManyTests(t *testing.T) {
	c, r := newClock(t)
	var working sync.RWMutex // held for reading while a test works
	inner := c.set
	c.set = func(at time.Time) error {
		if !working.TryLock() {
			t.Error("the clock moved while a test was working")
			return inner(at)
		}
		defer working.Unlock()
		return inner(at)
	}
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for i := range 300 {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			rnd := rand.New(rand.NewSource(int64(i)))
			m := c.Join(t)
			for range 1 + rnd.Intn(4) {
				d := time.Duration(rnd.Intn(40*24)) * time.Hour
				want := m.Now().Add(d)
				m.Advance(d)
				working.RLock()
				if got := m.Now(); got.Before(want) || got.Sub(want) > time.Minute+2*time.Second {
					t.Errorf("asked for %s, got %s", want, got)
				}
				time.Sleep(time.Duration(rnd.Intn(500)) * time.Microsecond)
				working.RUnlock()
			}
			m.Leave()
		})
	}
	wg.Wait()
	for i := 1; i < len(r.set); i++ {
		if r.set[i].Before(r.set[i-1]) {
			t.Fatalf("the clock went back from %s to %s", r.set[i-1], r.set[i])
		}
	}
	t.Logf("%d moves", c.Moves())
}
