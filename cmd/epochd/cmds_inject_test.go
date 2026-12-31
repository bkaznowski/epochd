//go:build linux

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/preload"
)

func captureStdout(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := stdout
	stdout = &buf
	t.Cleanup(func() { stdout = old })
	return &buf
}

func TestInjectAndResetValidateTheirArguments(t *testing.T) {
	captureStderr(t)
	for _, c := range []struct {
		name string
		run  func([]string) error
		args []string
		want string
	}{
		{"inject without a pid", cmdInject, []string{"--time", "2030-01-01T00:00:00Z"}, "--pid is required"},
		{"inject without a time", cmdInject, []string{"--pid", "1"}, "--time is required"},
		{"inject with a bad time", cmdInject, []string{"--pid", "1", "--time", "yesterday"}, "--time"},
		{"inject with an unknown flag", cmdInject, []string{"--nope"}, ""},
		{"inject with a stray word", cmdInject, []string{"--pid", "999999", "--time", "2030-01-01T00:00:00Z", "extra", "--freeze"}, `unexpected argument "extra"`},
		{"reset with a stray word", cmdReset, []string{"--pid", "999999", "extra"}, `unexpected argument "extra"`},
		{"reset without a pid", cmdReset, nil, "--pid is required"},
		{"reset with an unknown flag", cmdReset, []string{"--nope"}, ""},
	} {
		err := c.run(c.args)
		if err == nil {
			t.Errorf("%s: no error", c.name)
		} else if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %q does not mention %q", c.name, err, c.want)
		}
	}
}

func TestInjectAndResetAProcess(t *testing.T) {
	requireTool(t, "sleep")
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sleeper.Process.Kill(); sleeper.Wait() }) //nolint:errcheck
	pid := strconv.Itoa(sleeper.Process.Pid)

	for _, c := range []struct {
		name string
		run  func() error
		want string
	}{
		{"advancing", func() error { return cmdInject([]string{"--pid", pid, "--time", "2031-02-03T04:05:06Z"}) }, "(advancing"},
		{"frozen", func() error { return cmdInject([]string{"--pid", pid, "--time", "2031-02-03T04:05:06Z", "--freeze"}) }, "(frozen"},
		{"reset", func() error { return cmdReset([]string{"--pid", pid}) }, "reset to real time"},
	} {
		out := captureStdout(t)
		if err := c.run(); err != nil {
			if strings.Contains(err.Error(), "not permitted") || strings.Contains(err.Error(), "permission") {
				t.Skipf("no permission to ptrace here: %v", err)
			}
			t.Fatalf("%s: %v", c.name, err)
		}
		if !strings.Contains(out.String(), "pid "+pid) || !strings.Contains(out.String(), c.want) {
			t.Errorf("%s: output %q does not mention the pid and %q", c.name, out.String(), c.want)
		}
	}
	if err := cmdInject([]string{"--pid", "999999", "--time", "2031-02-03T04:05:06Z"}); err == nil {
		t.Error("injecting into a process that does not exist succeeded")
	}
}

// startPreloaded starts a program that runs with the preload library, at year 2030.
func startPreloaded(t *testing.T) (pid int) {
	t.Helper()
	requireTool(t, "sleep")
	cmd := exec.Command("sleep", "300")
	clock, err := preload.Start(cmd, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill() //nolint:errcheck
		cmd.Wait()         //nolint:errcheck
		clock.Close()      //nolint:errcheck
	})
	for deadline := time.Now().Add(30 * time.Second); !preload.Loaded(cmd.Process.Pid); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the library was never loaded")
		}
	}
	return cmd.Process.Pid
}

// The library's clock is out of reach of ptrace, which would shift the time a second time
// and report success.
func TestInjectAndResetRefuseThePreloadLibrary(t *testing.T) {
	pid := startPreloaded(t)
	out := captureStdout(t)
	for name, run := range map[string]func() error{
		"inject": func() error { return cmdInject([]string{"--pid", strconv.Itoa(pid), "--time=2040-01-01T00:00:00Z"}) },
		"inject frozen": func() error {
			return cmdInject([]string{"--pid", strconv.Itoa(pid), "--time=2040-01-01T00:00:00Z", "--freeze"})
		},
		"reset": func() error { return cmdReset([]string{"--pid", strconv.Itoa(pid)}) },
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "preload library") {
			t.Errorf("%s: %v, want an error about the preload library", name, err)
		}
	}
	if out.Len() > 0 {
		t.Errorf("printed %q", out)
	}
	if _, err := inject.Adopt(pid); !errors.Is(err, inject.ErrNotInjected) {
		t.Errorf("the process was changed all the same: %v", err)
	}
}

func TestDockerReportsAProcessWithThePreloadLibrary(t *testing.T) {
	needRoot(t)
	preloaded, plain := startPreloaded(t), startSleeper(t)
	containerOf(t, preloaded, plain)
	captureStdout(t)
	for _, args := range [][]string{
		{"docker", "set", "web", "--time=2040-06-01T00:00:00Z"},
		{"docker", "reset", "web"},
	} {
		err := run(args)
		if err == nil || !strings.Contains(err.Error(), "preload library") || !strings.Contains(err.Error(), strconv.Itoa(preloaded)) {
			t.Errorf("%v: %v, want an error about the preload library of pid %d", args, err, preloaded)
		}
		if _, err := inject.Adopt(preloaded); !errors.Is(err, inject.ErrNotInjected) {
			t.Errorf("%v: the process was changed all the same: %v", args, err)
		}
		// It does not keep epochd from the others.
		if _, err := inject.Adopt(plain); (err == nil) != (args[1] == "set") {
			t.Errorf("%v: the other process: %v", args, err)
		}
	}
}

// Run from a shell that is itself under run --mode=preload, the command must not get that
// clock on top of its own.
func TestRunDropsAnInheritedPreloadLibrary(t *testing.T) {
	requireTool(t, "sh")
	outer, err := preload.New(time.Now().AddDate(3, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { outer.Close() }) //nolint:errcheck
	for _, kv := range outer.Env([]string{}) {
		name, value, _ := strings.Cut(kv, "=")
		t.Setenv(name, value)
	}
	captureStderr(t)
	for _, flags := range [][]string{nil, {"--track"}, {"--freeze"}} {
		out := filepath.Join(t.TempDir(), "year")
		args := append([]string{"run", "--time=2040-06-01T00:00:00Z"}, flags...)
		if err := run(append(args, "--", "sh", "-c", `echo "got $LD_PRELOAD $EPOCHD_STATE_FILE" > "$0"`, out)); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(out); err != nil || !strings.HasPrefix(string(b), "got ") || strings.Contains(string(b), "epochd") {
			t.Errorf("%v: the command got the library: %q, %v", flags, b, err)
		}
	}
}

// A second tracer gets the same error as one that is not permitted to trace at all.
// Looking for what forbids it would lead nowhere.
func TestInjectSaysWhoTracesTheProcess(t *testing.T) {
	requireTool(t, "sh")
	dir := t.TempDir()
	tracer := exec.Command(buildEpochd(t), "run", "--quiet", "--track", "--time=2030-01-01T00:00:00Z", "--",
		"sh", "-c", "echo $$ > log; exec sleep 300")
	tracer.Dir = dir
	tracer.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	start(t, tracer)
	pid := awaitLines(t, dir, 1)
	want := fmt.Sprintf("pid %s is already traced by pid %d (epochd)", pid, tracer.Process.Pid)
	for name, run := range map[string]func() error{
		"inject": func() error { return cmdInject([]string{"--pid", pid, "--time=2040-01-01T00:00:00Z"}) },
		"reset":  func() error { return cmdReset([]string{"--pid", pid}) },
	} {
		err := run()
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "doctor") {
			t.Errorf("%s: %v\nwant it to say %q, and nothing about doctor", name, err, want)
		}
	}
	// With nobody tracing it, it is the machine.
	if err := explainTraced(os.Getpid(), syscall.EPERM); err != syscall.EPERM {
		t.Errorf("an untraced process: %v, want the error unchanged", err)
	}
}

// scan --at takes a date alone, so people try that here too.
func TestTimeFlagSaysWhatItTakes(t *testing.T) {
	for command, args := range map[string][]string{
		"run":        {"run", "--", "true"},
		"inject":     {"inject", "--pid=1"},
		"docker set": {"docker", "set", "web"},
		"create":     {"create", "--namespace=ns", "--selector=app=web"},
		"update":     {"update", "abc"},
	} {
		at := len(strings.Fields(command)) // before run's --
		args = append(append(append([]string{}, args[:at]...), "--time=2030-01-31"), args[at:]...)
		mustFail(t, args, command+`: --time: "2030-01-31" is not a date and time in RFC 3339, such as 2030-01-31T12:00:00Z`)
	}
}
