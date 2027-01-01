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

	// continued has an entry for each process since its last SIGCONT, with the threads that
	// it resumed. The stop of another thread can be reported after the SIGCONT that ended it.
	continued map[int]map[int]bool

	// resumedOnce has the processes that have had a SIGCONT: see endedPauses.
	resumedOnce map[int]bool

	// tookSIGCONT has, for a process with paused threads, the one that last reported a
	// SIGCONT. It goes on, and if it can exit, there is no pause.
	tookSIGCONT map[int]int

	// What the last look at the other threads of each paused process saw: see endedPauses.
	seen     map[int]map[int]threadRun
	nextLook time.Time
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
		delete(p.continued, tid)
		delete(p.resumedOnce, tid)
		return true
	case ws.Continued():
		t.sigcontReported(tid)
		return true
	case !ws.Stopped():
		return true
	}

	sig, event := ws.StopSignal(), int(ws)>>16&0xff
	if sig == unix.SIGCONT && event == 0 {
		t.sigcontReported(tid)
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
		delete(p.continued, pid) // a new signal: the stops that follow are its own
		delete(p.tookSIGCONT, pid)
		return false
	}
	if resumed, ok := p.continued[pid]; ok && !resumed[tid] {
		resumed[tid] = true
		return false
	}
	delete(p.continued, pid)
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
	return t.do(func() error {
		if e := unix.PtraceInterrupt(t.pid); e != nil {
			return fmt.Errorf("procmem: PTRACE_INTERRUPT before PTRACE_CONT: %w", e)
		}
		if e := unix.PtraceCont(t.pid, 0); e != nil {
			return fmt.Errorf("procmem: PTRACE_CONT: %w", e)
		}
		return nil
	})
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

// sigcontReported notes that the process of tid has had a SIGCONT. That does not mean that
// its pause is over: another SIGSTOP can have come since, and have been reported first, as
// each thread reports its own stops. Only a SIGCONT that still waits is newer than any
// SIGSTOP. Without one, endedPauses finds out.
func (t *Tracer) sigcontReported(tid int) {
	pid := ThreadGroup(tid)
	if t.paused.resumedOnce == nil {
		t.paused.resumedOnce = make(map[int]bool)
	}
	t.paused.resumedOnce[pid] = true
	if sigcontPending(tid) {
		t.continueLocked(pid)
	}
}

// continueLocked resumes the threads of pid that are paused.
func (t *Tracer) continueLocked(pid int) {
	p := &t.paused
	if p.resumedOnce == nil {
		p.resumedOnce = make(map[int]bool)
	}
	p.resumedOnce[pid] = true
	delete(p.tookSIGCONT, pid)
	resumed := p.continued[pid]
	if resumed == nil {
		resumed = make(map[int]bool)
		if p.continued == nil {
			p.continued = make(map[int]map[int]bool)
		}
		p.continued[pid] = resumed
	}
	for tid, of := range p.threads {
		if of == pid {
			delete(p.threads, tid)
			resumed[tid] = true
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
// WaitAnyNonBlocking reports most of those as well, but only once, and the process's parent
// can be told instead. The signal itself cannot be taken while all threads are stopped.
func (t *Tracer) ContinuePaused() {
	t.do(func() error { //nolint:errcheck // it returns none
		var pids []int
		for tid, pid := range t.paused.threads {
			if sigcontPending(tid) {
				pids = append(pids, pid)
			}
		}
		for _, pid := range append(pids, t.endedPauses()...) {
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
// SIGCONT is the one reported late, when there is a new pause: see sigcontReported.
//
// A pause stops every thread, and wakes those that sleep to do so. So once one thread is in
// its group stop, another that sleeps, or uses the CPU, shows that there is no pause. A
// thread that was resumed too early stops again by itself, as the kernel remembers.
//
// This is for processes that have had a SIGCONT, as nothing else ends a pause.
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
		if seen[pid] != nil || !p.resumedOnce[pid] {
			continue
		}
		seen[pid] = make(map[int]threadRun)
		tids, _ := listThreads(pid) // it may have gone
		for _, tid := range tids {
			if _, held := p.threads[tid]; held {
				continue
			}
			now, ok := readThreadRun(tid)
			if !ok {
				continue
			}
			seen[pid][tid] = now
			if before, ok := p.seen[pid][tid]; ok &&
				(now.state == 'S' && before.state == 'S' || now.cpuTime > before.cpuTime) {
				ended = append(ended, pid)
				break
			}
		}
	}
	p.seen = seen
	// A program can have thousands of threads.
	p.nextLook = time.Now().Add(max(PauseInterval, 10*time.Since(began)))
	return ended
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
