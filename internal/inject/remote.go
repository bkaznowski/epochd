//go:build linux

package inject

// This file runs system calls on the target's own behalf.

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/bkaznowski/epochd/internal/procmem"
)

// errAddrInUse reports that the page remoteMmap was asked to map at a fixed
// address was already taken.
var errAddrInUse = errors.New("inject: address is already mapped in the target")

// maxMapAttempts bounds how many candidate pages mapTrampolinePage will try.
const maxMapAttempts = 16

// remoteSyscall makes the tracee run one system call itself and returns the raw
// result: the value, or a negative errno. patchAddr is temporarily overwritten
// with a syscall+breakpoint stub (the vDSO entry point is a convenient
// executable page), the tracee runs until it hits the breakpoint, and the original bytes and
// every register are then restored.
//
// The tracee's other threads must already be stopped, since the stub is shared
// code. The per-architecture halves are prepareSyscall and syscallResult.
func remoteSyscall(tr *procmem.Tracer, pid int, patchAddr uintptr, nr uint64, args ...uint64) (uint64, error) {
	if len(args) > 6 {
		return 0, fmt.Errorf("remoteSyscall: %d arguments, at most 6", len(args))
	}
	if err := tr.SettleSyscallRestart(); err != nil {
		return 0, fmt.Errorf("remoteSyscall: %w", err)
	}
	origRegs, err := tr.GetRegs()
	if err != nil {
		return 0, fmt.Errorf("remoteSyscall: GetRegs: %w", err)
	}

	origBytes := make([]byte, patchSpan)
	if _, err := procmem.ReadMem(pid, patchAddr, origBytes); err != nil {
		return 0, fmt.Errorf("remoteSyscall: save original bytes: %w", err)
	}

	restored := false
	defer func() {
		if !restored {
			tr.PokeText(patchAddr, origBytes) //nolint:errcheck
			tr.SetRegs(origRegs)              //nolint:errcheck
		}
	}()

	regs := *origRegs
	stub, err := prepareSyscall(&regs, patchAddr, nr, args)
	if err != nil {
		return 0, fmt.Errorf("remoteSyscall: %w", err)
	}
	if err := tr.PokeText(patchAddr, stub); err != nil {
		return 0, fmt.Errorf("remoteSyscall: poke stub: %w", err)
	}
	if err := tr.SetRegs(&regs); err != nil {
		return 0, fmt.Errorf("remoteSyscall: SetRegs: %w", err)
	}
	if err := tr.ContUntilTrap(); err != nil {
		return 0, fmt.Errorf("remoteSyscall: %w", err)
	}
	post, err := tr.GetRegs()
	if err != nil {
		return 0, fmt.Errorf("remoteSyscall: GetRegs post: %w", err)
	}
	result := syscallResult(post)

	if err := tr.PokeText(patchAddr, origBytes); err != nil {
		return 0, fmt.Errorf("remoteSyscall: restore bytes: %w", err)
	}
	if err := tr.SetRegs(origRegs); err != nil {
		return 0, fmt.Errorf("remoteSyscall: restore regs: %w", err)
	}
	restored = true
	return result, nil
}

// remoteMmap makes the target process call mmap on its own behalf and returns
// the address of the fresh rwx page.  patchAddr (typically ClockGettimeAddr) is
// temporarily overwritten with a syscall stub.
//
// If fixedAddr is non-zero, MAP_FIXED_NOREPLACE is added to the mmap flags and
// fixedAddr is used as the target address; if that page is already mapped the
// result is errAddrInUse and nothing is disturbed. Pass fixedAddr=0 to let the
// kernel choose freely (used by tests that don't need proximity to the vDSO).
//
// MAP_FIXED is never used: it silently replaces whatever is mapped there. An
// earlier version fell back to it when mmap returned EBADF, which was put down to
// a WSL2 quirk for exec-stopped processes. It was not: from a PTRACE_EVENT_EXEC
// stop the stub ran read(2) instead of mmap (see remoteSyscall), and the fallback
// only worked because the retry was made from a different kind of stop. With that
// fixed, EBADF cannot come from an anonymous mapping, and EEXIST means the page is
// taken, which is reported as errAddrInUse so that the caller picks another.
func remoteMmap(tr *procmem.Tracer, pid int, patchAddr, fixedAddr uintptr) (uintptr, error) {
	prot := uint64(unix.PROT_READ | unix.PROT_WRITE | unix.PROT_EXEC)
	base := uint64(unix.MAP_PRIVATE | unix.MAP_ANONYMOUS)
	call := func(flags uint64) (uint64, error) {
		// fd = -1 is ignored when MAP_ANONYMOUS is set.
		return remoteSyscall(tr, pid, patchAddr, syscall.SYS_MMAP, uint64(fixedAddr), uint64(pageSize), prot, flags, ^uint64(0), 0)
	}

	if fixedAddr == 0 {
		res, err := call(base)
		if err != nil {
			return 0, err
		}
		if int64(res) < 0 {
			return 0, fmt.Errorf("remoteMmap: mmap failed: %w", syscall.Errno(-int64(res)))
		}
		return uintptr(res), nil
	}

	res, err := call(base | uint64(unix.MAP_FIXED_NOREPLACE))
	if err != nil {
		return 0, err
	}
	if int64(res) >= 0 {
		if uintptr(res) != fixedAddr {
			// A kernel too old to know MAP_FIXED_NOREPLACE treats it as a hint and
			// may place the page elsewhere, out of the jump's reach. Give it back.
			remoteSyscall(tr, pid, patchAddr, syscall.SYS_MUNMAP, res, uint64(pageSize)) //nolint:errcheck
			return 0, errAddrInUse
		}
		return uintptr(res), nil
	}
	switch errno := syscall.Errno(-int64(res)); errno {
	case syscall.EEXIST:
		return 0, errAddrInUse
	default:
		return 0, fmt.Errorf("remoteMmap: mmap failed: %w", errno)
	}
}

// mapTrampolinePage maps one rwx page in the target within jump reach of
// near, trying the next free address if the first choice turns out to be taken.
func mapTrampolinePage(tr *procmem.Tracer, pid int, near uintptr) (uintptr, error) {
	var from uintptr
	for attempt := 0; attempt < maxMapAttempts; attempt++ {
		fixedAddr, err := findNearbyGapFrom(pid, near, from)
		if err != nil {
			return 0, fmt.Errorf("inject: findNearbyGap: %w", err)
		}
		page, err := remoteMmap(tr, pid, near, fixedAddr)
		if err == nil {
			return page, nil
		}
		if !errors.Is(err, errAddrInUse) {
			return 0, fmt.Errorf("inject: remoteMmap: %w", err)
		}
		from = fixedAddr + pageSize
	}
	return 0, fmt.Errorf("inject: no free page near the vDSO after %d attempts", maxMapAttempts)
}
