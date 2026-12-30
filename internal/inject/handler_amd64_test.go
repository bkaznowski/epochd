//go:build linux

package inject

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/procmem"
	"github.com/bkaznowski/epochd/internal/vdso"
)

// While a thread is to return from a signal handler to the middle of the bytes that the
// hook replaces, the hook must not go in. This puts what the kernel saves for a handler on
// the stack of a sleeping program.
func TestInjectWaitsForASignalHandler(t *testing.T) {
	pad := strings.Repeat("x", 64)
	cmd := exec.Command("sleep", "60")
	cmd.Env = []string{"PAD=" + pad} // on the stack, above everything that is in use
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	pid := cmd.Process.Pid
	time.Sleep(100 * time.Millisecond) // past its exec and the start of the C library

	info, err := vdso.Locate(pid)
	if err != nil {
		t.Fatal(err)
	}
	stack := stackOf(t, pid)
	b := make([]byte, stack.End-stack.Start)
	if _, err := procmem.ReadMem(pid, stack.Start, b); err != nil {
		t.Fatal(err)
	}
	i := bytes.Index(b, []byte(pad))
	if i < 0 {
		t.Fatal("the variable is not on the stack")
	}
	saved := (stack.Start + uintptr(i) + 7) &^ 7
	frame := binary.LittleEndian.AppendUint64(nil, uint64(info.ClockGettimeAddr)+1) // the instruction pointer
	frame = binary.LittleEndian.AppendUint64(frame, 0x246)                          // the flags
	if _, err := procmem.WriteMem(pid, saved, frame); err != nil {
		t.Fatal(err)
	}

	const handler = 40 * time.Millisecond
	early := make(chan bool, 1)
	go func() {
		time.Sleep(handler)
		_, hooked := existingTrampoline(pid, info)
		early <- hooked
		procmem.WriteMem(pid, saved, make([]byte, len(frame))) //nolint:errcheck // the handler has ended
	}()
	h := injectOrSkip(t, pid, time.Now().Add(24*time.Hour))
	if <-early {
		t.Error("the hook went in while a handler was to return to the bytes it replaces")
	}
	if err := h.Verify(); err != nil {
		t.Error(err)
	}
	requireAlive(t, pid, "its clock was changed")
}

func stackOf(t *testing.T, pid int) procmem.AddrRange {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasSuffix(l, "[stack]") {
			var r procmem.AddrRange
			if _, err := fmt.Sscanf(l, "%x-%x", &r.Start, &r.End); err != nil {
				t.Fatal(err)
			}
			return r
		}
	}
	t.Fatal("no stack")
	return procmem.AddrRange{}
}
