//go:build linux

package procmem

import "golang.org/x/sys/unix"

// noRestart keeps the kernel from restarting an interrupted system call when the thread
// goes on with these registers.
func noRestart(r *unix.PtraceRegs) { r.Orig_rax = ^uint64(0) }

func setInstructionPointer(r *unix.PtraceRegs, ip uintptr) { r.Rip = uint64(ip) }
