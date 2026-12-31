//go:build linux && (amd64 || arm64)

package diag

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/preload"
	"golang.org/x/sys/unix"
)

const (
	capSysPtrace = 19
	// stNoExec is ST_NOEXEC, the statfs flag for a filesystem mounted noexec.
	stNoExec = 0x8
	// probeAhead is how far the probes fake the clock. Far enough that nothing but a
	// faked clock can produce the answer.
	probeAhead = 48 * time.Hour
	// probeSlack is how far the printed time may be from the requested one: the probe
	// program starts a moment after the clock is set.
	probeSlack = 30
)

// root is put before the paths of the system files that the checks read. Tests point it at
// files that describe another machine.
var root = ""

// geteuid is os.Geteuid, except in tests.
var geteuid = os.Geteuid

// Run checks this machine and returns what it found. It never returns an error:
// a check that could not run is a Skip or a Fail in the report.
func Run(opts Options) Report {
	var r Report
	r.add("epochd", Info, Version(), "")
	checkPlatform(&r)
	checkKernel(&r)
	checkContainer(&r)
	checkPrivileges(&r)
	checkYama(&r)
	checkSeccomp(&r)
	checkSecurityModules(&r)
	checkPreloadDir(&r, opts.TmpDir)
	checkFileLimit(&r)
	if opts.NoProbe {
		r.add("probe: vdso mode", Skip, "live probes were turned off", "")
		r.add("probe: preload mode", Skip, "live probes were turned off", "")
		return r
	}
	date, err := exec.LookPath("date")
	if err != nil {
		reason := "no date program on PATH to use as the probe"
		r.add("probe: vdso mode", Skip, reason, "")
		r.add("probe: preload mode", Skip, reason, "")
		return r
	}
	probeVDSO(&r, date, opts.timeout())
	probePreload(&r, date, opts.TmpDir, opts.timeout())
	return r
}

func checkPlatform(r *Report) {
	detail := runtime.GOOS + "/" + runtime.GOARCH + ", " + runtime.Version()
	r.add("platform", OK, detail, "")
}

func checkKernel(r *Report) {
	var u unix.Utsname
	detail := "unknown"
	if err := unix.Uname(&u); err == nil {
		detail = unix.ByteSliceToString(u.Release[:])
	}
	if name := osReleaseValue("PRETTY_NAME"); name != "" {
		detail += " (" + name + ")"
	}
	r.add("kernel", Info, detail, "")
}

func checkContainer(r *Report) {
	var found []string
	if exists("/.dockerenv") {
		found = append(found, "Docker")
	}
	if exists("/run/.containerenv") {
		found = append(found, "Podman")
	}
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		found = append(found, "Kubernetes pod")
	}
	if cg := readTrim("/proc/1/cgroup"); strings.Contains(cg, "docker") || strings.Contains(cg, "kubepods") || strings.Contains(cg, "containerd") || strings.Contains(cg, "crio") {
		if len(found) == 0 {
			found = append(found, "container (from cgroups)")
		}
	}
	if v := readTrim("/proc/version"); strings.Contains(strings.ToLower(v), "gvisor") || strings.Contains(v, "4.4.0 #1 SMP Sun Jan 10") {
		found = append(found, "gVisor (ptrace is not implemented)")
	}
	if len(found) == 0 {
		r.add("environment", Info, "not detected as a container", "")
		return
	}
	hint := ""
	if strings.Contains(strings.Join(found, " "), "gVisor") {
		hint = "gVisor and Kata do not support ptrace the way the vdso mode needs it; use preload mode, or a runtime that does"
	}
	status := Info
	if hint != "" {
		status = Warn
	}
	r.add("environment", status, strings.Join(found, ", "), hint)
}

func checkPrivileges(r *Report) {
	eff := capEff()
	has := eff&(1<<capSysPtrace) != 0
	who := "uid " + strconv.Itoa(geteuid())
	switch {
	case has:
		r.add("privileges", OK, who+", CAP_SYS_PTRACE held", "")
	case geteuid() == 0:
		r.add("privileges", Warn, who+", but CAP_SYS_PTRACE is dropped",
			"a container usually drops it: add CAP_SYS_PTRACE (docker run --cap-add SYS_PTRACE; securityContext.capabilities.add in Kubernetes). Without it only children of yours that run as the same user can be traced, so not a database that is started as another user because it refuses to run as root; preload mode can do that")
	default:
		r.add("privileges", Info, who+", no CAP_SYS_PTRACE (enough to fake the clock of a process you start as the same user; attaching to another process needs CAP_SYS_PTRACE or root)", "")
	}
}

func checkYama(r *Report) {
	v, err := os.ReadFile(root + "/proc/sys/kernel/yama/ptrace_scope")
	if err != nil {
		r.add("ptrace_scope", Info, "Yama is not enabled", "")
		return
	}
	scope := strings.TrimSpace(string(v))
	switch scope {
	case "0":
		r.add("ptrace_scope", OK, "0 (any process may be traced)", "")
	case "1":
		r.add("ptrace_scope", OK, "1 (a process may trace its own descendants; attaching to any other needs CAP_SYS_PTRACE)", "")
	case "2":
		r.add("ptrace_scope", Warn, "2 (only processes with CAP_SYS_PTRACE may trace)",
			"vdso mode, including starting a process, needs CAP_SYS_PTRACE; or set kernel.yama.ptrace_scope to 1 or 0. Preload mode needs none of it")
	default:
		r.add("ptrace_scope", Fail, scope+" (ptrace is disabled)",
			"vdso mode cannot work; set kernel.yama.ptrace_scope to 1 or 0 (it cannot be lowered from 3 without a reboot), or use preload mode")
	}
}

func checkSeccomp(r *Report) {
	status := procStatusField("Seccomp")
	switch status {
	case "0":
		r.add("seccomp", OK, "no filter", "")
	case "2":
		r.add("seccomp", Info, "a filter is active (it must allow ptrace for vdso mode, and process_vm_readv and process_vm_writev unless it answers those with ENOSYS; the probe shows whether it does)", "")
	case "1":
		r.add("seccomp", Warn, "strict mode", "strict seccomp allows almost no system calls")
	default:
		r.add("seccomp", Info, "unknown", "")
	}
}

func checkSecurityModules(r *Report) {
	var parts []string
	if lsm := readTrim("/sys/kernel/security/lsm"); lsm != "" {
		parts = append(parts, "active: "+lsm)
	}
	if cur := readTrim("/proc/self/attr/current"); cur != "" && cur != "kernel" {
		parts = append(parts, "this process: "+cur)
	}
	if enforce := readTrim("/sys/fs/selinux/enforce"); enforce != "" {
		mode := "permissive"
		if enforce == "1" {
			mode = "enforcing"
		}
		parts = append(parts, "SELinux "+mode)
	}
	if len(parts) == 0 {
		r.add("security modules", Info, "none visible", "")
		return
	}
	r.add("security modules", Info, strings.Join(parts, "; "), "")
}

func checkPreloadDir(r *Report, dir string) {
	const name = "preload directory"
	const hint = "preload mode extracts its library here; point faketime.WithPreloadDir (or TMPDIR) at a writable directory"
	given := dir != ""
	dir, err := preload.ExtractDir(dir)
	if err != nil {
		r.add(name, Fail, err.Error(), hint)
		return
	}
	detail := dir + " is writable and allows executables"
	if given {
		// Preload mode creates the directory, so what matters is where it would be.
		if at := nearestExisting(dir); at != dir {
			detail = dir + " does not exist yet; it can be created, as " + at + " is writable and allows executables"
			dir = at
		}
	}
	f, err := os.CreateTemp(dir, "epochd-diag-*")
	if err != nil {
		r.add(name, Fail, dir+": "+err.Error(), hint)
		return
	}
	f.Close()
	os.Remove(f.Name())
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err == nil && st.Flags&stNoExec != 0 {
		r.add(name, Fail, dir+" is mounted noexec", "the loader cannot map the library from a noexec mount; use faketime.WithPreloadDir with a directory on an exec mount")
		return
	}
	r.add(name, OK, detail, "")
}

// nearestExisting returns path, or the closest directory above it that exists. A
// symbolic link that leads nowhere counts as existing: no directory can be made there.
func nearestExisting(path string) string {
	for {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) || path == filepath.Dir(path) {
			return path
		}
		path = filepath.Dir(path)
	}
}

func checkFileLimit(r *Report) {
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &lim); err != nil {
		return
	}
	open := 0
	if ents, err := os.ReadDir("/proc/self/fd"); err == nil {
		open = len(ents)
	}
	detail := fmt.Sprintf("%d open, limit %d", open, lim.Cur)
	if lim.Cur < 1024 {
		r.add("file descriptors", Warn, detail, "each tracked process holds a descriptor until it is waited on or released; raise ulimit -n for a long-lived session")
		return
	}
	r.add("file descriptors", OK, detail, "")
}

// probeVDSO starts date under the vdso mode and checks the time it prints.
func probeVDSO(r *Report, date string, timeout time.Duration) {
	const name = "probe: vdso mode"
	want := time.Now().Add(probeAhead)
	var out bytes.Buffer
	cmd := exec.Command(date, "+%s")
	cmd.Stdout = &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	preload.ScrubEnv(cmd) // as for any program in this mode: this one can be on a preload clock itself
	if _, err := inject.InjectAtTimeFollowChild(cmd, want); err != nil {
		if cmd.Process != nil {
			cmd.Process.Kill() //nolint:errcheck // best effort cleanup of a probe
			cmd.Wait()         //nolint:errcheck
		}
		hint := "see DEBUGGING.md, \"ptrace: operation not permitted\"; the kernel log may show a denial"
		if errors.Is(err, syscall.ENOSYS) {
			hint = "this system does not have a call that vdso mode needs, as in some sandboxes and emulators; use preload mode for dynamically linked programs that are not written in Go, and another Linux system for the others"
		} else if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EACCES) {
			hint = "see DEBUGGING.md; re-run with EPOCHD_PTRACE_DEBUG=1 for the ptrace trace"
		}
		r.add(name, Fail, "could not trace and patch "+date+": "+err.Error(), hint)
		return
	}
	judge(r, name, &out, waitFor(cmd, timeout), want, "ptrace, so the faked clock has to come from the patched vDSO; if it printed the real time the target does not read the clock through the vDSO (see DEBUGGING.md, \"the clock is not faked\")")
}

// probePreload starts date under the preload mode and checks the time it prints.
func probePreload(r *Report, date, dir string, timeout time.Duration) {
	const name = "probe: preload mode"
	if err := preload.CheckInterposable(date); err != nil {
		r.add(name, Skip, date+" cannot be used as the probe: "+err.Error(), "")
		return
	}
	want := time.Now().Add(probeAhead)
	h, err := preload.NewIn(dir, want)
	if err != nil {
		r.add(name, Fail, "could not set up the clock: "+err.Error(), "the library is extracted to a temporary directory; see \"preload directory\" above and faketime.WithPreloadDir")
		return
	}
	defer h.Close() //nolint:errcheck // the probe has exited
	var out bytes.Buffer
	cmd := exec.Command(date, "+%s")
	cmd.Stdout = &out
	if err := h.Start(cmd); err != nil {
		r.add(name, Fail, "could not start "+date+": "+err.Error(), "")
		return
	}
	judge(r, name, &out, waitFor(cmd, timeout), want, "LD_PRELOAD was given to the program but the time was not faked: a security module may be stripping it, or the library could not be mapped (see \"preload directory\" and the kernel log)")
}

// waitFor waits for a started command, and kills it after timeout.
func waitFor(cmd *exec.Cmd, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		cmd.Process.Kill() //nolint:errcheck
		<-done             //nolint:errcheck // the kill ends the wait; the probe is reported as timed out
		return fmt.Errorf("timed out after %s", timeout)
	}
}

// judge turns what a probe printed into a check.
func judge(r *Report, name string, out *bytes.Buffer, waitErr error, want time.Time, hint string) {
	if waitErr != nil {
		r.add(name, Fail, "the probe program failed: "+waitErr.Error(), "")
		return
	}
	got, err := strconv.ParseInt(strings.TrimSpace(out.String()), 10, 64)
	if err != nil {
		r.add(name, Fail, fmt.Sprintf("the probe printed %q, not a time", strings.TrimSpace(out.String())), "")
		return
	}
	if d := got - want.Unix(); d < -probeSlack || d > probeSlack {
		r.add(name, Fail, fmt.Sprintf("asked for %s, the program saw %s", want.UTC().Format(time.RFC3339), time.Unix(got, 0).UTC().Format(time.RFC3339)), hint)
		return
	}
	r.add(name, OK, fmt.Sprintf("a program started %s ahead printed %s", probeAhead, time.Unix(got, 0).UTC().Format(time.RFC3339)), "")
}

func exists(path string) bool {
	_, err := os.Stat(root + path)
	return err == nil
}

func readTrim(path string) string {
	b, err := os.ReadFile(root + path)
	if err != nil {
		return ""
	}
	return strings.Trim(string(b), "\x00 \t\r\n")
}

// procStatusField returns the value of a "Name:\tvalue" line of /proc/self/status.
func procStatusField(name string) string {
	for _, l := range strings.Split(readTrim("/proc/self/status"), "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok && k == name {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// capEff is this process's effective capability set.
func capEff() uint64 {
	v, err := strconv.ParseUint(procStatusField("CapEff"), 16, 64)
	if err != nil {
		return 0
	}
	return v
}

// osReleaseValue returns a value from /etc/os-release, unquoted.
func osReleaseValue(key string) string {
	for _, l := range strings.Split(readTrim("/etc/os-release"), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && k == key {
			return strings.Trim(v, `"'`)
		}
	}
	return ""
}
