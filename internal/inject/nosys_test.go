//go:build linux && (amd64 || arm64)

package inject

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/bkaznowski/epochd/internal/ptracetest"
)

// Some sandboxes answer process_vm_readv and process_vm_writev with ENOSYS. The clock has to
// work there. The test runs itself again behind a filter that does the same.
func TestWithoutProcessVMCalls(t *testing.T) {
	const helper = "EPOCHD_INJECT_NO_PROCESS_VM"
	if os.Getenv(helper) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWithoutProcessVMCalls$", "-test.v")
		cmd.Env = append(os.Environ(), helper+"=1")
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), "--- SKIP") {
			t.Skip("see above")
		}
		return
	}
	refuseProcessVM(t)

	target := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	date := exec.Command("date", "+%Y")
	date.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	var out strings.Builder
	date.Stdout = &out
	_, err := InjectAtTimeFollowChild(date, target)
	ptracetest.Check(t, err)
	if err := date.Wait(); err != nil || strings.TrimSpace(out.String()) != "2030" {
		t.Errorf("the program saw %q (%v), want 2030", out.String(), err)
	}

	// Moving the clock of a program that runs.
	sleep := exec.Command("sleep", "60")
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	defer sleep.Wait()         //nolint:errcheck
	defer sleep.Process.Kill() //nolint:errcheck
	h, err := InjectAtTime(sleep.Process.Pid, target)
	ptracetest.Check(t, err)
	if err := h.SetTime(target.AddDate(10, 0, 0)); err != nil {
		t.Errorf("SetTime: %v", err)
	}
	if err := h.Uninstall(); err != nil {
		t.Errorf("Uninstall: %v", err)
	}
}

func refuseProcessVM(t *testing.T) {
	t.Helper()
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS}, // the number of the call
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 1, K: unix.SYS_PROCESS_VM_READV},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 1, K: unix.SYS_PROCESS_VM_WRITEV},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	runtime.LockOSThread() // until the process ends. The filter goes to all of its threads, with this
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		t.Skipf("no_new_privs: %v", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog))); errno != 0 {
		t.Skipf("seccomp: %v", errno)
	}
	if _, err := unix.ProcessVMReadv(os.Getpid(), nil, nil, 0); err != unix.ENOSYS {
		t.Fatalf("the filter does not work: %v", err)
	}
}
