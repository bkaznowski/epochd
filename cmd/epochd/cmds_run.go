//go:build linux

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/preload"
	"github.com/bkaznowski/epochd/internal/procmem"
	"golang.org/x/sys/unix"
)

// Values for run's --mode flag.
const (
	modeVDSO    = "vdso"
	modePreload = "preload"
)

// debugUsage is the help text of every command's --debug flag.
const debugUsage = "trace the ptrace steps to stderr (the same as EPOCHD_PTRACE_DEBUG=1)"

// enableTrace sends the ptrace trace to stderr, at debug level, which is what --debug does.
func enableTrace() {
	procmem.SetLogger(slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelDebug})))
}

// withDoctorHint points at epochd doctor when err looks like ptrace being refused, and says
// what else there is if the system does not have it.
func withDoctorHint(err error) error {
	if errors.Is(err, syscall.ENOSYS) {
		return fmt.Errorf("%w\n  (this system does not have a call that vdso mode needs, as in some sandboxes and emulators. "+
			"epochd run --mode=preload does not need it, but works only for dynamically linked programs that are not written in Go. "+
			"Others need another Linux system. epochd doctor shows what works here)", err)
	}
	notExecutable := execFailed(err, syscall.EACCES)
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) && !notExecutable {
		return fmt.Errorf("%w\n  (ptrace seems not to be permitted here; run epochd doctor to see why)", err)
	}
	return err
}

// explainTraced adds to err, from ptracing pid, that another program traces pid already, if
// one does. The kernel gives the same EPERM for that as for ptrace not being permitted. The
// result no longer wraps it, so that withDoctorHint does not blame the machine.
func explainTraced(pid int, err error) error {
	if !errors.Is(err, syscall.EPERM) {
		return err
	}
	status, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)) // it may have exited
	for line := range strings.Lines(string(status)) {
		field, ok := strings.CutPrefix(line, "TracerPid:")
		if !ok {
			continue
		}
		thread, _ := strconv.Atoi(strings.TrimSpace(field))
		if thread == 0 {
			break
		}
		tracer := procmem.ThreadGroup(thread)
		if tracer == os.Getpid() {
			break
		}
		name, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", tracer))
		return fmt.Errorf("%v\n  (pid %d is already traced by pid %d (%s), and a process can have only one tracer)",
			err, pid, tracer, strings.TrimSpace(string(name)))
	}
	return err
}

// checkNotPreloaded returns an error if pid runs with the preload library. The clock that
// ptrace sets would come on top of the library's.
func checkNotPreloaded(pid int) error {
	if !preload.Loaded(pid) {
		return nil
	}
	return errors.New("its clock is faked by epochd's preload library, as run --mode=preload does, and cannot be changed from outside")
}

const (
	statusCannotRun = 126
	statusNotFound  = 127
)

// startError describes a failure to start the command. cause is where to look for the
// reason; err is what to say.
func startError(cause, err error) error {
	switch {
	case errors.Is(cause, exec.ErrNotFound), execFailed(cause, syscall.ENOENT):
		return commandError{err, statusNotFound}
	case execFailed(cause, syscall.EACCES), execFailed(cause, syscall.ENOEXEC):
		return commandError{err, statusCannotRun}
	}
	return err
}

// execFailed reports whether err is the kernel refusing, with errno, to run a program.
func execFailed(err error, errno syscall.Errno) bool {
	var start *fs.PathError
	return errors.As(err, &start) && start.Op == "fork/exec" && errors.Is(start.Err, errno)
}

// closedPipe takes the SIGPIPEs that outliveReader catches. Nobody reads it.
var closedPipe = make(chan os.Signal, 1)

// outliveReader keeps epochd running once nobody reads what it prints, as in
// `epochd run --track ... 2>&1 | head`. Go would end it by SIGPIPE at its next message,
// and nobody would resume the command's new processes, or put a container's clock back.
//
// The signal is caught, not ignored: the command would inherit that.
func outliveReader() { signal.Notify(closedPipe, syscall.SIGPIPE) }

// signalRelay passes the signals sent to epochd on to the command run starts. Without
// it the signal would stop epochd and leave the command running: `docker stop` sends
// SIGTERM to PID 1, and epochd is PID 1 when it is a container's entry point.
type signalRelay struct {
	ch          chan os.Signal
	done        chan struct{}
	interrupted chan struct{} // closed once Ctrl-C has been pressed
}

// catchSignals starts holding signals. Call it before starting the command, so that
// one arriving in between is not lost.
func catchSignals() *signalRelay {
	outliveReader()
	r := &signalRelay{ch: make(chan os.Signal, 16), done: make(chan struct{}), interrupted: make(chan struct{})}
	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGWINCH} {
		// The command inherits what is ignored, by nohup for one, but not once it is
		// caught here.
		if !signal.Ignored(sig) {
			signal.Notify(r.ch, sig)
		}
	}
	return r
}

// start relays signals to p from now on.
func (r *signalRelay) start(p *os.Process) {
	go func() {
		seen := false
		for {
			select {
			case sig := <-r.ch:
				if !sentByTerminal(sig) {
					p.Signal(sig) //nolint:errcheck // the command may already have exited
				} else if sig == syscall.SIGINT && !seen {
					seen = true
					close(r.interrupted)
				}
			case <-r.done:
				return
			}
		}
	}()
}

// stop ends the relay. It must be called once.
func (r *signalRelay) stop() {
	signal.Stop(r.ch)
	close(r.done)
}

// exit ends epochd with code, which stands for ws, the way the command ended.
//
// If Ctrl-C ended the command, it has to end epochd too, and not just give its status:
// that is how a shell tells that it should stop the script or loop epochd runs in.
func (r *signalRelay) exit(code int, ws unix.WaitStatus) {
	if ws.Signaled() && ws.Signal() == syscall.SIGINT {
		select {
		case <-r.interrupted:
			signal.Reset(syscall.SIGINT)
			syscall.Kill(os.Getpid(), syscall.SIGINT) //nolint:errcheck // exit below
			time.Sleep(100 * time.Millisecond)        // PID 1 survives it
		case <-time.After(100 * time.Millisecond): // it may be on its way still
		}
	}
	exitFunc(code)
}

// sentByTerminal reports whether the command has had sig already. Ctrl-C, Ctrl-\ and a
// change of the window's size go to every process in the terminal's foreground group, which
// is epochd's own and so the command's. Relaying them would deliver them twice, which many
// programs read as "force quit".
//
// A signal sent with kill looks the same from here, and is dropped as well while epochd
// is in the foreground. As PID 1 it is more likely that `docker stop` sent SIGQUIT, which
// some images ask for, than that somebody pressed Ctrl-\. Others ask for SIGWINCH, and a
// second one of those does no harm.
func sentByTerminal(sig os.Signal) bool {
	switch sig {
	case syscall.SIGINT:
		return inForeground()
	case syscall.SIGQUIT, syscall.SIGWINCH:
		return os.Getpid() != 1 && inForeground()
	}
	return false
}

// inForeground reports whether epochd's process group is the one that the keys of its
// terminal reach. Standard input does not tell: it may be redirected.
func inForeground() bool {
	tty, err := unix.Open("/dev/tty", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false // no terminal
	}
	defer unix.Close(tty) //nolint:errcheck
	group, err := unix.IoctlGetInt(tty, unix.TIOCGPGRP)
	return err == nil && group == unix.Getpgrp()
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	timeStr := fs.String("time", "", "fake time in RFC3339, e.g. 2030-01-01T00:00:00Z (required)")
	freeze := fs.Bool("freeze", false, "freeze clock at --time (clock does not advance)")
	track := fs.Bool("track", false, "track forked children and re-inject after exec() (vdso mode only; preload mode always covers children)")
	modeName := fs.String("mode", modeVDSO, "how to fake the clock: "+modeVDSO+" (ptrace + vDSO patch; works on any binary, including Go and static ones) "+
		"or "+modePreload+" (LD_PRELOAD; no ptrace, children inherit it, but dynamically linked non-Go binaries only)")
	quiet := fs.Bool("quiet", false, "do not report the clock, forks and execs on stderr; warnings and errors are still shown")
	debug := fs.Bool("debug", false, debugUsage)
	if err := fs.Parse(args); err != nil {
		return err
	}
	info := stderr
	if *quiet {
		info = io.Discard
	}

	cmdArgs := fs.Args()
	if len(cmdArgs) == 0 {
		return fmt.Errorf("run: a command is required\nusage: epochd run --time=RFC3339 [--freeze] [--track] [--mode=vdso|preload] [--] COMMAND [ARGS]")
	}
	if *timeStr == "" {
		return fmt.Errorf("run: --time is required")
	}
	if *debug {
		enableTrace()
	}
	if *modeName != modeVDSO && *modeName != modePreload {
		return fmt.Errorf("run: --mode must be %q or %q, got %q", modeVDSO, modePreload, *modeName)
	}
	target, err := parseTime("run", *timeStr)
	if err != nil {
		return err
	}
	if *modeName == modePreload {
		return runPreload(cmdArgs, target, *freeze, info)
	}
	note, err := newScanNote()
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	if note.skip {
		return nil
	}
	cmdArgs = note.args(cmdArgs)

	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if note.output != nil {
		cmd.Stdout, cmd.Stderr = note.output, note.output
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	preload.ScrubEnv(cmd)

	signals := catchSignals()
	defer signals.stop()

	// cmd.Start() is not called here: the inject.*FollowChild* functions
	// below start cmd themselves, on the Tracer's own pinned OS thread. The
	// fork (which performs PTRACE_TRACEME) must happen on that same thread as
	// the ptrace requests that follow it, or they intermittently fail with
	// ESRCH depending on Go scheduler behavior.
	var tr *procmem.Tracer

	// When the clock was at target. Taken after the start, it would put every program
	// the command goes on to exec behind the command by the time that took.
	injectedAt := time.Now()
	if *track {
		_, tr, err = inject.StartFollowingAll(cmd, target, *freeze)
	} else {
		if *freeze {
			_, err = inject.InjectFrozenFollowChild(cmd, target)
		} else {
			_, err = inject.InjectAtTimeFollowChild(cmd, target)
		}
	}
	if err != nil {
		if cmd.Process != nil {
			cmd.Process.Kill() //nolint:errcheck
			cmd.Wait()         //nolint:errcheck
		}
		return startError(err, fmt.Errorf("run: inject: %v", withDoctorHint(err)))
	}
	pid := cmd.Process.Pid
	signals.start(cmd.Process)

	mode := "advancing"
	if *freeze {
		mode = "frozen"
	}
	if *track {
		fmt.Fprintf(info, "epochd: pid %d: clock set to %s (%s, tracking children)\n",
			pid, target.Format(time.RFC3339), mode)
	} else {
		fmt.Fprintf(info, "epochd: pid %d: clock set to %s (%s)\n",
			pid, target.Format(time.RFC3339), mode)
	}

	exitCode := 0
	var ws unix.WaitStatus
	if *track {
		// The tracer, not cmd.Wait, learns how the command ended. A tracee's ptrace
		// stops are reported to every thread of this process that waits for it, and
		// cmd.Wait would take the first one (the command's first fork) for its exit
		// and end the run there.
		var known bool
		var watchErr error
		ws, known, watchErr = runWatchLoop(tr, pid, target, injectedAt, *freeze, info)
		cmd.Process.Release() //nolint:errcheck // the tracer has already reaped it
		if watchErr != nil {
			fmt.Fprintf(stderr, "epochd: watch: %v\n", watchErr)
		}
		if !known {
			return fmt.Errorf("run: lost track of pid %d before it exited", pid)
		}
		exitCode = exitCodeOfStatus(ws)
	} else if waitErr := cmd.Wait(); waitErr != nil {
		code, ok := exitCodeFor(waitErr)
		if !ok {
			return fmt.Errorf("run: wait: %v", waitErr)
		}
		exitCode, ws = code, statusOf(cmd)
	}

	note.done(exitCode == 0)
	if exitCode != 0 {
		signals.exit(exitCode, ws)
	}
	return nil
}

// exitCodeOfStatus is exitCodeFor for a wait status the tracer collected itself.
func exitCodeOfStatus(ws unix.WaitStatus) int {
	switch {
	case ws.Exited():
		return ws.ExitStatus()
	case ws.Signaled():
		return 128 + int(ws.Signal())
	}
	return 1
}

// exitCodeFor maps the error from cmd.Wait to the exit code run should
// propagate. ok is false when waitErr is not a process exit status at all (a
// failure of the wait itself), which the caller should report as an error.
func exitCodeFor(waitErr error) (code int, ok bool) {
	exit, isExit := waitErr.(*exec.ExitError)
	if !isExit {
		return 0, false
	}
	code = exit.ExitCode()
	if code < 0 {
		// Killed by signal — use 128+signum convention.
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), true
		}
		return 1, true
	}
	return code, true
}

// statusOf returns how cmd, which has been waited for, ended.
func statusOf(cmd *exec.Cmd) unix.WaitStatus {
	ws, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
	return unix.WaitStatus(ws)
}

// runPreload is run's --mode=preload path: instead of ptracing the command and
// patching its vDSO, it starts the command with the epochd preload library in
// its environment. No tracer is involved, so --track has nothing to do: every
// descendant that keeps the environment inherits the clock across fork and
// exec on its own. Binaries LD_PRELOAD cannot affect (Go, static) are refused
// up front rather than silently left on real time.
func runPreload(cmdArgs []string, target time.Time, freeze bool, info io.Writer) error {
	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	signals := catchSignals()
	defer signals.stop()

	var h *preload.Handle
	var err error
	if freeze {
		h, err = preload.StartFrozen(cmd, target)
	} else {
		h, err = preload.Start(cmd, target)
	}
	if err != nil {
		if errors.Is(err, preload.ErrNotInterposable) {
			return fmt.Errorf("run: %v\nrun: use --mode=%s for this binary", err, modeVDSO)
		}
		return startError(err, fmt.Errorf("run: preload: %v", err))
	}

	signals.start(cmd.Process)

	clockMode := "advancing"
	if freeze {
		clockMode = "frozen"
	}
	fmt.Fprintf(info, "epochd: pid %d: clock set to %s (%s, preload; children inherit it)\n",
		cmd.Process.Pid, target.Format(time.RFC3339), clockMode)

	exitCode := 0
	if waitErr := cmd.Wait(); waitErr != nil {
		code, ok := exitCodeFor(waitErr)
		if !ok {
			h.Close() //nolint:errcheck
			return fmt.Errorf("run: wait: %v", waitErr)
		}
		exitCode = code
	}
	// Checked once the command has finished: asked earlier it would race the
	// dynamic loader. Zero means the library never loaded into anything, so the
	// command ran on real time and the run proved nothing; say so rather than
	// leave a fake clock that silently did not apply.
	warnIfNeverLoaded(stderr, h, cmdArgs[0])
	// Close before os.Exit below, which would skip a deferred call.
	h.Close() //nolint:errcheck

	if exitCode != 0 {
		signals.exit(exitCode, statusOf(cmd))
	}
	return nil
}

// warnIfNeverLoaded tells the user when nothing the command ran loaded the
// preload library, in which case it saw real time however the clock was set.
func warnIfNeverLoaded(w io.Writer, h *preload.Handle, command string) {
	if h.Attached() != 0 {
		return
	}
	fmt.Fprintf(w, "epochd: warning: the preload library was never loaded by %q, so it ran on real time.\n"+
		"  Likely causes: a static or Go binary behind a wrapper, a scrubbed environment (env -i),\n"+
		"  or a noexec $TMPDIR. Try --mode=%s.\n", command, modeVDSO)
}

// runWatchLoop handles the stops of every process and thread started under tr, which
// must follow threads too (inject.StartFollowingAll): a fork is only reported by a
// traced thread, and a Go program forks from any of its threads.
//
// A forked child needs nothing but resuming: it has a copy of its parent's patched
// memory. A process that execs has lost it, and is injected again before its new
// program runs. effectiveTarget for advancing mode is target.Add(time.Since(injectedAt))
// so the fake clock continues smoothly (and a far-away target is not squeezed through a
// time.Duration).
//
// Runs until the parent process (parentPID) has exited, and returns the status it
// exited with; known is false if the loop ended without seeing that (the parent was
// lost, or waiting failed). The tracer is detached and closed on the way out.
func runWatchLoop(
	tr *procmem.Tracer,
	parentPID int,
	target time.Time,
	injectedAt time.Time,
	frozen bool,
	info io.Writer,
) (parentStatus unix.WaitStatus, known bool, err error) {
	// The threads that are traced and past their first stop.
	seen := map[int]bool{parentPID: true}
	// Those that have been announced, but whose first stop has not been reported. They
	// must be let go as well: the stop is on its way, and with no tracer to swallow it
	// they would stay stopped for good.
	born := map[int]bool{}

	defer func() {
		tids := make([]int, 0, len(seen)+len(born))
		for tid := range seen {
			tids = append(tids, tid)
		}
		for tid := range born {
			tids = append(tids, tid)
		}
		tr.DetachAll(tids) //nolint:errcheck
		if known {
			tr.DetachUnannounced() //nolint:errcheck
		}
		tr.Close() // release the tracer's pinned goroutine and OS thread
	}()

	// Rings when something has stopped. It is used only while a process is paused, as this
	// loop cannot sleep in WaitAny then.
	chld := make(chan os.Signal, 1)
	defer signal.Stop(chld)

	for {
		wait := tr.WaitAny
		if tr.HasPaused() {
			signal.Notify(chld, syscall.SIGCHLD) // before looking, so that nothing is missed
			tr.ContinuePaused()
			wait = tr.WaitAnyNonBlocking
		}
		tid, ws, werr := wait()
		if werr != nil {
			if errors.Is(werr, syscall.ECHILD) {
				return 0, false, nil
			}
			return 0, false, fmt.Errorf("wait: %w", werr)
		}
		if tid == 0 {
			select {
			case <-chld:
			case <-time.After(procmem.PauseInterval):
			}
			continue
		}

		first := !seen[tid] && ws.Stopped() && ws.StopSignal() == syscall.SIGSTOP && tr.IsBirthStop(tid)
		leave := !first && tr.JobControl(tid, ws)
		if ws.Exited() || ws.Signaled() {
			delete(seen, tid)
			delete(born, tid)
			if tid == parentPID {
				return ws, true, nil
			}
			continue
		}
		if leave {
			continue
		}

		event := 0
		if ws.StopSignal() == syscall.SIGTRAP {
			event = (int(ws) >> 16) & 0xFF
		}
		sig := 0
		switch {
		case first:
			// Every new thread and process starts with this stop. It can be reported
			// before the event of the thread that started it.
			seen[tid] = true
			delete(born, tid)

		case event == unix.PTRACE_EVENT_FORK || event == unix.PTRACE_EVENT_VFORK || event == unix.PTRACE_EVENT_CLONE:
			if msg, err := tr.GetEventMsgPID(tid); err == nil {
				child := int(msg) //nolint:gosec // a pid fits in int
				if !seen[child] {
					born[child] = true
				}
				if event != unix.PTRACE_EVENT_CLONE {
					fmt.Fprintf(info, "epochd: fork: pid %d -> child %d\n", procmem.ThreadGroup(tid), child)
				}
			}

		case event == unix.PTRACE_EVENT_EXEC:
			// Whichever thread called exec, the process now has one, whose id is the
			// pid. The id that thread had is gone without an exit being reported.
			if former, err := tr.GetEventMsgPID(tid); err == nil && int(former) != tid { //nolint:gosec // a pid fits in int
				delete(seen, int(former)) //nolint:gosec // a pid fits in int
			}
			seen[tid] = true
			if err := reinject(tr, parentPID, tid, target, injectedAt, frozen); err != nil {
				fmt.Fprintf(stderr, "epochd: exec re-inject pid %d: %v\n", tid, err)
			} else {
				fmt.Fprintf(info, "epochd: exec: re-injected pid %d\n", tid)
			}

		case event == 0:
			sig = int(ws.StopSignal()) // a real signal: pass it on
		}
		tr.ContPID(tid, sig) //nolint:errcheck // it may have been killed meanwhile
	}
}

// reinject puts the clock back into pid, which is stopped having just called exec.
func reinject(tr *procmem.Tracer, parentPID, pid int, target, injectedAt time.Time, frozen bool) error {
	if frozen {
		_, err := inject.ReInjectFrozenAfterExec(tr, parentPID, pid, target)
		return err
	}
	_, err := inject.ReInjectAtTimeAfterExec(tr, parentPID, pid, target.Add(time.Since(injectedAt)))
	return err
}
