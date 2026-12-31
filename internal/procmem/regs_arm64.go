//go:build linux

package procmem

import (
	"encoding/binary"
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// instructionPointer is where the thread whose registers these are will execute next.
func instructionPointer(r *unix.PtraceRegs) uintptr { return uintptr(r.Pc) }

// HandlerReturnsInto is only needed on x86-64. Here a hook replaces a single instruction,
// so a signal handler can go back to any other, and to that one, before or after.
func (t *Tracer) HandlerReturnsInto(...AddrRange) (bool, error) { return false, nil }

const (
	insnSVC               = 0xd4000001 // svc #0
	ntARMSystemCall       = 0x404      // NT_ARM_SYSTEM_CALL regset
	noSyscall       int32 = -1
)

// SettleSyscallRestart must be called before the primary tracee's registers are
// redirected. A thread stopped in a system call that will be resumed is left
// pointing at its svc instruction, but the kernel picks the call to make only as
// it leaves the stop: for a sleep or a timed wait it substitutes restart_syscall,
// which carries on with the time remaining. Redirecting the thread loses that, so
// restoring the registers afterwards would start the whole wait again.
//
// So let the kernel run up to the system call's entry, note the number it chose,
// cancel the call, and leave the thread on the svc instruction with that number.
// It does nothing to a thread that is not on an svc.
func (t *Tracer) SettleSyscallRestart() error {
	return t.do(func() error {
		var regs unix.PtraceRegs
		if err := unix.PtraceGetRegs(t.pid, &regs); err != nil {
			return fmt.Errorf("procmem: PTRACE_GETREGS: %w", err)
		}
		var insn [4]byte
		if _, err := ReadMem(t.pid, uintptr(regs.Pc), insn[:]); err != nil {
			return fmt.Errorf("procmem: reading the instruction at %#x: %w", regs.Pc, err)
		}
		if binary.LittleEndian.Uint32(insn[:]) != insnSVC {
			return nil
		}

		defer blockSignals(t.pid)()
		if err := t.syscallStopLocked(); err != nil {
			return err
		}
		var entry unix.PtraceRegs
		if err := unix.PtraceGetRegs(t.pid, &entry); err != nil {
			return fmt.Errorf("procmem: PTRACE_GETREGS at syscall entry: %w", err)
		}
		if err := setSyscallNumber(t.pid, noSyscall); err != nil {
			return fmt.Errorf("procmem: cancelling the restarted system call: %w", err)
		}
		if err := t.syscallStopLocked(); err != nil {
			return err
		}
		// Only x8 is taken from the entry stop: x7 reads as a marker there.
		regs.Regs[8] = entry.Regs[8]
		if err := unix.PtraceSetRegs(t.pid, &regs); err != nil {
			return fmt.Errorf("procmem: PTRACE_SETREGS: %w", err)
		}
		return nil
	})
}

// syscallStopLocked resumes the primary tracee to its next system call entry or
// exit, holding any signal that arrives first, as ContUntilTrap does.
func (t *Tracer) syscallStopLocked() error {
	for i := 0; i < maxTrapSignals; i++ {
		if err := unix.PtraceSyscall(t.pid, 0); err != nil {
			return fmt.Errorf("procmem: PTRACE_SYSCALL: %w", err)
		}
		ws, err := t.waitDriven(t.pid, t.TrapWait)
		if err != nil {
			return fmt.Errorf("procmem: waiting for tracee %d to reach a system call: %w", t.pid, err)
		}
		switch {
		case !ws.Stopped():
			return fmt.Errorf("procmem: tracee %d did not stop at a system call (status %#08x)", t.pid, uint32(ws))
		case int(ws)>>16 != 0:
			continue // a ptrace event stop
		case ws.StopSignal() == unix.SIGTRAP && signalInfo(t.pid).isTrap():
			return nil
		default:
			t.held = append(t.held, heldSignal{t.pid, ws.StopSignal(), signalInfo(t.pid)})
		}
	}
	return fmt.Errorf("procmem: tracee %d took more than %d signals before reaching a system call", t.pid, maxTrapSignals)
}

func setSyscallNumber(pid int, nr int32) error {
	iov := unix.Iovec{Base: (*byte)(unsafe.Pointer(&nr))}
	iov.SetLen(int(unsafe.Sizeof(nr)))
	_, _, errno := unix.Syscall6(unix.SYS_PTRACE, unix.PTRACE_SETREGSET, uintptr(pid),
		ntARMSystemCall, uintptr(unsafe.Pointer(&iov)), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// trapInsn is the instruction that makes a thread stop with a SIGTRAP. The instruction
// pointer is trapAdvance bytes further on then.
var trapInsn = []byte{0x00, 0x00, 0x20, 0xd4} // brk #0

const trapAdvance = 0
