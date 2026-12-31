//go:build linux

package inject

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// TestInjectHelperSeccomp has a filter that answers an mmap of executable memory with a
// SIGSYS, and a handler for that. It prints each SIGSYS it gets.
func TestInjectHelperSeccomp(t *testing.T) {
	if os.Getenv(helperEnv) != "seccomp" {
		t.Skip()
	}
	sigsys := make(chan os.Signal, 1)
	signal.Notify(sigsys, unix.SIGSYS)
	const number, arg2 = 0, 16 + 2*8 // where seccomp_data has them
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: number},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: syscall.SYS_MMAP, Jf: 3},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: arg2},
		{Code: unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K, K: unix.PROT_EXEC, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_TRAP},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	// For every thread, as the injection uses the first one.
	if _, _, e := syscall.AllThreadsSyscall(syscall.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0); e != 0 {
		os.Stdout.WriteString("cannot: " + e.Error() + "\n") //nolint:errcheck
		return
	}
	if _, _, e := syscall.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog))); e != 0 {
		os.Stdout.WriteString("cannot: " + e.Error() + "\n") //nolint:errcheck
		return
	}
	os.Stdout.WriteString("ready\n") //nolint:errcheck
	for {
		<-sigsys
		os.Stdout.WriteString("got SIGSYS\n") //nolint:errcheck
	}
}

// The filter's SIGSYS for the mmap of the injection is not for the program: the injection
// fails, and the program goes on with the handler it had.
func TestInjectIntoAProgramWhoseSeccompFilterRefusesIt(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestInjectHelperSeccomp$", "-test.v")
	cmd.Env = append(os.Environ(), helperEnv+"=seccomp")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	watchdog := time.AfterFunc(30*time.Second, func() { cmd.Process.Kill() })
	defer watchdog.Stop()
	lines := bufio.NewScanner(out)
	for lines.Scan() && lines.Text() != "ready" {
		if why, ok := strings.CutPrefix(lines.Text(), "cannot: "); ok {
			t.Skip("no seccomp here:", why)
		}
	}

	pid := cmd.Process.Pid
	_, err = InjectAtTime(pid, time.Now().Add(24*time.Hour))
	if errors.Is(err, unix.EPERM) {
		t.Skipf("ptrace not permitted here: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "seccomp") {
		t.Errorf("InjectAtTime = %v, want an error that blames the seccomp filter", err)
	}
	// The next SIGSYS that it hears of is this one.
	if err := unix.Kill(pid, unix.SIGSYS); err != nil {
		t.Fatal(err)
	}
	if !lines.Scan() || lines.Text() != "got SIGSYS" {
		t.Fatalf("the program printed %q, want that it got the signal; it ended with: %v", lines.Text(), cmd.Wait())
	}
}
