//go:build linux

package inject

import (
	"encoding/binary"
	"fmt"

	"github.com/bkaznowski/epochd/pkg/procmem"
	"golang.org/x/sys/unix"
)

// hookLen is how many bytes of a vDSO entry point a hook overwrites: a BTI
// landing pad and a branch. patchSpan is how much around an entry no thread may
// be executing while we rewrite it, and is enough for the remote syscall stub.
const (
	hookLen   = 8
	patchSpan = 16
)

// jumpReach is how far from a vDSO entry point the trampoline page may be: a B
// instruction reaches ±128 MB, less a margin for the entry's offset in the page.
const jumpReach = uintptr(1<<27 - 1<<20)

const (
	// insnBTIC is "bti c". On a CPU with branch target identification the vDSO is
	// mapped guarded, and an indirect call (which is how it is called) that does
	// not land on such an instruction faults. Older CPUs run it as a no-op.
	insnBTIC = 0xd503245f
	insnB    = 0x14000000 // b <imm26>
)

// encodeJump returns the instructions that, placed at from, go to to.
func encodeJump(from, to uintptr) ([hookLen]byte, error) {
	var b [hookLen]byte
	disp := int64(to) - int64(from+4) // relative to the B itself
	if disp%4 != 0 || disp < -(1<<27) || disp >= 1<<27 {
		return b, fmt.Errorf("branch displacement %d is out of reach (vDSO 0x%x, trampoline 0x%x)", disp, from, to)
	}
	binary.LittleEndian.PutUint32(b[0:], insnBTIC)
	binary.LittleEndian.PutUint32(b[4:], insnB|uint32(disp>>2)&0x03ffffff)
	return b, nil
}

// decodeJump returns where the jump b, found at from, goes.
func decodeJump(from uintptr, b [hookLen]byte) (uintptr, bool) {
	insn := binary.LittleEndian.Uint32(b[4:])
	if binary.LittleEndian.Uint32(b[0:]) != insnBTIC || insn&0xfc000000 != insnB {
		return 0, false
	}
	disp := int64(int32(insn<<6)>>6) * 4 // sign-extend imm26
	return uintptr(int64(from) + 4 + disp), true
}

// prepareSyscall sets regs up to run system call nr from at, and returns the
// code to put there:
//
//	mov x0, x9 ; svc #0 ; brk #0
//
// The first argument travels in x9 because a tracee at a PTRACE_EVENT_EXEC stop
// is still inside execve, which stores its return value in x0 on the way out.
func prepareSyscall(regs *unix.PtraceRegs, at uintptr, nr uint64, args []uint64) ([]byte, error) {
	regs.Pc = uint64(at)
	regs.Pstate &^= 3 << 10 // BTYPE: we arrive by no branch, so none to check
	regs.Regs[8] = nr
	copy(regs.Regs[:], args)
	if len(args) > 0 {
		regs.Regs[9] = args[0]
	}
	stub := make([]byte, 12)
	for i, insn := range []uint32{0xaa0903e0, 0xd4000001, 0xd4200000} {
		binary.LittleEndian.PutUint32(stub[i*4:], insn)
	}
	return stub, nil
}

// syscallResult is what the system call returned.
func syscallResult(regs *unix.PtraceRegs) uint64 { return regs.Regs[0] }

// writeCode puts instructions into a freshly mapped page of the stopped tracee.
// It goes through ptrace, not process_vm_writev: arm64 instruction caches are not
// coherent with data writes, and the kernel flushes them only for the former.
func writeCode(tr *procmem.Tracer, _ int, addr uintptr, code []byte) error {
	return tr.PokeText(addr, code)
}
