//go:build linux

package procmem

import (
	"encoding/binary"
	"slices"

	"golang.org/x/sys/unix"
)

// instructionPointer is where the thread whose registers these are will execute next.
func instructionPointer(r *unix.PtraceRegs) uintptr { return uintptr(r.Rip) }

// SettleSyscallRestart does nothing on x86-64. The kernel decides how to resume an
// interrupted system call after the ptrace stop, from orig_rax, which saving and
// restoring the registers preserves.
func (t *Tracer) SettleSyscallRestart() error { return nil }

// handlerStack is how much of a thread's stack HandlerReturnsInto looks at. A signal
// handler rarely needs more; Go's have 32 KB in all.
const handlerStack = 64 << 10

// HandlerReturnsInto reports whether a stopped thread is in a signal handler that, when it
// is done, goes back to an address in one of ranges. StepOutOf cannot help such a thread:
// it is somewhere else now.
//
// The kernel saves the registers of the interrupted code on the stack that the handler
// runs on, further up than the handler's own data. There, the instruction pointer is
// followed by the flags. What is left of a handler that has ended can look the same, so
// this can be true for a thread that is not going there.
func (t *Tracer) HandlerReturnsInto(ranges ...AddrRange) (bool, error) {
	var found bool
	err := t.do(func() error {
		found = slices.ContainsFunc(t.stoppedLocked(), func(tid int) bool {
			var regs unix.PtraceRegs
			if unix.PtraceGetRegs(tid, &regs) != nil {
				return false // it has exited
			}
			return returnsInto(t.pid, uintptr(regs.Rsp)&^7, ranges)
		})
		return nil
	})
	return found, err
}

func returnsInto(pid int, sp uintptr, ranges []AddrRange) bool {
	const page = 4096
	buf := make([]byte, handlerStack)
	n := 0
	// A page at a time, as the stack can end before that.
	for n < len(buf) {
		size := min(page-int(sp+uintptr(n))%page, len(buf)-n)
		if got, err := ReadMem(pid, sp+uintptr(n), buf[n:n+size]); err != nil || got != size {
			break
		}
		n += size
	}
	const flagsAlwaysSet, flagsUnused = 1 << 1, ^uint64(1<<22 - 1)
	for i := 0; i+16 <= n; i += 8 {
		if !inAny(ranges, uintptr(binary.LittleEndian.Uint64(buf[i:]))) {
			continue
		}
		if flags := binary.LittleEndian.Uint64(buf[i+8:]); flags&flagsAlwaysSet != 0 && flags&flagsUnused == 0 {
			return true
		}
	}
	return false
}

// trapInsn is the instruction that makes a thread stop with a SIGTRAP. The instruction
// pointer is trapAdvance bytes further on then.
var trapInsn = []byte{0xcc} // int3

const trapAdvance = 1
