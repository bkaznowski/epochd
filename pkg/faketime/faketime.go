//go:build linux && (amd64 || arm64)

// Package faketime injects fake time into local (non-Kubernetes) processes.
// It is for Go tests and command-line tools, and needs no Kubernetes cluster or agent.
package faketime

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"syscall"

	"github.com/bkaznowski/epochd/pkg/diag"
)

// Diagnose checks whether this machine can run the fake clock and returns what it found:
// the kernel, ptrace_scope, capabilities, seccomp and security modules, the directory the
// preload library is extracted to, and, unless opts.NoProbe, a live probe of each mode
// (a short program is started with its clock faked two days ahead and what it prints is
// checked). Print the report with its String method, or marshal it to JSON. It is what
// `epochd doctor` runs, and what to include in a bug report. It starts and traces a
// short-lived process, so call it from a program that is allowed to, at startup rather
// than in a hot path.
func Diagnose(opts diag.Options) diag.Report {
	return diag.Run(opts)
}

// explainPtrace adds what to check to an error that looks like ptrace being
// refused. "operation not permitted" from a fork/exec otherwise reads like a
// problem with the program being started.
func explainPtrace(err error) error {
	// The kernel mostly answers so when the program runs as another user than this process. A
	// program that may not be executed gives the same error, but not for a file in /proc.
	var file *fs.PathError
	if errors.Is(err, syscall.EACCES) && errors.As(err, &file) && strings.HasPrefix(file.Path, "/proc/") {
		return fmt.Errorf("%w\n  (this process may not access the memory of the program. For a program that runs as another user it needs CAP_SYS_PTRACE, which a container usually does not have, not even as root: add it (docker run --cap-add SYS_PTRACE), run both as the same user, or use ModePreload, which does not need it. For a process that it did not start, it needs the capability or a kernel.yama.ptrace_scope of 0)", err)
	}
	if errors.Is(err, syscall.ENOSYS) {
		return fmt.Errorf("%w\n  (this system does not have a call that the ptrace modes need, as in some sandboxes and emulators. ModePreload does not need it, but works only for dynamically linked programs that are not written in Go. Others need another Linux system)", err)
	}
	if errors.Is(err, syscall.EPERM) {
		return fmt.Errorf("%w\n  (ptrace seems not to be permitted here: the ptrace modes need a seccomp profile that allows ptrace, process_vm_readv and process_vm_writev, and, to attach to a process that is not your own child or to trace a program that runs as another user, CAP_SYS_PTRACE (or, for a process of the same user, a kernel.yama.ptrace_scope of 0); ModePreload needs none of this; faketime.Diagnose, or `epochd doctor`, shows which applies here)", err)
	}
	return err
}
