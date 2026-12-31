//go:build linux && (amd64 || arm64)

package faketime

import (
	"os/exec"
	"runtime"
	"slices"
	"syscall"
	"testing"
)

// Some kernels and sandboxes have no lists of child processes. Children were missed there
// without a word, and stayed on the wrong time.
func TestFollowsChildrenWithoutTheKernelsLists(t *testing.T) {
	testNoChildLists.Store(true)
	defer testNoChildLists.Store(false)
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

	testNoChildLists.Store(true)
	defer testNoChildLists.Store(false)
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

func BenchmarkFindChildren(b *testing.B) {
	for name, without := range map[string]bool{"lists": false, "every process": true} {
		b.Run(name, func(b *testing.B) {
			testNoChildLists.Store(without)
			defer testNoChildLists.Store(false)
			for b.Loop() {
				childrenOf(1)
			}
		})
	}
}
