//go:build linux

package inject

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/bkaznowski/epochd/internal/procmem"
	"github.com/bkaznowski/epochd/internal/trampoline"
	"golang.org/x/sys/unix"
)

// hookLen is how many bytes of a vDSO entry point a hook overwrites with its
// JMP rel32. patchSpan is how much around an entry no thread may be executing
// while we rewrite it: the JMP itself, plus the 8-byte word PTRACE_POKETEXT
// reads and writes back. It is also the length of the remote syscall stub.
const (
	hookLen   = 5
	patchSpan = 8
)

// jumpReach is how far from clock_gettime the trampoline page may be: a JMP rel32 reaches
// ±2 GB, less a margin for the other entry points in the vDSO and in the page.
const jumpReach = uintptr(1<<31 - 1<<20)

// pageCode returns what the trampoline page holds.
func pageCode() []byte { return bytes.Clone(trampoline.Payload) }

// landing returns the offset in the trampoline page that the jump from a vDSO entry point
// goes to.
func landing(h hook, _ [hookLen]byte) int { return h.entryOffset }

// encodeJump returns the JMP rel32 that, placed at from, goes to to.
func encodeJump(from, to uintptr, _ [hookLen]byte) ([hookLen]byte, error) {
	var b [hookLen]byte
	// E9 <disp32> jumps to RIP+disp, where RIP is the address after the JMP.
	disp := int64(to) - int64(from+hookLen)
	if disp != int64(int32(disp)) {
		return b, fmt.Errorf("JMP rel32 displacement %d overflows int32 (vDSO 0x%x, trampoline 0x%x)", disp, from, to)
	}
	b[0] = 0xE9
	binary.LittleEndian.PutUint32(b[1:], uint32(int32(disp)))
	return b, nil
}

// decodeJump returns where the JMP rel32 b, found at from, goes.
func decodeJump(from uintptr, b [hookLen]byte) (uintptr, bool) {
	if b[0] != 0xE9 {
		return 0, false
	}
	disp := int64(int32(binary.LittleEndian.Uint32(b[1:])))
	return uintptr(int64(from) + hookLen + disp), true
}

// prepareSyscall sets regs up to run system call nr from at, and returns the
// code to put there.
//
// The stub loads the syscall number itself:
//
//	mov eax, nr ; syscall ; int3        (5 + 2 + 1 = patchSpan bytes)
//
// Setting RAX in the registers instead only works when the tracee is stopped
// at the point where it returns to user space anyway (a signal-delivery stop,
// such as the SIGTRAP after the initial exec). From a PTRACE_EVENT_EXEC stop
// the tracee is still inside execve, and when it resumes the kernel stores
// execve's return value (0) into RAX on the way out, overwriting ours: the
// stub then ran syscall 0, read(2), with mmap's arguments and failed with
// EBADF. The other argument registers are not touched on that path.
//
// orig_rax is set to -1 so that, if the tracee was stopped in the middle of a
// blocking syscall, the kernel does not try to restart that one in place of ours.
func prepareSyscall(regs *unix.PtraceRegs, at uintptr, nr uint64, args []uint64) ([]byte, error) {
	if nr > 0xFFFFFFFF {
		return nil, fmt.Errorf("syscall number %d does not fit mov eax, imm32", nr)
	}
	regs.Rip = uint64(at)
	regs.Rax = nr // not relied on, see above; kept so the registers read sensibly
	regs.Orig_rax = ^uint64(0)
	argRegs := []*uint64{&regs.Rdi, &regs.Rsi, &regs.Rdx, &regs.R10, &regs.R8, &regs.R9}
	for i, a := range args {
		*argRegs[i] = a
	}
	return []byte{0xB8, byte(nr), byte(nr >> 8), byte(nr >> 16), byte(nr >> 24), 0x0F, 0x05, 0xCC}, nil
}

// syscallResult is what the system call returned.
func syscallResult(regs *unix.PtraceRegs) uint64 { return regs.Rax }

// writeCode puts instructions into a freshly mapped page of the stopped tracee.
func writeCode(_ *procmem.Tracer, pid int, addr uintptr, code []byte) error {
	_, err := procmem.WriteMem(pid, addr, code)
	return err
}
