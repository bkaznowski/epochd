//go:build linux

package procmem

import "golang.org/x/sys/unix"

// instructionPointer is where the thread whose registers these are will execute next.
func instructionPointer(r *unix.PtraceRegs) uintptr { return uintptr(r.Rip) }

// SettleSyscallRestart does nothing on x86-64. The kernel decides how to resume an
// interrupted system call after the ptrace stop, from orig_rax, which saving and
// restoring the registers preserves.
func (t *Tracer) SettleSyscallRestart() error { return nil }
