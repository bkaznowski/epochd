package sharedclock

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// maxWorkersEnv sets how many tests work at once, where go test's flags are hard to change.
const maxWorkersEnv = "EPOCHD_MAX_WORKERS"

// allAtOnce is the -parallel with which go test starts every parallel test at once.
const allAtOnce = 1 << 30

var (
	// Holds a value for each test at work, on any clock. Run makes it; without, there is no limit.
	turns chan struct{}
	// The tests that have a turn, as *Test, and how many turns there have been.
	atWork     sync.Map
	turnsTaken atomic.Int64
	// Why Parallel cannot be used, or empty if it can.
	noParallel = "call sharedclock.Run(m) in TestMain, instead of m.Run()"
	// What -parallel was when Run changed it, or 0 if it was not given. It stays changed, so
	// a second Run cannot ask the flag.
	givenParallel   int
	parallelChanged bool
)

// Run runs the tests of a package, so that they can use Parallel. Call it from TestMain in
// place of m.Run, before or after New makes a clock:
//
//	func TestMain(m *testing.M) {
//		os.Exit(sharedclock.Run(m))
//	}
//
// It lets go test start every parallel test at once, and has the clocks limit how many work
// at the same time. That is what -parallel says, or else the environment variable
// EPOCHD_MAX_WORKERS, or else one for each CPU. It panics if that variable is not a number
// of at least 1.
//
// Parallel tests in the same package that do not use a clock have no limit then. If there
// are many, keep them in another package.
func Run(m *testing.M) int { return run(m) }

func run(m interface{ Run() int }) int {
	if !flag.Parsed() {
		flag.Parse()
	}
	limit, chosen := runtime.GOMAXPROCS(0), false
	flag.Visit(func(f *flag.Flag) {
		if f.Name != "test.parallel" {
			return
		}
		n, _ := strconv.Atoi(f.Value.String()) // it has been parsed as a number
		if parallelChanged && n == allAtOnce {
			n = givenParallel
			if n == 0 {
				return
			}
		}
		limit, chosen = n, true
	})
	if limit < 1 {
		return m.Run() // which says what is wrong with it
	}
	if env := os.Getenv(maxWorkersEnv); env != "" && !chosen {
		n, err := strconv.Atoi(env)
		if err != nil || n < 1 {
			// Not a return value: TestMain may ignore it, and the run would pass without
			// tests. A panic also runs the cleanup that TestMain has deferred.
			panic(fmt.Sprintf("sharedclock: %s is %q, but must be a whole number of at least 1", maxWorkersEnv, env))
		}
		limit = n
	}
	turns = make(chan struct{}, limit)
	if flag.Lookup("test.fuzz").Value.String() != "" {
		// -parallel is also how many processes do the fuzzing.
		noParallel = "it does not work with -fuzz: add -run='^$' to leave out the tests"
		return m.Run()
	}
	noParallel = ""
	if err := flag.Set("test.parallel", strconv.Itoa(allAtOnce)); err != nil {
		panic(err) // it is a flag of the testing package, and takes a number
	}
	givenParallel, parallelChanged = 0, true
	if chosen {
		givenParallel = limit
	}
	return m.Run()
}

// Parallel calls t.Parallel and joins the clock, for a test that can start at any time. It
// needs Run. The clock does not move until every test that go test starts together with this
// one is waiting for it, so they all begin at the same time. It does keep running while they
// work, so those that queue for a worker see it that much later.
//
// Do not use it for a test whose subtests use the clock: it would hold up its own subtests.
// While tests wait in Parallel, one that is not parallel cannot move the clock, and neither can
// its subtests, even if they are parallel: go test starts the waiting tests only after it. So
// the test around a table of cases has to be parallel too:
//
//	func TestPlans(t *testing.T) {
//		t.Parallel() // not clock.Parallel, as the subtests use the clock
//		for _, plan := range plans {
//			t.Run(plan.name, func(t *testing.T) {
//				c := clock.Parallel(t)
//				...
//			})
//		}
//	}
func (c *Clock) Parallel(t *testing.T) *Test {
	t.Helper()
	if noParallel != "" {
		t.Fatalf("sharedclock: cannot use Parallel: %s", noParallel)
	}
	m := c.add(t, true) // before t.Parallel, so that the clock waits for this test
	t.Parallel()
	c.mu.Lock()
	m.paused = false
	c.mu.Unlock()
	m.takeTurn()
	return m
}

// takeTurn waits until few enough tests are at work. The clock does not move meanwhile, as
// this test is not waiting for it, but it runs on.
func (t *Test) takeTurn() {
	if turns == nil || t.working || t.takeFreeTurn() {
		return
	}
	timer := time.NewTimer(t.c.stall)
	defer timer.Stop()
	for before := turnsTaken.Load(); ; {
		select {
		case turns <- struct{}{}:
			t.startWork()
			return
		case <-timer.C:
			var workers []*Test
			atWork.Range(func(w, _ any) bool { workers = append(workers, w.(*Test)); return true })
			// A long queue is fine as long as it moves. Without a worker, one has just started.
			if now := turnsTaken.Load(); now != before || len(workers) == 0 {
				before = now
				timer.Reset(t.c.stall)
				continue
			}
			t.warn("a worker, while all of them are taken by " + t.describe(workers, ""))
		}
	}
}

// takeFreeTurn is takeTurn for a test that waits for the clock, if it does not have to queue.
func (t *Test) takeFreeTurn() bool {
	if turns == nil {
		return false
	}
	select {
	case turns <- struct{}{}:
		t.startWork()
		return true
	default:
		return false
	}
}

func (t *Test) startWork() {
	t.working = true
	atWork.Store(t, nil)
	turnsTaken.Add(1)
}

func (t *Test) endTurn() {
	if t.working {
		atWork.Delete(t)
		<-turns
		t.working = false
	}
}

// pausedBy says which test cannot start before t has ended, and what to do about it, if there
// is one. A paused test starts when the function of its parent returns, or for one without a
// parent, when the tests that are not parallel are done. Had that happened, it would have
// started long ago. So if t is somewhere in that parent, t is what it waits for.
func (c *Clock) pausedBy(t *Test) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for other := range c.members {
		if !other.paused {
			continue
		}
		name := other.tb.Name()
		paused, waiting := lineage(other.tb), lineage(t.tb)
		if paused == nil || waiting == nil {
			if strings.Count(name, "/") > 1 {
				continue // the names do not tell which test is its parent
			}
			paused, waiting = lineageByName(name), lineageByName(t.tb.Name())
		}
		switch i := indexOf(waiting, paused[1].id); {
		case i == 0:
			return name + " has not started, and will not until this test ends: do not move the clock in a test whose subtests use Parallel"
		case i == 1:
			return name + " has not started, and will not until this test ends: use Parallel in this test too, or do not move the clock in it"
		case i > 1:
			outer := waiting[i-1].name
			return fmt.Sprintf("%s has not started, and will not until %s ends: call t.Parallel at the start of %s, or do not move the clock in its subtests", name, outer, outer)
		}
	}
	return ""
}
