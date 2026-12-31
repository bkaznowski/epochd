package faketime

import "fmt"

// MissedError is the error of Session.SetTime, Freeze and Advance if they did not reach
// every process. Find it with errors.As. The session's clock has moved all the same, and
// Advance(0) tries again for the processes that were missed.
//
// These methods can fail without it, if what failed was no single process but the clock
// that the programs in preload mode share.
type MissedError struct {
	// Processes are those that were not reached, child processes included.
	Processes []MissedProcess

	err error
}

// MissedProcess is a process that a change of the clock did not reach.
type MissedProcess struct {
	PID     int
	Program string // the path of its program, or empty if that is not known
	Err     error  // why it was not reached
}

func (e *MissedError) Error() string { return e.err.Error() }

func (e *MissedError) Unwrap() error { return e.err }

// processError is an error of one process.
type processError struct{ MissedProcess }

func (e *processError) Error() string {
	program := e.Program
	if program == "" {
		program = "unknown program"
	}
	return fmt.Sprintf("pid %d (%s): %v", e.PID, program, e.Err)
}

func (e *processError) Unwrap() error { return e.Err }

// withMissed returns err as a MissedError if it wraps errors of processes.
func withMissed(err error) error {
	var missed []MissedProcess
	var find func(error)
	find = func(err error) {
		switch e := err.(type) { //nolint:errorlint // it goes through what is wrapped by itself
		case *processError:
			missed = append(missed, e.MissedProcess)
		case interface{ Unwrap() []error }:
			for _, err := range e.Unwrap() {
				find(err)
			}
		case interface{ Unwrap() error }:
			find(e.Unwrap())
		}
	}
	find(err)
	if len(missed) == 0 {
		return err
	}
	return &MissedError{missed, err}
}
