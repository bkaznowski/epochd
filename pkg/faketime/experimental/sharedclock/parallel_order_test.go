package sharedclock

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Whether a paused test can start depends on how go test orders tests that are parallel, that
// are not, and that have subtests. These run the shapes that people write in a go test of
// their own, where the stall warning comes after 200ms.

func TestCertainDeadlocksFailWithAdvice(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		run  string
		want []string
	}{
		{"TestChildTable(Before)?", []string{
			"TestChildTableBefore has not started, and will not until TestChildTable ends: call t.Parallel at the start of TestChildTable",
			"--- FAIL: TestChildTable/x", "--- FAIL: TestChildTable/y", "--- PASS: TestChildTableBefore"}},
		{"TestChildParentMoves", []string{
			"TestChildParentMoves/sub has not started, and will not until this test ends: do not move the clock in a test whose subtests use Parallel",
			"--- PASS: TestChildParentMoves/sub"}},
		{"TestChildSlashInName", []string{
			"TestChildSlashInName/GET_/users has not started, and will not until this test ends: use Parallel in this test too",
			"--- PASS: TestChildSlashInName/GET_/users"}},
		{"TestChildWrapped", []string{
			"TestChildWrapped/parallel has not started, and will not until this test ends: use Parallel in this test too",
			"--- PASS: TestChildWrapped/parallel"}},
	} {
		t.Run(test.run, func(t *testing.T) {
			t.Parallel()
			out, ok := child(t, "New before Run", test.run)
			if ok || strings.Contains(out, "test timed out") {
				t.Errorf("want a failure before the timeout:\n%s", out)
			}
			for _, want := range test.want {
				if !strings.Contains(out, want) {
					t.Errorf("want %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestChildTableBefore(t *testing.T) {
	onlyInChild(t)
	childClock.Parallel(t).Advance(day)
}

func TestChildTable(t *testing.T) {
	onlyInChild(t)
	for _, name := range []string{"x", "y"} {
		t.Run(name, func(t *testing.T) { childClock.Parallel(t).Advance(day) })
	}
}

func TestChildParentMoves(t *testing.T) {
	onlyInChild(t)
	c := childClock.Join(t)
	t.Run("sub", func(t *testing.T) { childClock.Parallel(t).Advance(day) })
	c.Advance(day)
}

func TestChildSlashInName(t *testing.T) {
	onlyInChild(t)
	t.Run("GET /users", func(t *testing.T) { childClock.Parallel(t).Advance(day) })
	t.Run("sequential", func(t *testing.T) { childClock.Join(t).Advance(day) })
}

func TestChildWrapped(t *testing.T) {
	onlyInChild(t)
	t.Run("parallel", func(t *testing.T) { childClock.Parallel(t).Advance(day) })
	t.Run("sequential", func(t *testing.T) { childClock.Join(struct{ testing.TB }{t}).Advance(day) })
}

// The name of a test does not tell which tests it is in. Here "a/waits" is not in "a", so it
// does not hold up "a/late", which starts as soon as "a" returns.
func TestSlowGroupWithALookalikeIsFine(t *testing.T) {
	t.Parallel()
	for _, wrapped := range []string{"T", "Wrapped"} {
		out, ok := child(t, "New before Run", "TestChildLookalike"+wrapped)
		if !ok || !strings.Contains(out, "for TestChildLookalike"+wrapped+"/a/late, still running or paused") {
			t.Error(out)
		}
	}
}

func TestChildLookalikeT(t *testing.T) {
	lookalike(t, func(t *testing.T) testing.TB { return t })
}

func TestChildLookalikeWrapped(t *testing.T) {
	lookalike(t, func(t *testing.T) testing.TB { return struct{ testing.TB }{t} })
}

func lookalike(t *testing.T, tb func(*testing.T) testing.TB) {
	onlyInChild(t)
	t.Run("a", func(t *testing.T) {
		t.Parallel()
		t.Run("late", func(t *testing.T) { childClock.Parallel(t).Advance(day) })
		for warnings(childClock) == 0 { // "a/waits" has waited for longer than the stall time
			time.Sleep(time.Millisecond)
		}
	})
	t.Run("a/waits", func(t *testing.T) {
		t.Parallel()
		for !anyPaused(childClock) {
			time.Sleep(time.Millisecond)
		}
		childClock.Join(tb(t)).Advance(day)
	})
}

func anyPaused(c *Clock) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for t := range c.members {
		if t.paused {
			return true
		}
	}
	return false
}

func warnings(c *Clock) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.warned)
}

// A test around the waiting one may still call Leave, so it gets a hint and no failure.
func TestStallTellsAParentToLeave(t *testing.T) {
	t.Parallel()
	const hint = "; TestChildParentLeavesLate should call Leave before its subtests use the clock"
	for workers, want := range map[string]string{
		"1": "waited 200ms for a worker, while all of them are taken by TestChildParentLeavesLate" + hint,
		"4": "waited 200ms for TestChildParentLeavesLate, still running or paused" + hint,
	} {
		out, ok := child(t, "New before Run", "TestChildParentLeavesLate", "-test.parallel="+workers)
		if !ok || !strings.Contains(out, want) {
			t.Errorf("want success and %q:\n%s", want, out)
		}
	}
}

func TestChildParentLeavesLate(t *testing.T) {
	onlyInChild(t)
	c := childClock.Parallel(t)
	left := make(chan struct{})
	go func() {
		defer close(left)
		for warnings(childClock) == 0 {
			time.Sleep(time.Millisecond)
		}
		c.Leave()
	}()
	t.Run("sub", func(t *testing.T) { childClock.Join(t).Advance(day) })
	<-left
}

// With every worker taken by a stuck test, no test gets as far as waiting for the clock.
func TestStuckWorkersAreNamed(t *testing.T) {
	t.Parallel()
	out, ok := child(t, "New before Run", "TestChildStuckWorker", "-test.v=false", "-test.timeout=5s", "-test.parallel=1")
	if ok || !strings.Contains(out, "test timed out") ||
		strings.Count(out, "waited 200ms for a worker, while all of them are taken by TestChildStuckWorker/holder\n") != 1 {
		t.Error(out)
	}
}

func TestChildStuckWorker(t *testing.T) {
	onlyInChild(t)
	held := make(chan struct{})
	t.Run("holder", func(t *testing.T) { childClock.Parallel(t); close(held); select {} })
	for i := range 3 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			<-held
			childClock.Join(t).Advance(day)
		})
	}
}

// A queue that moves is not a stall, however long a test is in it.
func TestLongQueueIsNotAStall(t *testing.T) {
	limitWork(t, 1)
	c, _ := newClock(t, WithStallWarning(100*time.Millisecond))
	first := c.Join(t)
	f := &fakeTB{}
	queued := c.add(f, false)
	done := make(chan struct{})
	go func() { queued.takeTurn(); queued.Leave(); close(done) }()
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		turnsTaken.Add(1) // stands for the tests that were ahead of it in the queue
	}
	if f.text() != "" {
		t.Errorf("warned about a queue that moves: %s", f.text())
	}
	for end := time.Now().Add(10 * time.Second); f.text() == ""; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no warning about a queue that has stopped")
		}
	}
	first.Leave()
	<-done
}

func TestLineageTellsTestsWithTheSameNameApart(t *testing.T) {
	own := lineage(t)
	if len(own) != 2 || own[0].name != t.Name() {
		t.Fatalf("got %v: has the testing package changed?", own)
	}
	t.Run("a", func(t *testing.T) {
		t.Run("b", func(t *testing.T) {
			if l := lineage(t); len(l) != 4 || l[2] != own[0] || l[3] != own[1] {
				t.Errorf("got %v in %v", l, own)
			}
		})
	})
	t.Run("a/c", func(t *testing.T) {
		if l := lineage(t); len(l) != 3 || l[1] != own[0] {
			t.Errorf("got %v in %v", l, own)
		}
	})
}
