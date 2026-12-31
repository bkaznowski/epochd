//go:build linux

package procmem

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/bkaznowski/epochd/internal/ptracetest"
)

// withoutProcessVM makes the calls that copy memory between processes fail with err.
func withoutProcessVM(t *testing.T, err error) {
	read, write := processVMReadv, processVMWritev
	t.Cleanup(func() { processVMReadv, processVMWritev = read, write })
	fail := func(int, []unix.Iovec, []unix.RemoteIovec, uint) (int, error) { return -1, err }
	processVMReadv, processVMWritev = fail, fail
}

// stackOf returns an address in the stack of pid, which it can write to.
func stackOf(t *testing.T, pid int) uintptr {
	t.Helper()
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(maps)) {
		var start uintptr
		if strings.Contains(line, "[stack]") {
			if _, err := fmt.Sscanf(line, "%x-", &start); err != nil {
				t.Fatal(err)
			}
			return start
		}
	}
	t.Fatal("no stack")
	return 0
}

// The errors have to be the same whichever way the memory is reached.
func TestMemoryWithAndWithoutProcessVM(t *testing.T) {
	for _, without := range []bool{false, true} {
		name := "process_vm"
		if without {
			name = "file"
		}
		t.Run(name, func(t *testing.T) {
			if without {
				withoutProcessVM(t, unix.ENOSYS)
			}
			cmd := exec.Command("sleep", "60")
			cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
			tr := NewTracer()
			defer tr.Close()
			pid, err := tr.StartAndFollowChild(cmd)
			ptracetest.Check(t, err)
			defer cmd.Wait() //nolint:errcheck
			defer cmd.Process.Kill()
			addr := stackOf(t, pid)

			want := []byte("epochd was here")
			if n, err := WriteMem(pid, addr, want); n != len(want) || err != nil {
				t.Fatalf("WriteMem = %d, %v", n, err)
			}
			got := make([]byte, len(want))
			if n, err := ReadMem(pid, addr, got); n != len(got) || err != nil || string(got) != string(want) {
				t.Errorf("ReadMem = %d, %v: %q, want %q", n, err, got, want)
			}
			const unmapped = 0x10
			if _, err := ReadMem(pid, unmapped, got); !errors.Is(err, unix.EFAULT) {
				t.Errorf("reading what is not mapped: %v, want EFAULT", err)
			}
			if _, err := WriteMem(pid, unmapped, want); !errors.Is(err, unix.EFAULT) {
				t.Errorf("writing what is not mapped: %v, want EFAULT", err)
			}
			if err := tr.Detach(); err != nil {
				t.Fatal(err)
			}

			gone := exec.Command("true")
			if err := gone.Start(); err != nil {
				t.Fatal(err)
			}
			if err := unix.Waitid(unix.P_PID, gone.Process.Pid, nil, unix.WEXITED|unix.WNOWAIT, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadMem(gone.Process.Pid, addr, got); !errors.Is(err, unix.ESRCH) {
				t.Errorf("reading a zombie: %v, want ESRCH", err)
			}
			gone.Wait() //nolint:errcheck
			if _, err := ReadMem(gone.Process.Pid, addr, got); !errors.Is(err, unix.ESRCH) {
				t.Errorf("reading a process that is gone: %v, want ESRCH", err)
			}
			if _, err := WriteMem(gone.Process.Pid, addr, want); !errors.Is(err, unix.ESRCH) {
				t.Errorf("writing to a process that is gone: %v, want ESRCH", err)
			}
		})
	}
}

// While a program exits, there is a moment when its memory is gone and it is not a zombie yet.
// Its files belong to root by then, so this finds something only when not run as root.
func TestReadingAProgramWhileItExits(t *testing.T) {
	withoutProcessVM(t, unix.ENOSYS)
	for range 300 {
		cmd := exec.Command("true")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var err error
		b := make([]byte, 1)
		for deadline := time.Now().Add(10 * time.Second); !errors.Is(err, unix.ESRCH); {
			_, err = ReadMem(cmd.Process.Pid, 0x10, b)
			if err != nil && !errors.Is(err, unix.ESRCH) && !errors.Is(err, unix.EFAULT) || time.Now().After(deadline) {
				t.Errorf("reading a program that exits: %v, want ESRCH once it is gone", err)
				break
			}
		}
		cmd.Wait() //nolint:errcheck
		if t.Failed() {
			return
		}
	}
}

// A call that is refused may be refused on purpose, so there must be no way around it.
func TestNoWayAroundARefusal(t *testing.T) {
	withoutProcessVM(t, unix.EPERM)
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait() //nolint:errcheck
	defer cmd.Process.Kill()
	b := make([]byte, 1)
	if _, err := ReadMem(cmd.Process.Pid, 0x10, b); !errors.Is(err, unix.EPERM) {
		t.Errorf("ReadMem = %v, want EPERM", err)
	}
	if _, err := WriteMem(cmd.Process.Pid, 0x10, b); !errors.Is(err, unix.EPERM) {
		t.Errorf("WriteMem = %v, want EPERM", err)
	}
}
