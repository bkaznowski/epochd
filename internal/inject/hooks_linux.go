//go:build linux

package inject

import (
	"github.com/bkaznowski/epochd/internal/trampoline"
	"github.com/bkaznowski/epochd/internal/vdso"
)

// hook is one vDSO function to redirect, and where in the trampoline it goes.
type hook struct {
	name        string
	addr        uintptr
	entryOffset int
}

// hooksFor lists the wall-clock functions the target's vDSO has. arm64 has no
// time(); libc provides it through clock_gettime.
func hooksFor(info *vdso.VDSOInfo) []hook {
	hooks := []hook{
		{"clock_gettime", info.ClockGettimeAddr, trampoline.ClockGettimeEntryOffset},
		{"gettimeofday", info.GettimeofdayAddr, trampoline.GettimeofdayEntryOffset},
	}
	if info.TimeAddr != 0 {
		hooks = append(hooks, hook{"time", info.TimeAddr, trampoline.TimeEntryOffset})
	}
	return hooks
}
