//go:build linux && (amd64 || arm64)

package faketime

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
)

// How often the tracker looks for processes its ptrace events did not report,
// at least: the loop also waits ten times as long as the last sweep took, so a
// tree with thousands of threads is not scanned continuously.
//
// A process that is born and gone between two sweeps is never seen. That costs
// nothing for a plain fork, which starts with a copy of its parent's clock; it
// does mean that a stray that execs (the usual way a service starts a worker)
// reads real time until the next sweep reaches it, up to one interval later.
// Following every thread, which is the default, closes that gap at the price of a stop
// for each thread creation; what follows matters with WithMainThreadTracking.
const strayScanInterval = 100 * time.Millisecond

// A tracker learns of a new child from the PTRACE_EVENT_FORK stop of the
// thread that forked it. That only works for threads the tracer is attached to,
// and with WithMainThreadTracking that is only the main thread of each process. A
// fork from such a thread therefore produces no event, and the child, which
// carries a private copy of the clock's state that nothing would ever update,
// silently stays on whatever time it was born with.
//
// sweepStrays finds those children by asking the kernel which processes each
// tracked task has. Anything that is not ptrace-attached to someone (a child we
// were told about is attached from birth, so it is left to the event path and the
// two cannot both claim it) and that we do not know yet is a stray: it gets the
// current state of its parent's clock.
//
// A stray is not ptrace-attached, so its own fork and exec are not reported.
// Its children are found by the next sweep; one that execs loses its hooks, and
// is noticed the same way and hooked afresh.
//
// After an attach, the first sweep must see every child there is. Others may share what
// another tracker saw a moment ago.
func (c *childTracker) sweepStrays(all bool) {
	if c.mainThreadOnly {
		c.findUntraced()
	}
	c.mu.Lock()
	known := make(map[int]bool, len(c.children)+len(c.pendingStop)+1)
	if !c.parentGone {
		known[c.parentPID] = true
	}
	for pid := range c.children {
		known[pid] = true
	}
	for pid := range c.pendingStop {
		known[pid] = true
	}
	strays := make([]*handle, 0, len(c.strays))
	for pid := range c.strays {
		strays = append(strays, c.children[pid])
	}
	c.mu.Unlock()

	// Strays that exited, or exec'd and so lost their hooks, are forgotten; an
	// exec'd one that is still around is found again below and hooked afresh.
	for _, h := range strays {
		pid := h.PID()
		if !processRunning(pid) {
			c.forgetStray(h)
			delete(known, pid)
			continue
		}
		if _, err := inject.Adopt(pid); errors.Is(err, inject.ErrNotInjected) {
			c.forgetStray(h)
			delete(known, pid)
		}
	}

	parents := c.trackedPIDs()
	children := childLister()
	if !hasChildLists() || testNoChildLists.Load() {
		children = childrenIn(func() map[int][]int { return everyProcess.childrenByParent(all) })
	}
	for i := 0; i < len(parents); i++ {
		for _, child := range children(parents[i]) {
			if known[child] || tracerOf(child) != 0 {
				continue
			}
			known[child] = true
			if c.adoptStray(child, parents[i]) {
				parents = append(parents, child) // its own children are strays too
			}
		}
	}
}

// findUntraced finds the processes that are attached to no longer, because another thread
// than the main one has called exec. That thread takes over the pid, and as it was never
// attached to, no event says so. A child is a stray from here on. The parent is hooked
// again here.
func (c *childTracker) findUntraced() {
	c.mu.Lock()
	pids := make([]int, 0, 1+len(c.children))
	if !c.parentGone {
		pids = append(pids, c.parentPID)
	}
	for pid := range c.children {
		if !c.strays[pid] && !c.pendingStop[pid] {
			pids = append(pids, pid)
		}
	}
	c.mu.Unlock()

	for _, pid := range pids {
		if tracerOf(pid) != 0 || !processRunning(pid) {
			continue
		}
		h := c.handleOf(pid)
		if h != c.parent {
			c.mu.Lock()
			if c.children[pid] != nil { // a clock change may have found that it has gone
				c.strays[pid] = true
			}
			c.mu.Unlock()
			continue
		}
		if _, err := inject.Adopt(pid); !errors.Is(err, inject.ErrNotInjected) {
			continue
		}
		ih, k, err := hookStray(pid, h)
		h.mu.Lock()
		if err == nil {
			h.h = ih
			if h.clock != k {
				err = h.writeLocked(h.clock)
			}
		}
		h.rehookErr = err
		h.mu.Unlock()
	}
}

// hookStray hooks pid, or finds the hooks it has, and puts it on the clock that from has,
// which it returns.
func hookStray(pid int, from *handle) (*inject.Handle, clock, error) {
	from.mu.Lock()
	k := from.clock
	from.mu.Unlock()

	// A fork copies the hooks, so Adopt normally finds them and only the state
	// needs bringing up to date. A child that has already exec'd has none.
	ih, err := inject.Adopt(pid)
	switch {
	case err == nil:
		err = newHandle(ih, k).sync()
	case errors.Is(err, inject.ErrNotInjected) && k.frozen:
		ih, err = inject.InjectFrozen(pid, k.effectiveTime())
	case errors.Is(err, inject.ErrNotInjected):
		ih, err = inject.InjectAtTime(pid, k.effectiveTime())
	}
	return ih, k, err
}

// adoptStray hooks child, which parent forked without a ptrace event to say so,
// and gives it parent's clock as it stands now. It reports whether that worked.
func (c *childTracker) adoptStray(child, parent int) bool {
	parentH := c.handleOf(parent)
	if parentH == nil {
		return false
	}
	ih, k, err := hookStray(child, parentH)
	if err != nil {
		c.strayFailed(child, err)
		return false // gone already, or not ours to touch; the next sweep will try again
	}
	delete(c.strayFails, child)
	if f := testBeforeStrayKnown.Load(); f != nil {
		(*f)(child)
	}

	c.mu.Lock()
	parentH.mu.Lock()
	h := newHandle(ih, parentH.clock)
	parentH.mu.Unlock()
	c.children[child] = h
	c.strays[child] = true
	c.mu.Unlock()

	// The clock may have changed before the child was in the books (see apply.go).
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.clock != k {
		h.writeLocked(h.clock) //nolint:errcheck // it has exec'd or gone, which the next sweep notices
	}
	return true
}

// strayFailed logs, once, that child stays on the wrong time. The first failure can be one
// that passes, such as a child in the middle of an exec, so it takes a second one.
func (c *childTracker) strayFailed(child int, err error) {
	if !processRunning(child) {
		delete(c.strayFails, child)
		return
	}
	c.strayFails[child]++
	log := c.log.Load()
	if c.strayFails[child] < 2 || log == nil || c.strayLogged[child] {
		return
	}
	c.strayLogged[child] = true
	log.Warn("a child process does not follow the clock", "pid", child, "path", readBinaryPath(child), "err", err)
}

// testBeforeStrayKnown, if a test set it, runs when a stray has been hooked and before it
// is entered in the books.
var testBeforeStrayKnown atomic.Pointer[func(pid int)]

// forgetStray removes a stray from the tracker's books. It reports whether h was one.
func (c *childTracker) forgetStray(h *handle) bool {
	pid := h.PID()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.children[pid] != h || !c.strays[pid] {
		return false
	}
	delete(c.children, pid)
	delete(c.strays, pid)
	return true
}

// forgetChild removes a child that has gone.
func (c *childTracker) forgetChild(h *handle) {
	pid := h.PID()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.children[pid] == h {
		delete(c.children, pid)
		delete(c.strays, pid)
	}
}

// childrenOf returns the pids of the processes that any thread of pid has forked. To look up
// several, call childLister once.
func childrenOf(pid int) []int { return childLister()(pid) }

// childLister returns a function that does what childrenOf does. Use it for one search, and
// not again later: without the kernel's lists, it sees the processes there were at the first
// call.
func childLister() func(pid int) []int {
	if hasChildLists() && !testNoChildLists.Load() {
		return listedChildren
	}
	return childrenIn(childrenByParent)
}

// childrenIn returns a function that looks a process up in what byParent returns, which it
// calls once, when it is needed.
func childrenIn(byParent func() map[int][]int) func(pid int) []int {
	byParent = sync.OnceValue(byParent)
	return func(pid int) []int {
		children := byParent()
		// One that has exited since may have left its pid to another process.
		return slices.DeleteFunc(slices.Clone(children[pid]), func(child int) bool { return parentOf(child) != pid })
	}
}

// hasChildLists reports whether the kernel has /proc/<pid>/task/<tid>/children. One built
// without CONFIG_PROC_CHILDREN does not, and nor do some sandboxes.
var hasChildLists = sync.OnceValue(func() bool {
	_, err := os.Stat("/proc/self/task/" + strconv.Itoa(os.Getpid()) + "/children")
	return err == nil
})

// testNoChildLists makes a test find children as on a kernel without the lists.
var testNoChildLists atomic.Bool

// listedChildren reads the kernel's lists of the children of each thread.
func listedChildren(pid int) []int {
	files, err := filepath.Glob("/proc/" + strconv.Itoa(pid) + "/task/*/children")
	if err != nil {
		return nil
	}
	var out []int
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, field := range bytes.Fields(b) {
			if n, err := strconv.Atoi(string(field)); err == nil {
				out = append(out, n)
			}
		}
	}
	return out
}

// childrenByParent looks at every process to see who its parent is.
func childrenByParent() map[int][]int {
	children := map[int][]int{}
	proc, err := os.Open("/proc")
	if err != nil {
		return children
	}
	defer proc.Close()
	names, _ := proc.Readdirnames(-1)
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		if parent := parentOf(pid); parent != 0 {
			children[parent] = append(children[parent], pid)
		}
	}
	return children
}

// everyProcess is what the trackers share. Each looks for strays ten times a second, and if
// each then read all of /proc for itself, 20 idle programs would take a whole CPU on a
// machine with a few hundred processes.
var everyProcess processScan

type processScan struct {
	mu       sync.Mutex
	children map[int][]int // not changed once it is here
	began    time.Time
	took     time.Duration
	scans    int // for tests
}

// childrenByParent does what the function of that name does, or returns what an earlier
// call found if that is recent. Some machines have thousands of processes, many of them
// zombies, so no more than about a twentieth of the time goes into this. With fresh, what it
// returns was looked up after the call.
func (p *processScan) childrenByParent(fresh bool) map[int][]int {
	called := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	recent := called.Sub(p.began) < max(strayScanInterval, 20*p.took)
	if fresh {
		recent = p.began.After(called) // another call has looked while this one waited for it
	}
	if p.children == nil || !recent {
		p.began = time.Now()
		p.children = childrenByParent()
		p.took = time.Since(p.began)
		p.scans++
	}
	return p.children
}

// tracerOf returns the pid of whatever is ptrace-attached to pid, or 0 for
// nothing, and also for a process it cannot read (which is then left alone).
func tracerOf(pid int) int {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return -1
	}
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		if rest, ok := bytes.CutPrefix(line, []byte("TracerPid:")); ok {
			n, err := strconv.Atoi(string(bytes.TrimSpace(rest)))
			if err != nil {
				return -1
			}
			return n
		}
	}
	return -1
}

// processName returns the name that ps shows for pid. It says more than the path of the
// executable where many commands share one, as with BusyBox.
func processName(pid int) string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	if err != nil {
		return "?"
	}
	return string(bytes.TrimSpace(b))
}

// processRunning reports whether pid exists and is not a zombie, which is gone
// as far as a clock is concerned but still answers kill(pid, 0). The main thread alone can
// be a zombie, and the process run on without it: see liveThread.
func processRunning(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	main, ok := readTask("/proc/" + strconv.Itoa(pid) + "/stat")
	return ok && !main.zombie || liveThread(pid) != 0
}

// maxThreads bounds the searches that start over whenever a thread has ended.
const maxThreads = 10000

// liveThread returns the id of a thread of pid that has not ended and is not about to, or 0
// if there is none.
//
// While the kernel ends threads, as it does for an exec, the list of them in /proc can stop
// short of those that live on. And the thread that calls exec takes over the id of the main
// thread, so it can be missed under both. So nothing is concluded from a list in which a
// thread is missing: the search starts over. The list can also be complete and still
// mislead, if the thread took over the id after the main thread was looked at. The next
// look then finds it, so it takes two of them to say that no thread is left. And in between
// the files of the process can be missing, while kill still finds it.
func liveThread(pid int) int {
	dir := "/proc/" + strconv.Itoa(pid)
	allEnded := 0 // how many looks in a row have found that
	for range maxThreads {
		main, ok := readTask(dir + "/stat")
		tasks, err := os.ReadDir(dir + "/task")
		if !ok || err != nil {
			if syscall.Kill(pid, 0) == syscall.ESRCH { //nolint:errorlint // it is never wrapped
				return 0
			}
			allEnded = 0
			continue
		}
		complete := main.threads > 0 && len(tasks) >= main.threads
		for _, entry := range tasks {
			t, ok := readTask(dir + "/task/" + entry.Name() + "/stat")
			if !ok {
				complete = false
			} else if !t.zombie && !t.exiting {
				tid, _ := strconv.Atoi(entry.Name())
				return tid
			}
		}
		if !complete {
			allEnded = 0
		} else if allEnded++; allEnded == 2 {
			return 0
		}
	}
	return 0
}

// task is what the stat file of a thread, or of a process, says about it.
type task struct {
	zombie  bool // it has ended
	exiting bool // it has begun to end, or ended
	threads int  // how many threads its process has, or 0 if the thread has just been taken off the list
}

// readTask reads a stat file. ok is false if there is no such thread.
func readTask(file string) (t task, ok bool) {
	b, err := os.ReadFile(file)
	if err != nil {
		return task{}, false
	}
	// "pid (comm) state ppid pgrp session tty tpgid flags ...": comm may hold spaces and
	// parentheses, so look after the last ')'. See proc_pid_stat(5) for the rest.
	f := bytes.Fields(b[bytes.LastIndexByte(b, ')')+1:])
	if len(f) < 18 {
		return task{}, false
	}
	const pfExiting = 0x4
	flags, _ := strconv.ParseUint(string(f[6]), 10, 64)
	threads, _ := strconv.Atoi(string(f[17]))
	return task{f[0][0] == 'Z' || f[0][0] == 'X', flags&pfExiting != 0, threads}, true
}

// parentOf returns the pid of the process that started pid, or 0 if it cannot be read.
func parentOf(pid int) int {
	// Without os.ReadFile, and from stat and not status, this takes less than half the time.
	fd, err := syscall.Open("/proc/"+strconv.Itoa(pid)+"/stat", syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return 0
	}
	defer syscall.Close(fd) //nolint:errcheck // it was only read
	var buf [512]byte       // more than what comes before the parent can take
	n, err := syscall.Read(fd, buf[:])
	if err != nil {
		return 0
	}
	// "pid (comm) state ppid ...": see readTask.
	b := buf[:n]
	f := bytes.Fields(b[bytes.LastIndexByte(b, ')')+1:])
	if len(f) < 2 {
		return 0
	}
	parent, _ := strconv.Atoi(string(f[1]))
	return parent
}

// warnAboutChildren logs which processes have children that the clock change just made did
// not reach, because the session does not track them: a child that was only forked keeps
// the clock it was born with, and one that ran another program is on real time. The caller
// must hold opMu.
func (s *Session) warnAboutChildren() {
	log := s.log
	if log == nil {
		log = slog.Default().With("component", "faketime")
	}
	s.mu.Lock()
	known := map[int]bool{}
	for _, ct := range s.trackers {
		if !ct.pidReused {
			known[ct.parentPID] = true
		}
	}
	var untracked []*handle
	for _, h := range s.handles {
		// In preload mode, children inherit the library and with it the session's clock.
		if h.pre == nil && !known[h.PID()] {
			untracked = append(untracked, h)
		}
		known[h.PID()] = true
	}
	s.mu.Unlock()

	childrenOf := childLister()
	for _, h := range untracked {
		if h.warned {
			continue
		}
		var children []string
		for _, pid := range childrenOf(h.PID()) {
			if !known[pid] && processRunning(pid) {
				children = append(children, fmt.Sprintf("%s (pid %d)", processName(pid), pid))
			}
		}
		if len(children) == 0 {
			continue
		}
		h.warned = true
		log.Warn("child processes do not follow the session's clock; use WithTracking to include them",
			"path", h.path, "pid", h.PID(), "children", children)
	}
}
