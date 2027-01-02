//go:build linux && (amd64 || arm64)

package faketime

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"
)

const forkerEnv = "EPOCHD_FAKETIME_FORKER"

const forkerShellEnv = "EPOCHD_FAKETIME_FORKER_SHELL"

const forkerChildren = 8

// TestFaketimeForkerHelper is the parent process for the stray-child test. It
// forks long-lived clock-printing children, each from a thread of its own: the
// goroutine is locked to its OS thread, and so many are blocked at once that
// nearly all of those threads are created after the tracer attached, which means
// the tracer has no PTRACE_EVENT_FORK for them.
func TestFaketimeForkerHelper(t *testing.T) {
	if os.Getenv(forkerEnv) != "1" {
		t.Skip()
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exitWithParent()
	time.Sleep(300 * time.Millisecond) // past the tracker's attach

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < forkerChildren; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread() // the fork below happens on this thread
			<-start
			cmd := exec.Command(exe, "-test.run=TestFaketimeHelper", "-test.v")
			if os.Getenv(forkerShellEnv) == "1" { // the clock is read by a child of the child
				cmd = exec.Command("sh", "-c", `"$0" -test.run=TestFaketimeHelper -test.v & wait`, exe)
			}
			cmd.Env = append(os.Environ(), helperEnv+"=1", forkerEnv+"=0")
			cmd.Stdout = os.Stdout
			cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL} // the shell does not notice that this has gone
			if err := cmd.Start(); err != nil {
				fmt.Println("forker: start:", err)
				return
			}
			cmd.Wait() //nolint:errcheck
		}()
	}
	time.Sleep(300 * time.Millisecond) // let every goroutine take its own thread
	close(start)
	wg.Wait()
}

// A child forked from a thread the tracer is not attached to gets no
// PTRACE_EVENT_FORK, so it would keep the clock it was born with: a SetTime on
// the tracker would reach its siblings and miss it.
func TestTrackerFollowsChildrenForkedFromUnattachedThreads(t *testing.T) {
	testTrackerFollowsForks(t, true)
}

// With every thread followed, the same program leaves nothing for the sweep to find.
func TestTrackerFollowsChildrenForkedFromAnyThread(t *testing.T) {
	testTrackerFollowsForks(t, false)
}

func testTrackerFollowsForks(t *testing.T, mainThreadOnly bool) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()

	const (
		firstOffset  = 24 * time.Hour
		secondOffset = 48 * time.Hour
		tolerance    = 10 * time.Second
	)
	cmd := exec.Command(exe, "-test.run=TestFaketimeForkerHelper", "-test.v")
	cmd.Env = append(os.Environ(), forkerEnv+"=1")
	cmd.Stdout = pw
	killGroup(t, cmd)
	ct, err := startTracked(cmd, clockAt(time.Now().Add(firstOffset), false), mainThreadOnly)
	pw.Close()
	if err != nil {
		t.Fatalf("startTracked: %v", err)
	}
	t.Cleanup(func() {
		for _, pid := range ct.trackedPIDs() { // the parent and every child, strays included
			syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck
		}
		ct.Close() //nolint:errcheck
	})

	// Wait for every child to be known, however it was found.
	deadline := time.Now().Add(15 * time.Second)
	for len(ct.Children()) < forkerChildren {
		if time.Now().After(deadline) {
			t.Fatalf("only %d/%d children were ever tracked", len(ct.Children()), forkerChildren)
		}
		time.Sleep(20 * time.Millisecond)
	}
	ct.mu.Lock()
	strays := len(ct.strays)
	ct.mu.Unlock()
	t.Logf("%d of %d children were found by the sweep (the rest by fork events)", strays, forkerChildren)
	if !mainThreadOnly && strays > 0 {
		t.Errorf("%d children were not reported by an event", strays)
	}
	if mainThreadOnly && strays == 0 {
		t.Skip("every child happened to fork from an attached thread; nothing to exercise")
	}

	if _, err := ct.applyToTree(clockAt(time.Now().Add(secondOffset), false)); err != nil {
		t.Fatalf("SetTime: %v", err)
	}

	// Every child must follow. A child still on the old clock prints a line near
	// +24h; once all have moved, several rounds in a row are entirely near +48h.
	// A stray's update is applied by the sweep, hence the allowance in time. A
	// child that has just exec'd is on real time until the sweep hooks it (see
	// strayScanInterval), so a line near now counts as "not yet" too.
	const need = 3 * forkerChildren
	sc := bufio.NewScanner(pr)
	fresh, stale := 0, 0
	timeout := time.AfterFunc(10*time.Second, func() { pr.Close() })
	defer timeout.Stop()
	for sc.Scan() {
		ts, ok := parseFaketimeTimestamp(sc.Text())
		if !ok {
			continue
		}
		d := time.Until(ts)
		switch {
		case d > secondOffset-tolerance && d < secondOffset+tolerance:
			fresh++
		case d > firstOffset-tolerance && d < firstOffset+tolerance,
			d > -tolerance && d < tolerance:
			stale, fresh = stale+1, 0 // someone is still on the old clock: start counting again
		default:
			t.Fatalf("timestamp %v is %v from now, near no offset the test set", ts, d)
		}
		if fresh >= need {
			return
		}
	}
	t.Fatalf("children did not all follow the clock to +48h within 10s (%d stale lines seen, %d fresh in a row)", stale, fresh)
}

// A frozen clock has to reach the children that the sweep finds, too: they must stand still
// with the rest, at the time that was set.
func TestSweepFreezesTheChildrenItFinds(t *testing.T) {
	testSweepFreezes(t, forkerChildren, forkerCommand(t))
}

// A child that the sweep found is not attached to the tracer, so what that child starts is
// found by the next sweep and gets its parent's clock, not the first program's.
func TestSweepFindsTheChildrenOfAChildItFound(t *testing.T) {
	testSweepFreezes(t, 2*forkerChildren, forkerCommand(t, forkerShellEnv+"=1")) // a shell and a helper each
}

// A child that only forked has a copy of its parent's hooks, which the sweep takes over
// instead of adding its own.
func TestSweepFreezesAChildThatOnlyForked(t *testing.T) {
	bin := buildC(t, "forker", `
#include <pthread.h>
#include <stdio.h>
#include <time.h>
#include <unistd.h>
static void *forker(void *arg) {
    if (fork() == 0) {
        for (pid_t parent = getppid(); getppid() == parent;) {
            struct timespec now; struct tm tm; char s[64];
            clock_gettime(CLOCK_REALTIME, &now);
            strftime(s, sizeof s, "%Y-%m-%dT%H:%M:%S", gmtime_r(&now.tv_sec, &tm));
            printf("%s.%09ldZ\n", s, now.tv_nsec);
            fflush(stdout);
            usleep(50000);
        }
        _exit(1);
    }
    return arg;
}
int main(void) {
    pthread_t t;
    pid_t parent = getppid();
    usleep(300000); /* past the tracker's attach */
    pthread_create(&t, 0, forker, 0);
    while (getppid() == parent) usleep(100000);
}
`, "-pthread")
	testSweepFreezes(t, 1, exec.Command(bin))
}

// forkerCommand runs TestFaketimeForkerHelper, with env added to its environment.
func forkerCommand(t *testing.T, env ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=TestFaketimeForkerHelper", "-test.v")
	cmd.Env = append(append(os.Environ(), forkerEnv+"=1"), env...)
	return cmd
}

// testSweepFreezes starts cmd with its clock frozen, waits until want children are
// known, and expects every child to print exactly the frozen time, before and after it is moved.
func testSweepFreezes(t *testing.T, want int, cmd *exec.Cmd) {
	t.Helper()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()

	first := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	second := time.Date(2031, 6, 1, 12, 0, 0, 0, time.UTC)
	cmd.Stdout = pw
	killGroup(t, cmd)
	ct, err := startTracked(cmd, clockAt(first, true), true)
	pw.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, pid := range ct.trackedPIDs() {
			syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck
		}
		ct.Close() //nolint:errcheck
	})
	if !waitFor(20*time.Second, func() bool { return len(ct.Children()) >= want }) {
		t.Fatalf("only %d/%d children were ever tracked", len(ct.Children()), want)
	}
	ct.mu.Lock()
	strays := len(ct.strays)
	ct.mu.Unlock()
	if strays == 0 {
		t.Skip("every child happened to fork from an attached thread; nothing to exercise")
	}

	timeout := time.AfterFunc(20*time.Second, func() { pr.Close() })
	defer timeout.Stop()
	sc := bufio.NewScanner(pr)
	// Until the sweep reaches a child that has just started another program, it is on real
	// time, so count only rounds in which every line has the right time.
	standStillAt := func(want time.Time) {
		t.Helper()
		const need = 3 * forkerChildren
		fresh, last := 0, time.Time{}
		for fresh < need {
			if !sc.Scan() {
				t.Fatalf("not every child stood still at %v (%d strays); the last other time was %v", want, strays, last)
			}
			ts, ok := parseFaketimeTimestamp(sc.Text())
			switch {
			case !ok:
			case ts.Equal(want):
				fresh++
			default:
				fresh, last = 0, ts
			}
		}
	}
	standStillAt(first) // as the sweep left them
	if _, err := ct.applyToTree(clockAt(second, true)); err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	standStillAt(second)
}
