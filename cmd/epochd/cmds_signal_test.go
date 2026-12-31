//go:build linux

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// buildEpochd builds the real program, for what depends on its process: signals, its
// terminal and its exit status.
func buildEpochd(t *testing.T) string {
	t.Helper()
	requireTool(t, "go")
	bin := filepath.Join(t.TempDir(), "epochd")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

// runModes are the ways run can start a command, which differ in how they wait for it.
var runModes = map[string][]string{
	"default": nil,
	"track":   {"--track"},
	"preload": {"--mode=preload"},
}

// startOnTerminal starts cmd on a new terminal, in its foreground as a shell would, and
// returns the other end, where a key press is a write.
func startOnTerminal(t *testing.T, cmd *exec.Cmd) (keys *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { master.Close() }) //nolint:errcheck
	raw, err := master.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if ctlErr := raw.Control(func(fd uintptr) {
		if err = unix.IoctlSetPointerInt(int(fd), unix.TIOCSPTLCK, 0); err == nil {
			n, err = unix.IoctlGetInt(int(fd), unix.TIOCGPTN)
		}
	}); ctlErr != nil || err != nil {
		t.Fatal(ctlErr, err)
	}
	tty, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close() //nolint:errcheck
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	start(t, cmd)
	go io.Copy(io.Discard, master) //nolint:errcheck // so that the terminal never fills up
	return master
}

// resize gives the terminal another height, which must not be the one it has.
func resize(t *testing.T, terminal *os.File, rows uint16) {
	t.Helper()
	raw, err := terminal.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if ctlErr := raw.Control(func(fd uintptr) {
		err = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: 80})
	}); ctlErr != nil || err != nil {
		t.Fatal(ctlErr, err)
	}
}

// start starts cmd, and kills what is left of its session when the test ends.
func start(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	heedKeys()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) //nolint:errcheck // usually gone
		cmd.Wait()                                      //nolint:errcheck // an error if waitExit has done so
	})
}

// heedKeys has the programs that the tests start get the signals of Ctrl-C and Ctrl-\, also
// if the tests were started to ignore them, as what a script runs in the background is. A
// program inherits that, and a shell cannot trap such a signal then.
//
// It is never undone, as signal.Ignored does not tell a second time.
var heedKeys = sync.OnceFunc(func() {
	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGQUIT} {
		if signal.Ignored(sig) {
			// A signal that is caught is back to its default after an exec.
			signal.Notify(make(chan os.Signal, 1), sig)
		}
	}
})

// signalLogger is a shell script that notes in the file log each signal it gets, and
// ends with status 7 once there is a file called stop.
const signalLogger = `
trap 'echo INT >> log' INT
trap 'echo QUIT >> log' QUIT
trap 'echo USR1 >> log' USR1
trap 'echo WINCH >> log' WINCH
echo ready >> log
while [ ! -e stop ]; do sleep 0.02; done
echo end >> log
exit 7
`

// awaitLines waits until the file log in dir has n lines, and returns them.
func awaitLines(t *testing.T, dir string, n int) string {
	t.Helper()
	var b []byte
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		b, _ = os.ReadFile(filepath.Join(dir, "log"))
		if bytes.Count(b, []byte("\n")) >= n {
			return strings.Join(strings.Fields(string(b)), " ")
		}
	}
	t.Fatalf("the command noted %q; want %d lines", b, n)
	return ""
}

// waitExit waits for cmd, and fails if it does not end.
func waitExit(t *testing.T, cmd *exec.Cmd) syscall.WaitStatus {
	t.Helper()
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }() //nolint:errcheck // the status is in ProcessState
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) //nolint:errcheck
		<-done                                          // the cleanup must not wait at the same time
		t.Fatal("epochd did not end")
	}
	return cmd.ProcessState.Sys().(syscall.WaitStatus)
}

// Ctrl-C, Ctrl-\ and a new window size reach the command from the terminal itself. epochd must neither relay
// them as well, nor end before a command that handles them.
func TestRunLeavesTerminalKeysToTheCommand(t *testing.T) {
	requireTool(t, "sh")
	bin := buildEpochd(t)
	for mode, flags := range runModes {
		for _, redirected := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/redirected=%v", mode, redirected), func(t *testing.T) {
				dir := t.TempDir()
				script := signalLogger
				args := append([]string{"run", "--time=2030-01-01T00:00:00Z"}, flags...)
				cmd := exec.Command(bin, append(args, "--", "sh", "-c", script)...)
				if redirected { // standard input does not tell whether there is a terminal
					cmd = exec.Command("sh", append([]string{"-c", `exec "$@" < /dev/null`, "sh"}, cmd.Args...)...)
				}
				cmd.Dir = dir
				keys := startOnTerminal(t, cmd)
				awaitLines(t, dir, 1)
				want, lines := "ready", 1
				for i := range 5 {
					for _, key := range []struct{ press, name string }{{"\x03", "INT"}, {"\x1c", "QUIT"}, {"", "WINCH"}} {
						if key.press == "" {
							resize(t, keys, uint16(50+i)) //nolint:gosec // small
						} else if _, err := io.WriteString(keys, key.press); err != nil {
							t.Fatal(err)
						}
						awaitLines(t, dir, lines+1)
						if key.name == "WINCH" {
							// The shell can take two that come together for one, so
							// send one to epochd alone, to see whether it relays it.
							if err := cmd.Process.Signal(syscall.SIGWINCH); err != nil {
								t.Fatal(err)
							}
						}
						// epochd relays signals in order, so if it relayed the key too,
						// that is noted before this one.
						if err := cmd.Process.Signal(syscall.SIGUSR1); err != nil {
							t.Fatalf("epochd is gone: %v", err)
						}
						lines += 2
						want += " " + key.name + " USR1"
						if got := awaitLines(t, dir, lines); got != want {
							t.Fatalf("the command noted %q, want %q", got, want)
						}
					}
				}
				if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if ws := waitExit(t, cmd); ws.ExitStatus() != 7 {
					t.Errorf("epochd ended with status %#x, want exit status 7", ws)
				}
				if got := awaitLines(t, dir, lines+1); got != want+" end" {
					t.Errorf("the command noted %q, want %q", got, want+" end")
				}
			})
		}
	}
}

// A shell stops the script it runs if Ctrl-C ended a program in it, which it learns from
// the way the program ended.
func TestRunEndsByCtrlCIfTheCommandDoes(t *testing.T) {
	requireTool(t, "sleep")
	bin := buildEpochd(t)
	for mode, flags := range runModes {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			args := append([]string{"run", "--time=2030-01-01T00:00:00Z"}, flags...)
			cmd := exec.Command(bin, append(args, "--", "sh", "-c", "echo $$ > log; exec sleep 100")...)
			cmd.Dir = dir
			tmp := t.TempDir()
			cmd.Env = append(os.Environ(), "TMPDIR="+tmp)
			keys := startOnTerminal(t, cmd)
			pid := awaitLines(t, dir, 1)
			if _, err := io.WriteString(keys, "\x03"); err != nil {
				t.Fatal(err)
			}
			if ws := waitExit(t, cmd); !ws.Signaled() || ws.Signal() != syscall.SIGINT {
				t.Errorf("epochd ended with status %#x, want it to end by SIGINT", ws)
			}
			if _, err := os.Stat("/proc/" + pid); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the command is still there: %v", err)
			}
			if left, _ := filepath.Glob(filepath.Join(tmp, "*")); len(left) > 0 {
				t.Errorf("left behind %v", left)
			}
		})
	}
}

// Without a terminal, epochd is all that gets the signal. /dev/null is no terminal, and
// is what a container or a service has for standard input.
//
// SIGWINCH is how the httpd image has `docker stop` end it.
func TestRunRelaysSignalsWithoutATerminal(t *testing.T) {
	requireTool(t, "sh")
	bin := buildEpochd(t)
	for mode, flags := range runModes {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			args := append([]string{"run", "--time=2030-01-01T00:00:00Z"}, flags...)
			cmd := exec.Command(bin, append(args, "--", "sh", "-c", signalLogger)...)
			cmd.Dir = dir
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			start(t, cmd) // a nil Stdin is /dev/null
			awaitLines(t, dir, 1)
			for i, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGWINCH, syscall.SIGUSR1} {
				if err := cmd.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
				awaitLines(t, dir, 2+i)
			}
			if got, want := awaitLines(t, dir, 4), "ready INT WINCH USR1"; got != want {
				t.Errorf("the command noted %q, want %q", got, want)
			}
			if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if ws := waitExit(t, cmd); ws.ExitStatus() != 7 {
				t.Errorf("epochd ended with status %#x, want exit status 7", ws)
			}
		})
	}
}

// A program started with nohup, or in the background of a script, ignores some signals,
// and passes that on to those it starts. epochd in between must not change it.
func TestRunKeepsIgnoredSignalsIgnored(t *testing.T) {
	requireTool(t, "sh")
	bin := buildEpochd(t)
	for mode, flags := range runModes {
		t.Run(mode, func(t *testing.T) {
			args := append([]string{"-c", `trap "" HUP INT; exec "$@"`, "sh", bin, "run", "--quiet", "--time=2030-01-01T00:00:00Z"}, flags...)
			args = append(args, "--", "sh", "-c", "kill -HUP $$; kill -INT $$; echo survived")
			out, err := exec.Command("sh", args...).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != "survived" {
				t.Errorf("the command printed %q, %v; want it to survive", out, err)
			}
		})
	}
}

// A script can only tell a command that never ran from one that failed by the status,
// for which shells, env and timeout use 126 and 127.
func TestRunExitStatusIfTheCommandCannotStart(t *testing.T) {
	bin := buildEpochd(t)
	notExecutable := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(notExecutable, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{modeVDSO, modePreload} {
		for command, want := range map[string]int{
			"/no/such/program":     127,
			"no-such-program-here": 127,
			notExecutable:          126,
		} {
			cmd := exec.Command(bin, "run", "--mode="+mode, "--time=2030-01-01T00:00:00Z", "--", command)
			out, _ := cmd.CombinedOutput()
			if got := cmd.ProcessState.ExitCode(); got != want {
				t.Errorf("%s: %s: exit status %d, want %d\n%s", mode, command, got, want, out)
			}
			if bytes.Contains(out, []byte("ptrace")) || !bytes.HasPrefix(out, []byte("epochd: run: ")) {
				t.Errorf("%s: %s: the message should be about the command, not ptrace: %s", mode, command, out)
			}
		}
	}
}

// unreadPipe returns the end to write to of a pipe that nobody reads any more, as head
// leaves it.
func unreadPipe(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()                       //nolint:errcheck
	t.Cleanup(func() { w.Close() }) //nolint:errcheck
	return w
}

// In `epochd run ... 2>&1 | head`, epochd's own messages must not end it when head has
// gone: the command would be left with nobody to resume it, or on real time.
func TestRunOutlivesTheReaderOfItsMessages(t *testing.T) {
	requireTool(t, "sh")
	requireTool(t, "date")
	bin := buildEpochd(t)
	// The status shows that SIGPIPE ends the programs run starts, as it does without
	// epochd: 141 is 128 and the signal.
	const script = `for i in 1 2 3 4 5; do date -u +%Y >> log; done
sh -c 'kill -PIPE $$'; echo $? >> log
exit 7`
	for mode, flags := range runModes {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			// Without --track, only the command itself is faked, and not date.
			year := "2030"
			if mode == "default" {
				year = time.Now().UTC().Format("2006")
			}
			args := append([]string{"run", "--time=2030-06-01T00:00:00Z"}, flags...)
			cmd := exec.Command(bin, append(args, "--", "sh", "-c", script)...)
			cmd.Dir = dir
			cmd.Stderr = unreadPipe(t)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			start(t, cmd)
			if ws := waitExit(t, cmd); ws.ExitStatus() != 7 {
				t.Errorf("epochd ended with status %#x, want exit status 7", ws)
			}
			if got, want := awaitLines(t, dir, 6), strings.Repeat(year+" ", 5)+"141"; got != want {
				t.Errorf("the command noted %q, want %q", got, want)
			}
		})
	}
}

// Whoever closed the pipe has seen enough, so a command that only prints ends without a
// word, as other programs do.
func TestPrintingCommandsEndQuietlyOnAClosedPipe(t *testing.T) {
	bin := buildEpochd(t)
	_, url := startFake(t)
	for _, args := range [][]string{{"help"}, {"version"}, {"list", "--url=" + url}} {
		var errOut bytes.Buffer
		cmd := exec.Command(bin, args...)
		cmd.Stdout, cmd.Stderr = unreadPipe(t), &errOut
		cmd.Run() //nolint:errcheck // the status is in ProcessState
		if ws := cmd.ProcessState.Sys().(syscall.WaitStatus); !ws.Signaled() || ws.Signal() != syscall.SIGPIPE || errOut.Len() > 0 {
			t.Errorf("%v: status %#x, want it to end by SIGPIPE; printed %q", args, ws, errOut.String())
		}
	}
}

func TestHelpFlagIsNoError(t *testing.T) {
	bin := buildEpochd(t)
	for _, args := range [][]string{{"run", "-h"}, {"docker", "set", "--help"}, {"get", "-h"}, {"doctor", "-h"}} {
		out, err := exec.Command(bin, args...).CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte("Usage of ")) || bytes.Contains(out, []byte("epochd: ")) {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
	}
}
