//go:build linux

package procmem

import "golang.org/x/sys/unix"

// noRestart does nothing: SettleSyscallRestart has dealt with the interrupted system call.
func noRestart(*unix.PtraceRegs) {}

func setInstructionPointer(r *unix.PtraceRegs, ip uintptr) { r.Pc = uint64(ip) }
