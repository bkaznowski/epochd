//go:build linux && (amd64 || arm64)

// Package callasm calls a C function by address from Go. It
// exists only so tests can run the trampoline's machine code in-process, with
// no ptrace and no cgo, and check its behaviour directly.
package callasm

// Call calls the function at entry with arg1 and arg2 and returns its result.
// The function must be a leaf that follows the platform C ABI, uses little
// stack, and does not need the Go runtime (the trampoline hooks qualify: they
// make raw syscalls and touch only their arguments and their own state).
//
//go:noescape
func Call(entry, arg1, arg2 uintptr) uintptr
