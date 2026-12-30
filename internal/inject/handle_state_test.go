//go:build linux

package inject

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/bkaznowski/epochd/internal/procmem"
	"github.com/bkaznowski/epochd/internal/trampoline"
	"github.com/bkaznowski/epochd/internal/vdso"
)

// These tests are about processes that are not in the state in which a Handle left them.

// withOtherBuild runs f as another version of epochd, with other code in the trampoline.
func withOtherBuild(t *testing.T, f func()) {
	t.Helper()
	ours := trampoline.Payload
	defer func() { trampoline.Payload = ours }()
	theirs := bytes.Clone(ours)
	theirs[trampoline.GettimeofdayEntryOffset-1] ^= 1 // padding, which nothing runs
	trampoline.Payload = theirs
	f()
}

// A process hooked by another version gets this one's hooks on top. Taking those out must
// give the process the real time, and not the other version's fake one.
func TestUninstallAfterAnotherBuildHookedTheProcess(t *testing.T) {
	cmd, sc := startBusyClockChild(t)
	pid := cmd.Process.Pid
	withOtherBuild(t, func() { injectOrSkip(t, pid, time.Now().Add(1000*time.Hour)) })
	if _, err := Adopt(pid); !errors.Is(err, ErrNotInjected) {
		t.Fatalf("Adopt = %v, want ErrNotInjected: this must look like another version", err)
	}

	h := injectOrSkip(t, pid, time.Now().Add(24*time.Hour))
	awaitTimestampNear(t, sc, time.Now().Add(24*time.Hour), 10*time.Minute)
	if err := h.Uninstall(); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	assertVDSOPristine(t, pid)
	awaitTimestampNear(t, sc, time.Now(), 10*time.Minute)
}

// An injector that was killed halfway leaves some functions hooked and others not.
func TestUninstallAfterAPartialInjection(t *testing.T) {
	cmd, _ := startBusyClockChild(t)
	pid := cmd.Process.Pid
	first := injectOrSkip(t, pid, time.Now().Add(24*time.Hour))
	restoreEntry(t, pid, first.patched[1])

	h := injectOrSkip(t, pid, time.Now().Add(48*time.Hour))
	if err := h.Uninstall(); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	assertVDSOPristine(t, pid)
}

// restoreEntry takes the hook out of one function only.
func restoreEntry(t *testing.T, pid int, ph patchedHook) {
	t.Helper()
	tr := procmem.NewTracer()
	defer tr.Close()
	if err := tr.Seize(pid); err != nil {
		t.Fatal(err)
	}
	if err := tr.PokeText(ph.addr, ph.orig[:]); err != nil {
		t.Fatal(err)
	}
	if err := tr.Detach(); err != nil {
		t.Fatal(err)
	}
}

// The kernel's own code can start with a jump too, but to somewhere else in the vDSO.
func TestAJumpInsideTheVDSOIsNotAHook(t *testing.T) {
	info := &vdso.VDSOInfo{Start: 0x7f0000000000, End: 0x7f0000002000}
	entry := info.Start + 0x1000
	for to, want := range map[uintptr]bool{
		info.Start:           false,
		info.End - 4:         false,
		info.End:             true,
		info.Start - 0x10000: true,
	} {
		jump, err := encodeJump(entry, to, [hookLen]byte{})
		if err != nil {
			t.Fatal(err)
		}
		if got := isHook(info, entry, jump); got != want {
			t.Errorf("isHook for a jump from %#x to %#x = %v, want %v", entry, to, got, want)
		}
	}
}

// After exec there is nothing to uninstall, and the new program must be left alone.
func TestUninstallAfterExec(t *testing.T) {
	cmd := exec.Command("sh", "-c", "read x; exec sleep 60")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	pid := cmd.Process.Pid
	awaitExe(t, pid, func(name string) bool { return name == "sh" })
	h := injectOrSkip(t, pid, time.Now().Add(time.Hour))

	fmt.Fprintln(in) //nolint:errcheck
	awaitExe(t, pid, func(name string) bool { return name == "sleep" })
	if err := h.Verify(); !errors.Is(err, ErrHooksLost) {
		t.Fatalf("Verify after exec = %v, want ErrHooksLost", err)
	}
	if err := h.Uninstall(); err != nil {
		t.Errorf("Uninstall after exec = %v, want nil: there is nothing to remove", err)
	}
	if err := h.SetTime(time.Now()); !errors.Is(err, ErrUninstalled) {
		t.Errorf("SetTime after Uninstall = %v, want ErrUninstalled", err)
	}
	assertVDSOPristine(t, pid)
	requireAlive(t, pid, "being uninstalled")
}

// awaitExe waits until the name of pid's program is one that done accepts.
func awaitExe(t *testing.T, pid int, done func(name string) bool) {
	t.Helper()
	var name []byte
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		name, _ = os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
		if done(strings.TrimSpace(string(name))) {
			return
		}
	}
	t.Fatalf("process %d is still running %q", pid, name)
}

// A process that was killed has exited, whether or not its parent has collected it, and
// uninstalling must not take its exit away from the parent.
func TestUninstallOfAZombie(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	pid := cmd.Process.Pid
	awaitExe(t, pid, func(name string) bool { return name == "sleep" })
	h := injectOrSkip(t, pid, time.Now().Add(time.Hour))
	cmd.Process.Kill() //nolint:errcheck
	for deadline := time.Now().Add(20 * time.Second); procState(pid) != "Z"; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the process did not die")
		}
	}
	if err := h.Uninstall(); err != nil {
		t.Errorf("Uninstall = %v, want nil: the process has exited", err)
	}
	err := cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != unix.SIGKILL {
		t.Errorf("cmd.Wait = %v, want an exit by SIGKILL", err)
	}
}

// Uninstall through one Handle leaves the page there, but another Handle must not take
// that for hooks that work.
func TestSecondHandleNoticesAnUninstall(t *testing.T) {
	cmd, sc := startBusyClockChild(t)
	pid := cmd.Process.Pid
	a := injectOrSkip(t, pid, time.Now().Add(24*time.Hour))
	b, err := Adopt(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Verify(); err != nil {
		t.Fatalf("Verify while hooked: %v", err)
	}
	if err := a.Uninstall(); err != nil {
		t.Fatal(err)
	}
	if err := b.Verify(); !errors.Is(err, ErrHooksLost) {
		t.Errorf("Verify after the other Handle's Uninstall = %v, want ErrHooksLost", err)
	}
	if err := b.SetTime(time.Now().Add(96 * time.Hour)); !errors.Is(err, ErrHooksLost) {
		t.Errorf("SetTime after the other Handle's Uninstall = %v, want ErrHooksLost", err)
	}
	if err := b.Uninstall(); err != nil {
		t.Errorf("Uninstall after the other Handle's = %v, want nil", err)
	}
	assertVDSOPristine(t, pid)
	awaitTimestampNear(t, sc, time.Now(), 10*time.Minute)
}

const targetEnv = "EPOCHD_INJECT_TARGET"

// TestInjectHelperOnAFakeClock changes another process's clock while it is on a fake clock
// itself. It prints one line for each step.
func TestInjectHelperOnAFakeClock(t *testing.T) {
	pid, err := strconv.Atoi(os.Getenv(targetEnv))
	if err != nil {
		t.Skip()
	}
	fmt.Println("ready")
	bufio.NewReader(os.Stdin).ReadString('\n') //nolint:errcheck // until this process is hooked
	fmt.Println("year", time.Now().UTC().Year())
	h, err := Adopt(pid)
	fmt.Println("adopt", err)
	if err != nil {
		return
	}
	fmt.Println("set", h.SetTime(time.Unix(4e9, 0)))
	fmt.Println("uninstall failed:", h.Uninstall() != nil)
}

// A program on a fake clock can fake another's, and the target must get the time it was
// asked for. The program cannot take the hooks out, as it does not have a vDSO to copy from
// that is as the kernel made it. It must say so, and not claim that it did.
func TestInjectorOnAFakeClock(t *testing.T) {
	target, sc := startBusyClockChild(t)
	pid := target.Process.Pid
	injectOrSkip(t, pid, time.Now().Add(24*time.Hour))

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestInjectHelperOnAFakeClock$", "-test.v")
	cmd.Env = append(os.Environ(), targetEnv+"="+strconv.Itoa(pid))
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	lines := bufio.NewScanner(out)
	for lines.Scan() && lines.Text() != "ready" {
	}
	injectOrSkip(t, cmd.Process.Pid, time.Date(2070, 6, 1, 0, 0, 0, 0, time.UTC))
	fmt.Fprintln(in) //nolint:errcheck

	for _, want := range []string{"year 2070", "adopt <nil>", "set <nil>", "uninstall failed: true"} {
		if !lines.Scan() || lines.Text() != want {
			t.Fatalf("the program on a fake clock printed %q, want %q", lines.Text(), want)
		}
	}
	awaitTimestampNear(t, sc, time.Unix(4e9, 0), 10*time.Minute)
}
