//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// stopTree asks the command of a scan, and everything it started, to end.
//
// The command alone is not enough: go, for one, ends at once and leaves its test binaries
// running. A process group of its own would reach them all, but then the terminal would
// stop a command that reads from it, and Ctrl-C and Ctrl-Z would no longer reach it.
//
// A process that epochd run started is left to epochd run, which passes the signal on.
// Many programs take a second one as an order to give up cleaning up.
func stopTree(top *os.Process, self string) error {
	// Stopped, it starts nothing new, and its children keep it as their parent, by which
	// they are found. If it is a run --track, those it traces are held up too.
	if err := top.Signal(syscall.SIGSTOP); err != nil {
		return err
	}
	for range 100 {
		if _, state := parentAndState(top.Pid); state == 'T' || state == 'Z' || state == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	epochd, _ := os.Stat(self)
	runs := func(pid int) bool {
		exe, err := os.Stat("/proc/" + strconv.Itoa(pid) + "/exe")
		return err == nil && epochd != nil && os.SameFile(exe, epochd)
	}
	// Others may start one more on the way, so look again until there is nothing new.
	seen := map[int]bool{top.Pid: true}
	for more := true; more; {
		more = false
		for _, p := range descendants(top.Pid) {
			if seen[p.pid] {
				continue
			}
			seen[p.pid], more = true, true
			if !runs(p.parent) {
				syscall.Kill(p.pid, syscall.SIGTERM) //nolint:errcheck // it may have ended
			}
		}
	}
	err := top.Signal(syscall.SIGTERM)
	top.Signal(syscall.SIGCONT) //nolint:errcheck // it may have ended
	return err
}

type childProcess struct{ pid, parent int }

// descendants returns the processes that pid started, those that they started, and so on.
func descendants(pid int) []childProcess {
	children := map[int][]int{}
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	for _, d := range dirs {
		if p, err := strconv.Atoi(filepath.Base(d)); err == nil {
			parent, _ := parentAndState(p)
			children[parent] = append(children[parent], p)
		}
	}
	var out []childProcess
	for next := []int{pid}; len(next) > 0; next = next[1:] {
		for _, c := range children[next[0]] {
			out = append(out, childProcess{c, next[0]})
			next = append(next, c)
		}
	}
	return out
}

// parentAndState reads both from /proc; they are zero if the process is gone.
func parentAndState(pid int) (parent int, state byte) {
	b, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	// "pid (name) state parent ...", where the name can hold anything.
	f := bytes.Fields(b[bytes.LastIndexByte(b, ')')+1:])
	if len(f) < 2 {
		return 0, 0
	}
	parent, _ = strconv.Atoi(string(f[1]))
	return parent, f[0][0]
}
