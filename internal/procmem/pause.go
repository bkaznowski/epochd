//go:build linux && (amd64 || arm64)

package procmem

import (
	"errors"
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
		delete(p.threads, tid)
		delete(p.continued, tid)
		return true
	case ws.Continued():
		t.continueLocked(ThreadGroup(tid))
		return true
	case !ws.Stopped():
		return true
	}

	sig, event := ws.StopSignal(), int(ws)>>16&0xff
	if sig == unix.SIGCONT && event == 0 {
		t.continueLocked(ThreadGroup(tid))
		return false
	}
	if !isStopSignal(sig) || event != 0 && event != unix.PTRACE_EVENT_STOP {
		return false
	}
	pid := ThreadGroup(tid)
	if event == 0 && !inGroupStop(tid) {
		delete(p.continued, pid) // a new signal: the stops that follow are its own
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
	dbg(tid, "paused by %v", sig)
	return true
}

// inGroupStop tells the two stops for a signal such as SIGSTOP apart, for a thread that is
// not PTRACE_SEIZEd: only the first has a signal to tell about.
func inGroupStop(tid int) bool {
	var info childInfo
	_, _, e := unix.Syscall6(unix.SYS_PTRACE, unix.PTRACE_GETSIGINFO, uintptr(tid), 0, uintptr(unsafe.Pointer(&info)), 0, 0)
	return errors.Is(e, unix.EINVAL)
}

// continueLocked resumes the threads of pid that are paused.
func (t *Tracer) continueLocked(pid int) {
	p := &t.paused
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
		for _, pid := range pids {
			t.continueLocked(pid)
		}
		return nil
	})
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
