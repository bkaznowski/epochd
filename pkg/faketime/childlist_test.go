//go:build linux && (amd64 || arm64)

package faketime

import (
	"os"
	"os/exec"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"
)

// EPOCHD_NO_CHILD_LISTS=1 runs every test as on a system without the lists. Nightly does so.
func init() { testNoChildLists.Store(os.Getenv("EPOCHD_NO_CHILD_LISTS") == "1") }

// Some kernels and sandboxes have no lists of child processes. Children were missed there
// without a word, and stayed on the wrong time.
func TestFollowsChildrenWithoutTheKernelsLists(t *testing.T) {
	defer testNoChildLists.Store(testNoChildLists.Swap(true))
	t.Run("tracker", TestTrackerFollowsChildrenForkedFromUnattachedThreads)
	t.Run("children of children", TestSweepFindsTheChildrenOfAChildItFound)
	t.Run("cleanup", TestNewTestSessionStopsChildrenItDoesNotTrack)
	t.Run("warnings", TestWithChildWarnings)
}

func TestChildrenAreTheSameWithoutTheKernelsLists(t *testing.T) {
	if !hasChildLists() {
		t.Skip("this kernel has no lists to compare with")
	}
	needTool(t, "sh", "sleep")
	done := make(chan int)
	defer close(done)
	started := make(chan int)
	for range 3 {
		go func() {
			runtime.LockOSThread() // each is the child of another thread
			// Without the wait, some shells run the last command in their own place.
			cmd := exec.Command("sh", "-c", "sleep 300 & sleep 300 & wait")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Error(err)
				started <- 0
				return
			}
			started <- cmd.Process.Pid
			<-done
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) //nolint:errcheck
			cmd.Wait()                                      //nolint:errcheck
			started <- 0
		}()
	}
	var pids []int
	for range 3 {
		pids = append(pids, <-started)
	}
	defer func() {
		for range 3 {
			done <- 0
		}
		for range 3 {
			<-started
		}
	}()
	if t.Failed() {
		return
	}
	for _, pid := range pids {
		eventually(t, "both children of sh", func() bool { return len(listedChildren(pid)) == 2 })
	}

	defer testNoChildLists.Store(testNoChildLists.Swap(true))
	find := childLister()
	for _, pid := range append(pids, syscall.Getpid()) {
		want, got := listedChildren(pid), find(pid)
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("children of %d: %v, but the kernel lists %v", pid, got, want)
		}
	}
	if got := find(pids[0] - 1<<20); len(got) != 0 {
		t.Errorf("children of a process that is not there: %v", got)
	}
}

// Every tracker read all of /proc for itself, ten times a second. That took a whole CPU for
// 20 idle programs, and more the more processes the machine had.
func TestTrackersShareTheirLookAtEveryProcess(t *testing.T) {
	needTool(t, "sleep")
	defer testNoChildLists.Store(testNoChildLists.Swap(true))
	s := NewTestSession(t, in2030)
	scans := func() int {
		everyProcess.mu.Lock()
		defer everyProcess.mu.Unlock()
		return everyProcess.scans
	}
	began, before := time.Now(), scans()
	const programs = 20
	for range programs {
		if err := s.Start(exec.Command("sleep", "60")); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(time.Second)
	n, most := scans()-before, int(time.Since(began)/strayScanInterval)+2
	if n == 0 || n > most {
		t.Errorf("%d trackers looked at every process %d times, want from 1 to %d", programs, n, most)
	}
}

// An attach must find every child there is, however recent the last look was.
func TestAFreshLookIsNotAnOldOne(t *testing.T) {
	var p processScan
	p.childrenByParent(false)
	p.childrenByParent(false)
	if p.scans != 1 {
		t.Errorf("looked %d times in a row, want once", p.scans)
	}
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }() //nolint:errcheck
	if !slices.Contains(p.childrenByParent(true)[syscall.Getpid()], cmd.Process.Pid) {
		t.Error("a fresh look did not find a new child")
	}
}

func BenchmarkFindChildren(b *testing.B) {
	for name, without := range map[string]bool{"lists": false, "every process": true} {
		b.Run(name, func(b *testing.B) {
			defer testNoChildLists.Store(testNoChildLists.Swap(without))
			for b.Loop() {
				childrenOf(1)
			}
		})
	}
}
