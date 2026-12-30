//go:build linux

package main

import (
	"bytes"
	"os/exec"
	"strconv"
	"strings"
	"testing"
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
