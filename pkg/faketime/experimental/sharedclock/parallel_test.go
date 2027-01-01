package sharedclock

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Some tests here need a go test of their own: they run this program again, with only the
// tests called TestChild….
const childEnv = "SHAREDCLOCK_CHILD"

var childClock *Clock

func TestMain(m *testing.M) {
	switch os.Getenv(childEnv) {
	case "":
		os.Exit(m.Run())
	case "without Run":
		makeChildClock()
		os.Exit(m.Run())
	case "result ignored":
		defer fmt.Println("cleaned up")
		Run(m)
		return
	case "Run twice":
		makeChildClock()
		if code := Run(m); code != 0 {
			os.Exit(code)
		}
		makeChildClock() // which starts from the first date again
	case "New before Run": // the clock must still find the limit that Run sets
		makeChildClock()
	}
	os.Exit(Run(m))
}

func makeChildClock() {
	var err error
	if childClock, err = New(&recorder{}, WithStallWarning(200*time.Millisecond)); err != nil {
		panic(err)
	}
}

func child(t *testing.T, mode, test string, args ...string) (out string, ok bool) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.v", "-test.timeout=20s", "-test.run=^" + test + "$"}, args...)...)
	cmd.Env = append(os.Environ(), childEnv+"="+mode)
	b, err := cmd.CombinedOutput()
	return string(b), err == nil
}

func onlyInChild(t *testing.T) {
	if os.Getenv(childEnv) == "" {
		t.Skip("run by another test")
	}
	if childClock == nil {
		makeChildClock()
	}
}

func TestParallelStartsTogetherAndLimitsWork(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"New before Run", "New in a test"} {
		out, ok := child(t, mode, "TestChildMany", "-test.parallel=3")
		if !ok || !strings.Contains(out, "most at work: 3, moves: 20\n") {
			t.Errorf("%s:\n%s", mode, out)
		}
	}
}

func TestMaxWorkersFromEnvironment(t *testing.T) {
	for _, test := range []struct{ env, flag, want string }{
		{env: "2", want: "most at work: 2,"},
		{env: "2", flag: "-test.parallel=5", want: "most at work: 5,"}, // the flag wins
		{env: "0", want: `EPOCHD_MAX_WORKERS is "0"`},
		{env: "many", want: `EPOCHD_MAX_WORKERS is "many"`},
	} {
		t.Run(test.env+test.flag, func(t *testing.T) {
			t.Setenv(maxWorkersEnv, test.env)
			var args []string
			if test.flag != "" {
				args = append(args, test.flag)
			}
			out, ok := child(t, "New before Run", "TestChildMany", args...)
			if wantOK := strings.HasPrefix(test.want, "most"); ok != wantOK || !strings.Contains(out, test.want) {
				t.Errorf("want %s:\n%s", test.want, out)
			}
		})
	}
}

func TestSecondRunKeepsTheLimit(t *testing.T) {
	for _, test := range []struct{ env, flag, want string }{
		{"2", "", "most at work: 2,"},
		{"2", "-test.parallel=3", "most at work: 3,"},
	} {
		t.Setenv(maxWorkersEnv, test.env)
		var args []string
		if test.flag != "" {
			args = append(args, test.flag)
		}
		out, ok := child(t, "Run twice", "TestChildMany", args...)
		if !ok || strings.Count(out, test.want) != 2 {
			t.Errorf("want %q twice:\n%s", test.want, out)
		}
	}
}

// Go ends with success if TestMain returns before any test has run.
func TestBadMaxWorkersFailsWhateverTestMainDoes(t *testing.T) {
	t.Setenv(maxWorkersEnv, "0")
	out, ok := child(t, "result ignored", "TestChildMany")
	if ok || !strings.Contains(out, "cleaned up") || !strings.Contains(out, `EPOCHD_MAX_WORKERS is "0"`) {
		t.Errorf("succeeded: %t\n%s", ok, out)
	}
}

// go test does not show the log of a test that is still running at the timeout.
func TestStallIsShownWhenTheRunTimesOut(t *testing.T) {
	t.Parallel()
	out, ok := child(t, "New before Run", "TestChildStuck", "-test.v=false", "-test.timeout=5s",
		"-test.parallel=4") // with one worker, the tests would wait for that: see TestStuckWorkersAreNamed
	if ok || !strings.Contains(out, "test timed out") ||
		strings.Count(out, "waited 200ms for TestChildStuck/holder, still running") != 1 {
		t.Error(out)
	}
}

func TestChildStuck(t *testing.T) {
	onlyInChild(t)
	t.Run("holder", func(t *testing.T) { childClock.Parallel(t); select {} })
	for i := range 3 {
		t.Run(fmt.Sprint(i), func(t *testing.T) { childClock.Parallel(t).Advance(day) })
	}
}

func TestChildMany(t *testing.T) {
	onlyInChild(t)
	var atWork, most atomic.Int32
	work := func() {
		n := atWork.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(time.Millisecond)
		atWork.Add(-1)
	}
	t.Run("group", func(t *testing.T) {
		for i := range 60 {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				c := childClock.Parallel(t)
				if late := c.Now().Sub(start); late > time.Minute {
					t.Errorf("started %s late", late)
				}
				for range 20 {
					work()
					c.Advance(day)
				}
				if i%2 == 0 { // the end of a test and Leave must both give up its turn, once
					c.Leave()
					c.Leave()
					childClock.Join(t)
				}
				work()
			})
		}
	})
	fmt.Printf("most at work: %d, moves: %d\n", most.Load(), childClock.Moves())
}

func TestParallelNeedsRun(t *testing.T) {
	t.Parallel()
	out, ok := child(t, "without Run", "TestChildParallel")
	if ok || !strings.Contains(out, "sharedclock.Run(m) in TestMain") {
		t.Error(out)
	}
	out, ok = child(t, "", "TestChildParallel")
	if !ok || !strings.Contains(out, "SKIP") {
		t.Error(out)
	}
}

func TestChildParallel(t *testing.T) {
	onlyInChild(t)
	childClock.Parallel(t).Advance(day)
}

// A test that is not parallel would wait for ever for those that wait for it to end.
func TestSequentialTestFailsInsteadOfHanging(t *testing.T) {
	t.Parallel()
	out, ok := child(t, "New before Run", "TestChildSequential")
	if ok || !strings.Contains(out, "TestChildSequential/parallel has not started") ||
		!strings.Contains(out, "--- PASS: TestChildSequential/parallel") {
		t.Error(out)
	}
}

func TestChildSequential(t *testing.T) {
	onlyInChild(t)
	t.Run("parallel", func(t *testing.T) { childClock.Parallel(t).Advance(day) })
	t.Run("sequential", func(t *testing.T) { childClock.Join(t).Advance(day) })
}

// Tests of another group may well wait a while for tests that have not started.
func TestWaitingForAnotherGroupIsFine(t *testing.T) {
	t.Parallel()
	out, ok := child(t, "New before Run", "TestChildGroup[AB]")
	if !ok || !strings.Contains(out, "waited 200ms for TestChildGroupA/slow") {
		t.Error(out)
	}
}

func TestChildGroupA(t *testing.T) {
	onlyInChild(t)
	t.Parallel()
	t.Run("slow", func(t *testing.T) { childClock.Parallel(t).Advance(day) })
	time.Sleep(time.Second) // "slow" starts after this
}

func TestChildGroupB(t *testing.T) {
	onlyInChild(t)
	t.Parallel()
	time.Sleep(200 * time.Millisecond)
	childClock.Join(t).Advance(day)
}
