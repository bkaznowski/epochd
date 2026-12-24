//go:build linux

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/bkaznowski/epochd/pkg/inject"
	"github.com/bkaznowski/epochd/pkg/preload"
	"github.com/bkaznowski/epochd/pkg/procmem"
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

// withDoctorHint points at faketimectl doctor when err looks like ptrace being refused.
func withDoctorHint(err error) error {
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		return fmt.Errorf("%w\n  (ptrace seems not to be permitted here; run faketimectl doctor to see why)", err)
	}
	return err
}

// forwardedSignals are relayed to the command run starts. Without this the
// signal would stop faketimectl and leave the command running: `docker stop`
// sends SIGTERM to PID 1, and faketimectl is PID 1 when it is a container's entry
// point.
var forwardedSignals = []os.Signal{syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2}

// forwardSignals starts relaying signals to the command once it is running, and
// returns a function that stops. Call it before starting the command so that a
// signal arriving in between is held, not lost.
//
// SIGINT is relayed only when stdin is not a terminal. From a terminal, Ctrl-C
// already reaches the command (it is in the same foreground process group), and
// relaying it too would deliver it twice, which many programs read as "force
// quit". Without a terminal nothing else delivers it.
func forwardSignals() (start func(p *os.Process), stop func()) {
	sigs := []os.Signal{}
	sigs = append(sigs, forwardedSignals...)
	if fi, err := os.Stdin.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		sigs = append(sigs, os.Interrupt)
	}
	ch := make(chan os.Signal, 16)
	signal.Notify(ch, sigs...)
	done := make(chan struct{})
	start = func(p *os.Process) {
		go func() {
			for {
				select {
				case sig := <-ch:
					p.Signal(sig) //nolint:errcheck // the command may already have exited
				case <-done:
					return
				}
			}
		}()
	}
	var once sync.Once
	stop = func() {
		once.Do(func() {
			signal.Stop(ch)
			close(done)
		})
	}
	return start, stop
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
		return fmt.Errorf("run: a command is required\nusage: faketimectl run --time=RFC3339 [--freeze] [--track] [--mode=vdso|preload] [--] COMMAND [ARGS]")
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
	target, err := time.Parse(time.RFC3339, *timeStr)
	if err != nil {
		return fmt.Errorf("run: --time: %v", err)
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

	startForwarding, stopForwarding := forwardSignals()
	defer stopForwarding()

	// cmd.Start() is not called here: the inject.*FollowChild* functions
	// below start cmd themselves, on the Tracer's own pinned OS thread. The
	// fork (which performs PTRACE_TRACEME) must happen on that same thread as
	// the ptrace requests that follow it, or they intermittently fail with
	// ESRCH depending on Go scheduler behavior.
	var tr *procmem.Tracer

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
		return fmt.Errorf("run: inject: %v", withDoctorHint(err))
	}
	pid := cmd.Process.Pid
	startForwarding(cmd.Process)

	mode := "advancing"
	if *freeze {
		mode = "frozen"
	}
	if *track {
		fmt.Fprintf(info, "faketimectl: pid %d: clock set to %s (%s, tracking children)\n",
			pid, target.Format(time.RFC3339), mode)
	} else {
		fmt.Fprintf(info, "faketimectl: pid %d: clock set to %s (%s)\n",
			pid, target.Format(time.RFC3339), mode)
	}

	exitCode := 0
	if *track {
		// The tracer, not cmd.Wait, learns how the command ended. A tracee's ptrace
		// stops are reported to every thread of this process that waits for it, and
		// cmd.Wait would take the first one (the command's first fork) for its exit
		// and end the run there. injectedAt records the moment of injection, so that
		// re-injections after exec() use the correct effective fake time rather than
		// the original snapshot.
		ws, known, watchErr := runWatchLoop(tr, pid, target, time.Now(), *freeze, info)
		cmd.Process.Release() //nolint:errcheck // the tracer has already reaped it
		if watchErr != nil {
			fmt.Fprintf(stderr, "faketimectl: watch: %v\n", watchErr)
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
		exitCode = code
	}

	note.done(exitCode == 0)
	if exitCode != 0 {
		stopForwarding()
		exitFunc(exitCode)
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

	startForwarding, stopForwarding := forwardSignals()
	defer stopForwarding()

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
		return fmt.Errorf("run: preload: %v", err)
	}

	startForwarding(cmd.Process)

	clockMode := "advancing"
	if freeze {
		clockMode = "frozen"
	}
	fmt.Fprintf(info, "faketimectl: pid %d: clock set to %s (%s, preload; children inherit it)\n",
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
		stopForwarding()
		exitFunc(exitCode)
	}
	return nil
}

// warnIfNeverLoaded tells the user when nothing the command ran loaded the
// preload library, in which case it saw real time however the clock was set.
func warnIfNeverLoaded(w io.Writer, h *preload.Handle, command string) {
	if h.Attached() != 0 {
		return
	}
	fmt.Fprintf(w, "faketimectl: warning: the preload library was never loaded by %q, so it ran on real time.\n"+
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

	for {
		tid, ws, werr := tr.WaitAny()
		if werr != nil {
			if errors.Is(werr, syscall.ECHILD) {
				return 0, false, nil
			}
			return 0, false, fmt.Errorf("wait: %w", werr)
		}

		if ws.Exited() || ws.Signaled() {
			delete(seen, tid)
			delete(born, tid)
			if tid == parentPID {
				return ws, true, nil
			}
			continue
		}
		if !ws.Stopped() {
			continue
		}

		event := 0
		if ws.StopSignal() == syscall.SIGTRAP {
			event = (int(ws) >> 16) & 0xFF
		}
		sig := 0
		switch {
		case !seen[tid] && ws.StopSignal() == syscall.SIGSTOP:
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
					fmt.Fprintf(info, "faketimectl: fork: pid %d -> child %d\n", procmem.ThreadGroup(tid), child)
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
				fmt.Fprintf(stderr, "faketimectl: exec re-inject pid %d: %v\n", tid, err)
			} else {
				fmt.Fprintf(info, "faketimectl: exec: re-injected pid %d\n", tid)
			}

		case ws.StopSignal() != syscall.SIGTRAP:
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
