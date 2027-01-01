//go:build linux && (amd64 || arm64)

package procmem

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// A traced process that gets SIGSTOP, or another signal that pauses, does not simply stay
// paused. First the thread that takes the signal stops to report it. Once the tracer has
// passed it on, every thread stops again, in a group stop. Resuming those, as the tracer
// does after other stops, runs the program although it is meant to be paused.
//
// So the tracer leaves threads in a group stop alone until SIGCONT comes. PTRACE_LISTEN is
// made for that, but works only for threads attached with PTRACE_SEIZE, and not for a
// program that the tracer started. Nor does the kernel tell the tracer of a SIGCONT, as
// that needs a thread that runs. It has to look: see ContinuePaused.

// PauseInterval is how often to call ContinuePaused while HasPaused reports true.
const PauseInterval = 20 * time.Millisecond

// pauses is what a Tracer knows of paused processes. It is used on the pinned thread only.
type pauses struct {
	threads map[int]int // the process of each thread that is left in its group stop

	// old has the threads of which the stop that is reported next is from before the last
	// pause, or from one that is over: see continueLocked.
	old map[int]bool

	// tookSIGCONT has, for a process with paused threads, the one that last reported a
	// SIGCONT. It goes on, and if it can exit, there is no pause.
	tookSIGCONT map[int]int

	// What the last look at the other threads of each paused process saw: see endedPauses.
	seen     map[int]map[int]threadRun
	nextLook time.Time

	looks int // how many threads continueLocked has looked at, for tests
}

func isStopSignal(sig unix.Signal) bool {
	return sig == unix.SIGSTOP || sig == unix.SIGTSTP || sig == unix.SIGTTIN || sig == unix.SIGTTOU
}

// JobControl looks at an event from WaitAny or WaitAnyNonBlocking for what pauses a process
// or lets it go on. It returns true if the caller must not resume the thread. Call it for
// every event, except for the stop that a new thread or process begins with.
func (t *Tracer) JobControl(tid int, ws unix.WaitStatus) (leave bool) {
	t.do(func() error { //nolint:errcheck // it returns none
		leave = t.jobControlLocked(tid, ws)
		return nil
	})
	return leave
}

func (t *Tracer) jobControlLocked(tid int, ws unix.WaitStatus) (leave bool) {
	p := &t.paused
	switch {
	case ws.Exited() || ws.Signaled():
		for pid, taker := range p.tookSIGCONT {
			if taker == tid {
				t.continueLocked(pid)
			}
		}
		delete(p.tookSIGCONT, tid)
		delete(p.threads, tid)
		delete(p.old, tid)
		return true
	case !ws.Stopped():
		return true
	}

	old := p.old[tid]
	delete(p.old, tid)
	sig, event := ws.StopSignal(), int(ws)>>16&0xff
	if sig == unix.SIGCONT && event == 0 {
		// Its pause need not be over: another SIGSTOP can have come since, and have been
		// reported first, as each thread reports its own stops. ContinuePaused finds out.
		if _, held := p.threads[tid]; !held {
			if p.tookSIGCONT == nil {
				p.tookSIGCONT = make(map[int]int)
			}
			p.tookSIGCONT[ThreadGroup(tid)] = tid
		}
		return false
	}
	if !isStopSignal(sig) || event != 0 && event != unix.PTRACE_EVENT_STOP {
		return false
	}
	pid := ThreadGroup(tid)
	if event == 0 && !inGroupStop(tid) {
		// Threads that are paused take no signals, so an earlier pause is over. The new one
		// begins when this signal is passed on. If this stop is an old one, that has
		// happened already, or happens with another that has yet to be reported.
		if !old {
			t.continueLocked(pid)
		}
		return false
	}
	if old {
		return false
	}
	if p.threads == nil {
		p.threads = make(map[int]int)
	}
	p.threads[tid] = pid
	delete(p.seen, pid) // what its threads did before the pause tells nothing
	if p.tookSIGCONT[pid] == tid {
		delete(p.tookSIGCONT, pid)
	}
	dbg(tid, "paused by %v", sig)
	return true
}

// ContUnlessPaused resumes the tracee, which Seize must have attached to. If its process was
// paused by then and still is, the tracee does not run: it makes its group stop anew, for
// JobControl to see. If not, it makes one more stop, PTRACE_EVENT_STOP with SIGTRAP.
//
// The tracer cannot look whether the process is paused, as the stops in which it patches a
// program hide that. But the kernel knows, and tells at the next stop.
func (t *Tracer) ContUnlessPaused() error {
	return t.do(func() error { return contUnlessPaused(t.pid) })
}

func contUnlessPaused(tid int) error {
	if e := unix.PtraceInterrupt(tid); e != nil {
		return fmt.Errorf("procmem: PTRACE_INTERRUPT before PTRACE_CONT: %w", e)
	}
	if e := unix.PtraceCont(tid, 0); e != nil {
		return fmt.Errorf("procmem: PTRACE_CONT: %w", e)
	}
	return nil
}

// IsBirthStop reports whether tid, which has stopped with SIGSTOP, did so because it is new.
// The kernel gives each thread and process that it attaches the tracer to a SIGSTOP of its
// own, which the tracer must not pass on. That one has no sender.
//
// It need not come: a SIGCONT takes it away like any other. The first SIGSTOP of a thread can
// then be one that somebody sent to the program. Only if it was sent from outside the PID
// namespace, by root, does it look the same.
func (t *Tracer) IsBirthStop(tid int) (yes bool) {
	t.do(func() error { //nolint:errcheck // it returns none
		info := signalInfo(tid) // empty in a group stop
		yes = info.signo == int32(unix.SIGSTOP) && info.code == 0 && info.pid == 0 && info.uid == 0
		if yes {
			delete(t.paused.old, tid) // JobControl is not called for it
		}
		return nil
	})
	return yes
}

// inGroupStop tells the two stops for a signal such as SIGSTOP apart, for a thread that is
// not PTRACE_SEIZEd: only the first has a signal to tell about.
func inGroupStop(tid int) bool {
	var info childInfo
	_, _, e := unix.Syscall6(unix.SYS_PTRACE, unix.PTRACE_GETSIGINFO, uintptr(tid), 0, uintptr(unsafe.Pointer(&info)), 0, 0)
	return errors.Is(e, unix.EINVAL)
}

// continueLocked resumes the threads of pid that are paused, when their pause is over.
//
// Others can have stopped for it as well, which has not been reported yet. Those must not be
// taken for paused when it is. A thread that is resumed stops again if there is a new pause by
// then, as the kernel remembers. But one that has already stopped for the new pause would not.
func (t *Tracer) continueLocked(pid int) {
	p := &t.paused
	delete(p.tookSIGCONT, pid)
	tids, _ := listThreads(pid) // it may have gone
	for _, tid := range tids {
		if p.threads[tid] != 0 {
			continue
		}
		p.looks++
		if stopUnreported(tid) {
			if p.old == nil {
				p.old = make(map[int]bool)
			}
			p.old[tid] = true
		}
	}
	for tid, of := range p.threads {
		if of == pid {
			delete(p.threads, tid)
			dbg(tid, "continued")
			unix.PtraceCont(tid, 0) //nolint:errcheck // it may have been killed
		}
	}
}

// HasPaused reports whether a thread is being left in its group stop.
func (t *Tracer) HasPaused() (yes bool) {
	t.do(func() error { //nolint:errcheck // it returns none
		yes = len(t.paused.threads) > 0
		return nil
	})
	return yes
}

// ContinuePaused resumes the paused processes that have been sent SIGCONT.
//
// It goes by how things are now, and not by what has been reported. While all threads are
// stopped, none can take the signal. It then still waits, and was sent after any SIGSTOP, as
// that would have taken it away. If a thread has taken it, see endedPauses.
func (t *Tracer) ContinuePaused() {
	t.do(func() error { //nolint:errcheck // it returns none
		// A set, as the signal waits for every thread of the process, and continueLocked
		// looks at all of them.
		over := make(map[int]bool)
		for tid, pid := range t.paused.threads {
			if !over[pid] && sigcontPending(tid) {
				over[pid] = true
			}
		}
		for _, pid := range t.endedPauses() {
			over[pid] = true
		}
		for pid := range over {
			t.continueLocked(pid)
		}
		return nil
	})
}

// threadRun is what tells whether a thread runs.
type threadRun struct {
	state   byte   // as in /proc/<pid>/stat: R, S, D, T, t or Z
	cpuTime uint64 // in clock ticks
}

// endedPauses returns the processes of which threads are left in a group stop although the
// pause is over.
//
// Stops are not reported in the order in which they happen. When SIGSTOP and SIGCONT come
// close together, a stop can be reported after the SIGCONT that ended it, even twice for one
// thread, and it looks like that of a new pause. No other SIGCONT would come for it. Or the
// SIGCONT is the one reported late, when there is a new pause.
//
// A pause stops every thread, and wakes those that sleep to do so. So once one thread is in
// its group stop, another that sleeps, or uses the CPU, shows that there is no pause. A
// thread that was resumed too early stops again by itself, as the kernel remembers.
//
// The others can also have exited since the SIGCONT. Then the kernel has to know: see
// continuedSinceLastPause.
func (t *Tracer) endedPauses() (ended []int) {
	p := &t.paused
	if len(p.threads) == 0 {
		p.seen = nil
		return nil
	}
	began := time.Now()
	if began.Before(p.nextLook) {
		return nil
	}
	seen := make(map[int]map[int]threadRun)
	for _, pid := range p.threads {
		if seen[pid] != nil {
			continue
		}
		seen[pid] = make(map[int]threadRun)
		allHeld := true
		tids, _ := listThreads(pid) // it may have gone
		for _, tid := range tids {
			if _, held := p.threads[tid]; held {
				continue
			}
			now, ok := readThreadRun(tid)
			if !ok || now.state == 'Z' || now.state == 'X' {
				continue
			}
			allHeld = false
			seen[pid][tid] = now
			if before, ok := p.seen[pid][tid]; ok &&
				(now.state == 'S' && before.state == 'S' || now.state == 'R' && now.cpuTime > before.cpuTime) {
				ended = append(ended, pid)
				break
			}
		}
		if allHeld && continuedSinceLastPause(pid) {
			ended = append(ended, pid)
		}
	}
	p.seen = seen
	// A program can have thousands of threads.
	p.nextLook = time.Now().Add(max(PauseInterval, 10*time.Since(began)))
	return ended
}

// stopUnreported reports whether the tracee tid has stopped for a signal such as SIGSTOP, and
// WaitAny or WaitAnyNonBlocking has yet to report it.
func stopUnreported(tid int) bool {
	info := peekWait(tid, unix.WSTOPPED)
	return info.pid != 0 && isStopSignal(unix.Signal(info.status&0x7f))
}

// continuedSinceLastPause reports whether a SIGCONT has ended a pause of pid, and no pause has
// been completed since. The kernel forgets the SIGCONT once every thread has stopped for the
// next SIGSTOP, so if all have stopped, this tells whether it was for that or for an old one.
//
// It also forgets it once it has told the parent of the process, if that asks. This does not
// make it forget, and WaitAny and WaitAnyNonBlocking do not ask.
func continuedSinceLastPause(pid int) bool {
	return peekWait(pid, unix.WCONTINUED).pid != 0
}

// peekWait returns what a wait for the tracee tid would, and leaves it to be waited for.
func peekWait(tid int, what uintptr) (info childInfo) {
	unix.Syscall6(unix.SYS_WAITID, unix.P_PID, uintptr(tid), uintptr(unsafe.Pointer(&info)), //nolint:errcheck // empty then
		what|unix.WNOHANG|unix.WNOWAIT|unix.WNOTHREAD|unix.WALL, 0, 0)
	return info
}

// readThreadRun reads how thread tid is doing. It returns false if the thread has gone, or
// belongs to the kernel, which has some that work for a process and sleep through a pause.
func readThreadRun(tid int) (r threadRun, ok bool) {
	stat, _ := os.ReadFile("/proc/" + strconv.Itoa(tid) + "/stat") // it may have gone
	// "tid (name) state ppid pgrp session tty tpgid flags minflt cminflt majflt cmajflt utime
	// stime ...", where the name can hold anything.
	f := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	if len(f) < 13 {
		return r, false
	}
	const pfIOWorker, pfUserWorker = 0x10, 0x4000
	if flags, _ := strconv.ParseUint(f[6], 10, 64); flags&(pfIOWorker|pfUserWorker) != 0 {
		return r, false
	}
	user, _ := strconv.ParseUint(f[11], 10, 64)
	return threadRun{state: f[0][0], cpuTime: user}, true
}

// sigcontPending reports whether a SIGCONT waits for the thread or for its process.
func sigcontPending(tid int) bool {
	status, _ := os.ReadFile("/proc/" + strconv.Itoa(tid) + "/status")
	for line := range strings.Lines(string(status)) {
		name, value, _ := strings.Cut(line, ":")
		if name != "SigPnd" && name != "ShdPnd" {
			continue
		}
		set, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
		if err == nil && set&signalSet(unix.SIGCONT) != 0 {
			return true
		}
	}
	return false
}

// detachPausedLocked lets go of the threads in pids that are paused, and returns the others.
// The kernel keeps them paused, now without a tracer.
func (t *Tracer) detachPausedLocked(pids []int) (rest []int, err error) {
	for _, tid := range pids {
		if _, ok := t.paused.threads[tid]; !ok {
			rest = append(rest, tid)
			continue
		}
		delete(t.paused.threads, tid)
		err = errors.Join(err, detachErr(ptraceDetachSig(tid, 0)))
	}
	return rest, err
}
