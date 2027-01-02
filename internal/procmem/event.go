//go:build linux && (amd64 || arm64)

package procmem

import "golang.org/x/sys/unix"

// EventKind says what the caller of Interpret has to do about an event.
type EventKind uint8

const (
	EventResume EventKind = iota // resume the thread with Event.Signal
	EventHold                    // leave the thread stopped: its process is paused
	EventExit                    // the thread has ended
	EventStart                   // the thread has started Event.Child; then resume it
	EventExec                    // the process runs a new program; then resume it
)

// Event is what an event from WaitAny or WaitAnyNonBlocking means.
type Event struct {
	Kind EventKind

	// Birth is true for the stop that a thread or process begins life with.
	Birth bool

	Signal int // what to resume the thread with

	Child int  // with EventStart
	Clone bool // with EventStart: reported as a clone, which is a new thread, or rarely a process
}

// Interpret tells what an event from WaitAny or WaitAnyNonBlocking means, for a caller that
// follows a program. Call it for each event, in order: it also keeps track of pauses.
//
// unborn has to be true if the thread has not made its birth stop yet, as far as the caller
// knows. Such a stop can be reported before the event of the thread that started it, and
// after another signal.
func (t *Tracer) Interpret(tid int, ws unix.WaitStatus, unborn bool) (e Event) {
	t.do(func() error { //nolint:errcheck // it returns none
		e = t.interpretLocked(tid, ws, unborn)
		return nil
	})
	return e
}

func (t *Tracer) interpretLocked(tid int, ws unix.WaitStatus, unborn bool) (e Event) {
	event, sig := int(ws)>>16&0xff, ws.StopSignal()

	// The birth stop is a SIGSTOP, or a PTRACE_EVENT_STOP if the tracer attached to the
	// program rather than started it. That one comes with the signal of a pause, if the
	// program is being paused at that moment.
	if unborn && ws.Stopped() {
		e.Birth = event == unix.PTRACE_EVENT_STOP || event == 0 && sig == unix.SIGSTOP && isBirthStop(tid)
		if e.Birth && (event == 0 || sig == unix.SIGTRAP) {
			delete(t.paused.old, tid) // jobControlLocked does not get to see it
			return e
		}
	}

	hold := t.jobControlLocked(tid, ws)
	switch {
	case ws.Exited() || ws.Signaled():
		e.Kind = EventExit
	case hold:
		e.Kind = EventHold
	case event == 0 || sig != unix.SIGTRAP:
		e.Signal = int(sig) // a real signal: pass it on
	case event == unix.PTRACE_EVENT_EXEC:
		e.Kind = EventExec
	case event == unix.PTRACE_EVENT_FORK || event == unix.PTRACE_EVENT_VFORK || event == unix.PTRACE_EVENT_CLONE:
		if child, err := unix.PtraceGetEventMsg(tid); err == nil {
			e.Kind, e.Child, e.Clone = EventStart, int(child), event == unix.PTRACE_EVENT_CLONE //nolint:gosec // a pid fits in int
		}
	}
	return e
}

// Survived tells what became of pid, which was stopped, after something that drives it has
// failed. If it was killed meanwhile, that is no fault to report. No later wait may report
// the exits in deaths: the caller has to deal with them as if one had.
func (t *Tracer) Survived(pid int) (deaths []Death, alive bool) {
	t.run(func() {
		deaths, t.deaths = t.deaths, nil
		_, err := unix.PtraceGetEventMsg(pid) // were it alive, it would still be stopped, and answer
		alive = err == nil
	})
	return deaths, alive
}
