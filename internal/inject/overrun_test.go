//go:build linux && (amd64 || arm64)

package inject

import (
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/procmem"
	"github.com/bkaznowski/epochd/internal/vdso"
	"golang.org/x/sys/unix"
)

// If a call made inside the program never returns, epochd has to give up and leave the
// program as it was: the borrowed code restored, and every thread running.
func TestRemoteSyscallThatHangsLeavesTheProgramAsItWas(t *testing.T) {
	cmd, sc := startBusyClockChild(t)
	pid := cmd.Process.Pid
	awaitTimestampNear(t, sc, time.Now(), 5*time.Second)

	tr := procmem.NewTracer()
	defer tr.Close()
	tr.TrapWait = 300 * time.Millisecond
	if err := tr.Seize(pid); err != nil {
		t.Skipf("ptrace not permitted here: %v", err)
	}
	info, err := vdso.Locate(pid)
	if err != nil {
		t.Fatal(err)
	}
	before := make([]byte, patchSpan)
	if _, err := procmem.ReadMem(pid, info.ClockGettimeAddr, before); err != nil {
		t.Fatal(err)
	}
	if err := tr.StepOutOf(procmem.AddrRange{Start: info.ClockGettimeAddr, End: info.ClockGettimeAddr + patchSpan}); err != nil {
		t.Fatal(err)
	}
	regs, err := tr.GetRegs()
	if err != nil {
		t.Fatal(err)
	}

	// ppoll with no descriptors and no timeout waits for ever.
	if _, err := remoteSyscall(tr, pid, info.ClockGettimeAddr, unix.SYS_PPOLL, 0, 0, 0, 0); err == nil {
		t.Fatal("a call that never returns reported success")
	}

	after := make([]byte, patchSpan)
	if _, err := procmem.ReadMem(pid, info.ClockGettimeAddr, after); err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Errorf("the program's code was left changed:\n% x\nwant\n% x", after, before)
	}
	if got, err := tr.GetRegs(); err != nil || got.PC() != regs.PC() {
		t.Errorf("the thread was left at %#x (%v), want %#x", got.PC(), err, regs.PC())
	}
	if err := tr.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	for range 20 { // well past what was printed before
		if _, ok := scanTimestamp(sc, 50); !ok {
			t.Fatal("the program stopped printing the time")
		}
	}
	awaitTimestampNear(t, sc, time.Now(), 5*time.Second)
	requireAlive(t, pid, "after the timeout")
}
