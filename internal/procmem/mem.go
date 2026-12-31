//go:build linux

package procmem

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// The two calls that copy memory between processes. Variables for the tests.
var (
	processVMReadv  = unix.ProcessVMReadv
	processVMWritev = unix.ProcessVMWritev
)

// ReadMem reads len(buf) bytes from addr in pid using process_vm_readv, or /proc/PID/mem on
// a system without that call (see throughFile). Does not require an active ptrace stop;
// needs CAP_SYS_PTRACE or an existing ptrace relationship with the target.
func ReadMem(pid int, addr uintptr, buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	localIov := []unix.Iovec{{Base: &buf[0], Len: uint64(len(buf))}}
	remoteIov := []unix.RemoteIovec{{Base: addr, Len: len(buf)}}
	n, err := processVMReadv(pid, localIov, remoteIov, 0)
	if errors.Is(err, unix.ENOSYS) {
		return throughFile("process_vm_readv", pid, addr, buf, unix.O_RDONLY, unix.Pread)
	}
	if err != nil {
		return n, fmt.Errorf("procmem: process_vm_readv pid %d at 0x%x: %w", pid, addr, err)
	}
	return n, nil
}

// WriteMem writes buf into addr in pid using process_vm_writev, or /proc/PID/mem on a system
// without that call (see throughFile). Write only to writable pages: the first fails on
// others (e.g. r-xp mappings), and the second may not. Use PokeText for those.
func WriteMem(pid int, addr uintptr, buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	localIov := []unix.Iovec{{Base: &buf[0], Len: uint64(len(buf))}}
	remoteIov := []unix.RemoteIovec{{Base: addr, Len: len(buf)}}
	n, err := processVMWritev(pid, localIov, remoteIov, 0)
	if errors.Is(err, unix.ENOSYS) {
		return throughFile("process_vm_writev", pid, addr, buf, unix.O_WRONLY, unix.Pwrite)
	}
	if err != nil {
		return n, fmt.Errorf("procmem: process_vm_writev pid %d at 0x%x: %w", pid, addr, err)
	}
	return n, nil
}

// throughFile copies buf through /proc/PID/mem, for a system that answers call with ENOSYS:
// some sandboxes do, and kernels can be built without it. The kernel allows it to the same
// processes as call. It is not used when call is refused (EPERM), which somebody may have
// meant. The errors are those of call, as callers tell a process that is gone (ESRCH) from
// memory that is not there (EFAULT).
func throughFile(call string, pid int, addr uintptr, buf []byte, mode int, transfer func(int, []byte, int64) (int, error)) (int, error) {
	fail := func(n int, err error) (int, error) {
		return n, fmt.Errorf("procmem: /proc/%d/mem at 0x%x (%s is not available here): %w", pid, addr, call, err)
	}
	fd, err := unix.Open(fmt.Sprintf("/proc/%d/mem", pid), mode|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EACCES) && statusField(pid, "VmSize") == "" {
		err = unix.ESRCH // it has exited: its memory is gone, and its files belong to root
	}
	if err != nil {
		return fail(0, err)
	}
	defer unix.Close(fd) //nolint:errcheck
	// In one call: writeSeqlocked in internal/inject relies on that.
	n, err := transfer(fd, buf, int64(addr))
	switch {
	case errors.Is(err, unix.EIO):
		err = unix.EFAULT
	case err == nil && n == 0:
		err = unix.ESRCH // it has exited, and its memory is gone
	}
	if err != nil {
		return fail(max(n, 0), err)
	}
	return n, nil
}
