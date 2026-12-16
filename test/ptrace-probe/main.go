//go:build linux && amd64

// Command ptrace-probe asks one question: does PTRACE_SETREGS at a
// PTRACE_EVENT_EXEC stop harm the process, on this machine, with nothing of
// epochd involved?
//
// It runs `sh -c "/bin/date -u +%s; echo hi"` under ptrace, follows the shell's
// fork, and when the forked child execs (date) it applies the chosen variant to
// it at the exec stop, then resumes it. No code is injected, nothing is mapped,
// no instruction is changed: the only thing that differs between variants is
// which ptrace requests are made on the stopped child.
//
//	setsid -w go run ./test/ptrace-probe -variant none
//	setsid -w go run ./test/ptrace-probe -variant getregs
//	setsid -w go run ./test/ptrace-probe -variant setregs
//	setsid -w go run ./test/ptrace-probe -variant setregset
//
// Use setsid so that if something kills the process group it does not take your
// shell with it. A healthy run prints the date, "hi", and "probe: the shell exited
// with status 0". Read the results this way:
//
//   - every variant healthy: SETREGS at an exec stop is fine on this kernel, and
//     whatever kills epochd's tracked processes is something else (the injection
//     itself, or software reacting to it);
//   - "none" and "getregs" healthy but "setregs" kills the process, or the date
//     crashes: the kernel (or something watching ptrace) objects to SETREGS at that
//     stop. If "setregset" is healthy, epochd can use it instead;
//   - even "none" fails: tracing a fork+exec is itself being interfered with.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	ptraceGetRegSet = 0x4204
	ptraceSetRegSet = 0x4205
	ntPrstatus      = 1
)

func logf(format string, args ...any) { fmt.Fprintf(os.Stderr, "probe: "+format+"\n", args...) }

func main() {
	variant := flag.String("variant", "none", "what to do to the exec'd child at its exec stop: none, getregs, setregs or setregset")
	flag.Parse()
	switch *variant {
	case "none", "getregs", "setregs", "setregset":
	default:
		fmt.Fprintf(os.Stderr, "unknown variant %q\n", *variant)
		os.Exit(2)
	}
	runtime.LockOSThread() // every ptrace request must come from the thread that is the tracer

	var u unix.Utsname
	unix.Uname(&u) //nolint:errcheck
	logf("kernel %s, variant %q", string(u.Release[:clen(u.Release[:])]), *variant)

	cmd := exec.Command("/bin/sh", "-c", "/bin/date -u +%s; echo hi")
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		logf("start: %v", err)
		os.Exit(1)
	}
	root := cmd.Process.Pid

	var ws unix.WaitStatus
	if _, err := unix.Wait4(root, &ws, 0, nil); err != nil || !ws.Stopped() {
		logf("the shell did not stop after exec: %v %v", err, ws)
		os.Exit(1)
	}
	const opts = unix.PTRACE_O_TRACEFORK | unix.PTRACE_O_TRACEVFORK | unix.PTRACE_O_TRACEEXEC
	must("set options", unix.PtraceSetOptions(root, opts))
	must("cont", unix.PtraceCont(root, 0))

	pending := map[int]bool{}   // forked children whose initial stop we have not seen yet
	earlyStop := map[int]bool{} // children whose initial stop arrived before their fork event

	for {
		pid, err := unix.Wait4(-1, &ws, unix.WALL, nil)
		if err != nil {
			logf("wait4: %v", err)
			return
		}
		switch {
		case ws.Exited() || ws.Signaled():
			if ws.Signaled() {
				logf("pid %d killed by %v", pid, ws.Signal())
			} else {
				logf("pid %d exited with status %d", pid, ws.ExitStatus())
			}
			if pid == root {
				if ws.Exited() && ws.ExitStatus() == 0 {
					logf("the shell exited with status 0")
				}
				return
			}
		case ws.Stopped():
			sig := ws.StopSignal()
			event := int(ws>>16) & 0xff
			switch {
			case sig == unix.SIGTRAP && (event == unix.PTRACE_EVENT_FORK || event == unix.PTRACE_EVENT_VFORK):
				msg, _ := unix.PtraceGetEventMsg(pid)
				child := int(msg)
				if earlyStop[child] {
					delete(earlyStop, child)
					must("child options", unix.PtraceSetOptions(child, opts))
					must("child cont", unix.PtraceCont(child, 0))
				} else {
					pending[child] = true
				}
				must("cont", unix.PtraceCont(pid, 0))
			case sig == unix.SIGTRAP && event == unix.PTRACE_EVENT_EXEC:
				if pid != root {
					apply(*variant, pid)
				}
				must("cont", unix.PtraceCont(pid, 0))
			case sig == unix.SIGSTOP && pending[pid]:
				delete(pending, pid)
				must("child options", unix.PtraceSetOptions(pid, opts))
				must("child cont", unix.PtraceCont(pid, 0))
			case sig == unix.SIGSTOP && pid != root:
				earlyStop[pid] = true
			default:
				fwd := int(sig)
				if sig == unix.SIGTRAP {
					fwd = 0
				} else {
					if sig != unix.SIGCHLD {
						logf("pid %d stopped by signal %d (%v), forwarded", pid, int(sig), sig)
					}
				}
				must("cont", unix.PtraceCont(pid, fwd))
			}
		}
	}
}

// apply does what the variant says to pid, which is stopped at PTRACE_EVENT_EXEC.
func apply(variant string, pid int) {
	if variant == "none" {
		logf("pid %d at its exec stop: left alone", pid)
		return
	}
	var regs unix.PtraceRegs
	switch variant {
	case "getregs", "setregs":
		must("GETREGS", unix.PtraceGetRegs(pid, &regs))
		logf("pid %d at its exec stop: rip=%#x rsp=%#x rax=%#x orig_rax=%d eflags=%#x", pid, regs.Rip, regs.Rsp, regs.Rax, int64(regs.Orig_rax), regs.Eflags)
		if variant == "setregs" {
			must("SETREGS (the same values)", unix.PtraceSetRegs(pid, &regs))
			logf("pid %d: SETREGS done", pid)
		}
	case "setregset":
		iov := unix.Iovec{Base: (*byte)(unsafe.Pointer(&regs)), Len: uint64(unsafe.Sizeof(regs))}
		_, _, e := unix.Syscall6(unix.SYS_PTRACE, ptraceGetRegSet, uintptr(pid), ntPrstatus, uintptr(unsafe.Pointer(&iov)), 0, 0)
		if e != 0 {
			logf("GETREGSET: %v", e)
			os.Exit(1)
		}
		logf("pid %d at its exec stop: rip=%#x rsp=%#x", pid, regs.Rip, regs.Rsp)
		iov = unix.Iovec{Base: (*byte)(unsafe.Pointer(&regs)), Len: uint64(unsafe.Sizeof(regs))}
		_, _, e = unix.Syscall6(unix.SYS_PTRACE, ptraceSetRegSet, uintptr(pid), ntPrstatus, uintptr(unsafe.Pointer(&iov)), 0, 0)
		if e != 0 {
			logf("SETREGSET: %v", e)
			os.Exit(1)
		}
		logf("pid %d: SETREGSET done", pid)
	}
}

func must(what string, err error) {
	if err != nil {
		logf("%s: %v", what, err)
		os.Exit(1)
	}
}

func clen(b []byte) int {
	for i, c := range b {
		if c == 0 {
			return i
		}
	}
	return len(b)
}
