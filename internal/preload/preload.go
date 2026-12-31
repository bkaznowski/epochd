//go:build linux

// Package preload fakes the wall clock for a process tree with LD_PRELOAD
// instead of ptrace and vDSO patching (see internal/inject for that approach).
//
// A Handle is one clock. It owns a small shared-memory state file and a copy of
// the preload library (libepochd_preload.so, embedded below). Every process
// started through Handle.Start inherits LD_PRELOAD and EPOCHD_STATE_FILE in its
// environment, so the whole tree (fork and exec alike) sees the same clock
// with no tracer attached, no CAP_SYS_PTRACE and no per-exec re-injection. The
// clock can be changed while the tree runs, because the library reads the
// shared state on every call.
//
// Trade-offs against the vDSO path:
//
//   - The library interposes libc's clock_gettime, gettimeofday, time and
//     timespec_get, so it cannot affect statically linked binaries or Go binaries (the Go runtime
//     reads the vDSO directly), and it is bypassed by raw syscalls. Start
//     refuses such binaries with ErrNotInterposable rather than silently
//     leaving them on real time. It does start a setuid program, for which the
//     loader may ignore the library: see CheckInterposable.
//   - It only covers descendants that keep the environment. A child started
//     with a scrubbed environment (env -i, some sudo configurations) runs on
//     real time.
//   - It works on processes you start, not on ones already running.
//   - The advancing path calls the real clock_gettime through libc, so it keeps
//     the vDSO fast path that the trampoline gives up.
//   - Absolute CLOCK_REALTIME deadlines (pthread_cond_timedwait, sem_timedwait,
//     clock_nanosleep with TIMER_ABSTIME, timerfd, ...) are translated back to real
//     time by the library, so "now + 5s" computed from the fake clock waits 5s. In a
//     frozen clock the wait lasts as long in real time as it was asked to in fake
//     time. This happens when the call is made: an offset changed while a process is
//     already blocked does not affect that wait. The vDSO mode does not translate
//     these. Relative timeouts and the monotonic clocks need nothing.
//
// One library file serves glibc and musl systems alike; Attached reports whether
// it ever loaded into a process, so a command that bypassed it is noticed.
package preload

import (
	"debug/buildinfo"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/bkaznowski/epochd/internal/trampoline"
)

// ErrNotInterposable is returned (wrapped) when a binary cannot be affected by
// LD_PRELOAD: it is a Go binary or statically linked.
var ErrNotInterposable = errors.New("preload: binary cannot be affected by LD_PRELOAD")

const (
	libName   = "libepochd_preload.so"
	stateName = "state"

	// The state file uses the trampoline's field order (see trampoline.go and
	// lib/epochd_preload.c); offSeq is a seqlock counter here rather than the
	// trampoline's plain generation counter.
	offSec  = 0
	offNsec = 8
	offMask = 16
	offSeq  = 24

	// offAttached counts the processes that loaded the library (the library
	// increments it at load time; see lib/epochd_preload.c).
	offAttached = 28
)

// Handle is one fake clock shared by every process started through it.
type Handle struct {
	dir       string
	libPath   string
	statePath string

	mu  sync.Mutex
	mem []byte // MAP_SHARED view of the state file; nil once closed
}

// New creates a clock that advances from target: a process asked for the time
// right now sees target, and one asked a second later sees target plus a second.
func New(target time.Time) (*Handle, error) {
	return NewIn("", target)
}

// NewFrozen creates a clock stopped at target.
func NewFrozen(target time.Time) (*Handle, error) {
	return NewFrozenIn("", target)
}

// NewIn is New with the library and state extracted under dir instead of the
// system temporary directory. A directory is created inside it for this clock,
// and dir itself is created if it does not exist. An empty dir means os.TempDir().
//
// Choose it when the default is unsuitable: $TMPDIR is a private mount that not
// every process shares, it is mounted noexec (the loader maps the library
// executable), or a security product treats a library under /tmp as suspicious.
// Setting TMPDIR instead would work for this process but is inherited by every
// child, which then also puts its own temporary files there.
//
// A relative dir is relative to this process's working directory, whatever that of
// the programs is. A path with a space or a colon in it is an error: LD_PRELOAD is a
// list separated by those, so the loader cannot be given it. A program that runs as
// another user must be able to enter dir; one that is created here is subject to the
// umask.
func NewIn(dir string, target time.Time) (*Handle, error) {
	return newHandle(dir, func(h *Handle) error { return h.SetTime(target) })
}

// NewFrozenIn is NewFrozen with the extraction directory of NewIn.
func NewFrozenIn(dir string, target time.Time) (*Handle, error) {
	return newHandle(dir, func(h *Handle) error { return h.Freeze(target) })
}

// ExtractDir returns the absolute path of the directory that NewIn(dir, ...) extracts
// into, or an error if the loader could not be given a library in it. It creates nothing.
func ExtractDir(dir string) (string, error) {
	if dir == "" {
		dir = os.TempDir()
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	// glibc splits at a space or a colon, musl at any white space or a colon.
	if strings.ContainsAny(abs, ": \t\n\v\f\r") {
		return "", fmt.Errorf("the library cannot be loaded from %q: LD_PRELOAD cannot name a path with a space or a colon in it; choose another directory", abs)
	}
	return abs, nil
}

func newHandle(parent string, init func(*Handle) error) (h *Handle, err error) {
	base, err := ExtractDir(parent)
	if err != nil {
		return nil, fmt.Errorf("preload: %w", err)
	}
	if parent != "" {
		if err := os.MkdirAll(base, 0o755); err != nil {
			return nil, fmt.Errorf("preload: %w", err)
		}
	}
	dir, err := os.MkdirTemp(base, "epochd-preload-*")
	if err != nil {
		return nil, fmt.Errorf("preload: %w", err)
	}
	h = &Handle{
		dir:       dir,
		libPath:   filepath.Join(dir, libName),
		statePath: filepath.Join(dir, stateName),
	}
	defer func() {
		if err != nil {
			h.Close() //nolint:errcheck
			h = nil
		}
	}()

	// MkdirTemp creates the directory 0700, which would stop a child that
	// changes uid (su, sudo -u, a daemon dropping privileges) from opening the
	// library: the loader then ignores the preload with a one-line warning and
	// that process runs on real time. 0711 lets anyone who knows the random
	// name reach the files without being able to list the directory; the files
	// are the public library and a clock, and only we can write to either.
	if err = os.Chmod(dir, 0o711); err != nil {
		return h, fmt.Errorf("preload: %w", err)
	}

	// 0755: the dynamic loader mmaps the library with PROT_EXEC, which also
	// means $TMPDIR must not be on a noexec mount.
	if err = os.WriteFile(h.libPath, library, 0o755); err != nil {
		return h, fmt.Errorf("preload: write library: %w", err)
	}
	f, err := os.OpenFile(h.statePath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return h, fmt.Errorf("preload: create state file: %w", err)
	}
	defer f.Close()
	// Both were created subject to the umask, which can keep other users out of them.
	if err = os.Chmod(h.libPath, 0o755); err != nil {
		return h, fmt.Errorf("preload: %w", err)
	}
	if err = f.Chmod(0o644); err != nil {
		return h, fmt.Errorf("preload: %w", err)
	}
	if err = f.Truncate(trampoline.StateSize); err != nil {
		return h, fmt.Errorf("preload: size state file: %w", err)
	}
	h.mem, err = syscall.Mmap(int(f.Fd()), 0, trampoline.StateSize,
		syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return h, fmt.Errorf("preload: map state file: %w", err)
	}
	if err = init(h); err != nil {
		return h, err
	}
	return h, nil
}

// SetTime sets the clock to target in advancing mode, taking effect for every
// process using this Handle without stopping any of them.
func (h *Handle) SetTime(target time.Time) error {
	sec, nsec := trampoline.Offset(target, kernelNow())
	return h.write(sec, nsec, trampoline.MaskEnabled)
}

// kernelNow asks the kernel for the time, and not time.Now: this program can be on a
// fake clock itself, and the library adds the offset to what the kernel says.
func kernelNow() time.Time {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_REALTIME, &ts); err != nil { // a system call: it does not use the vDSO
		return time.Now()
	}
	return time.Unix(ts.Unix())
}

// Freeze stops the clock at target: every read returns exactly target until
// SetTime, Freeze or Reset is called.
func (h *Handle) Freeze(target time.Time) error {
	return h.write(target.Unix(), int64(target.Nanosecond()), trampoline.MaskFrozen)
}

// Reset snaps the clock back to real time.
func (h *Handle) Reset() error { return h.SetTime(time.Now()) }

// write publishes a new state under a seqlock so readers in other processes
// never act on a half-written mix of the old and new fields.
func (h *Handle) write(sec, nsec int64, mask uint64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.mem == nil {
		return errors.New("preload: handle is closed")
	}
	seq := (*uint32)(unsafe.Pointer(&h.mem[offSeq]))
	atomic.AddUint32(seq, 1) // odd: update in progress
	binary.LittleEndian.PutUint64(h.mem[offSec:], uint64(sec))
	binary.LittleEndian.PutUint64(h.mem[offNsec:], uint64(nsec))
	binary.LittleEndian.PutUint64(h.mem[offMask:], mask)
	atomic.AddUint32(seq, 1) // even: stable
	return nil
}

// Attached returns how many processes have loaded the library for this clock. It
// is how a caller tells "the clock is not working" from "the library never got
// into the process": zero after the command has run means the preload was
// bypassed (a static or Go binary behind a wrapper, a scrubbed environment, a
// noexec $TMPDIR, an incompatible libc) and the command saw real time.
//
// Each exec of a binary that loads the library counts once; a plain fork, which
// shares the parent's mapping, does not. A process running as a different user
// than the one that created the Handle cannot open the state file for writing
// and is not counted, though it still reads the clock.
func (h *Handle) Attached() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.mem == nil {
		return 0
	}
	return int(atomic.LoadUint32((*uint32)(unsafe.Pointer(&h.mem[offAttached]))))
}

// Env returns base (os.Environ() when nil) with LD_PRELOAD and EPOCHD_STATE_FILE
// set for this clock. An existing LD_PRELOAD is kept after ours, except for any
// epochd preload library already in it: two copies would stack (the second reads
// the same EPOCHD_STATE_FILE, which now names this clock) and shift the time
// twice. That happens when a process that is itself running under a preload clock
// starts another.
func (h *Handle) Env(base []string) []string {
	if base == nil {
		base = os.Environ()
	}
	rest, _ := StripEnv(base)
	preload := h.libPath
	out := make([]string, 0, len(rest)+2)
	for _, kv := range rest {
		if v, ok := strings.CutPrefix(kv, "LD_PRELOAD="); ok && v != "" {
			preload = h.libPath + ":" + v
			continue
		}
		out = append(out, kv)
	}
	return append(out, "LD_PRELOAD="+preload, "EPOCHD_STATE_FILE="+h.statePath)
}

// StripEnv returns env without epochd's preload mechanism: the library is
// removed from LD_PRELOAD (the variable goes entirely if nothing else is left in
// it) and EPOCHD_STATE_FILE is dropped. changed reports whether anything was
// removed; if not, env itself is returned.
//
// A process that is faked by ptrace and also loads the preload library would have
// its clock shifted twice: the library calls the real clock_gettime, which the
// vDSO patch then shifts again. The ptrace modes use this so that a command
// started from a process that is itself under a preload clock does not inherit it.
func StripEnv(env []string) (out []string, changed bool) {
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "EPOCHD_STATE_FILE="):
			changed = true
		case strings.HasPrefix(kv, "LD_PRELOAD="):
			v := strings.TrimPrefix(kv, "LD_PRELOAD=")
			kept := stripLibrary(v)
			if kept != v {
				changed = true
			}
			if kept != "" {
				out = append(out, "LD_PRELOAD="+kept)
			}
		default:
			out = append(out, kv)
		}
	}
	if !changed {
		return env, false
	}
	return out, true
}

// stripLibrary removes every epochd preload library from an LD_PRELOAD value.
// The dynamic loader accepts both ':' and ' ' as separators.
func stripLibrary(v string) string {
	var kept []string
	for _, p := range strings.FieldsFunc(v, func(r rune) bool { return r == ':' || r == ' ' }) {
		if filepath.Base(p) != libName {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, ":")
}

// Start starts cmd on this clock. It returns an error wrapping ErrNotInterposable
// when cmd's binary cannot be affected by LD_PRELOAD. Call it for as many
// commands as should share the clock. The caller still owns cmd (Wait, etc.).
func (h *Handle) Start(cmd *exec.Cmd) error {
	if err := CheckInterposable(CommandPath(cmd)); err != nil {
		return err
	}
	return h.StartUnchecked(cmd)
}

// StartUnchecked is Start without the check of cmd's own binary: it only puts
// the library in the environment and starts the command. Use it for a launcher
// that cannot load the library itself but execs a program that can, such as a
// statically linked Python .pex that execs a dynamic interpreter, which Start
// would refuse. Nothing is promised about the launcher; whether anything loaded
// the library is what Attached reports once the command has run.
func (h *Handle) StartUnchecked(cmd *exec.Cmd) error {
	base := cmd.Env
	if base == nil {
		base = cmd.Environ() // unlike os.Environ, it has the PWD that goes with cmd.Dir
	}
	cmd.Env = h.Env(base)
	return cmd.Start()
}

// CommandPath returns the path of the file that cmd will run, for Classify and the
// checks: a relative cmd.Path is relative to cmd.Dir, not to this process's working
// directory.
func CommandPath(cmd *exec.Cmd) string {
	if filepath.IsAbs(cmd.Path) || cmd.Path == "" {
		return cmd.Path
	}
	dir := cmd.Dir
	if dir == "" {
		dir = "."
	}
	// Not filepath.Join, which would drop "x/.." although x may be a symbolic link,
	// and a leading "./", without which the name would be looked up on $PATH.
	return dir + "/" + cmd.Path
}

// Close unmaps the state and removes the temporary directory. Call it only
// after every process started through the Handle has exited: children that
// exec later load the library by path.
func (h *Handle) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	var err error
	if h.mem != nil {
		err = syscall.Munmap(h.mem)
		h.mem = nil
	}
	if rerr := os.RemoveAll(h.dir); err == nil {
		err = rerr
	}
	return err
}

// Start starts cmd on a new advancing clock that reads target right now, and
// returns the Handle controlling it. Close the Handle after cmd exits.
func Start(cmd *exec.Cmd, target time.Time) (*Handle, error) {
	h, err := New(target)
	if err != nil {
		return nil, err
	}
	if err := h.Start(cmd); err != nil {
		h.Close() //nolint:errcheck
		return nil, err
	}
	return h, nil
}

// StartFrozen is like Start with the clock stopped at target.
func StartFrozen(cmd *exec.Cmd, target time.Time) (*Handle, error) {
	h, err := NewFrozen(target)
	if err != nil {
		return nil, err
	}
	if err := h.Start(cmd); err != nil {
		h.Close() //nolint:errcheck
		return nil, err
	}
	return h, nil
}

// Kind says what sort of program a path is, as far as LD_PRELOAD is concerned. It
// is what CheckStrict and the faketime auto modes decide from, exported so a
// caller can write a policy of its own.
type Kind int

const (
	// KindUnknown: the path cannot be read (missing, no permission).
	KindUnknown Kind = iota
	// KindDynamic is a dynamically linked, non-Go ELF binary: the loader runs, so
	// the library loads.
	KindDynamic
	// KindScript is a file that is not an ELF binary, usually an interpreter script.
	// What it does is up to what it execs: the interpreter and any program it goes
	// on to run are loaded dynamically and see the library, unless one of them is
	// a Go or static binary.
	KindScript
	// KindStatic is a statically linked non-Go ELF binary. The library cannot load
	// into it, but it may be a launcher that execs a dynamic program, which then
	// does load it (a Python .pex is the common case).
	KindStatic
	// KindGo is a Go binary, whose runtime reads the vDSO directly.
	KindGo
	// KindSecureExec is a setuid or setgid file, or one with file capabilities. The
	// loader runs such a program in secure-execution mode and ignores LD_PRELOAD.
	KindSecureExec
	// KindOtherArch is an ELF binary this build's library cannot be loaded into: a
	// 32-bit program, or one for another architecture. The loader skips the library
	// with a one-line warning and the program runs on real time.
	KindOtherArch
)

func (k Kind) String() string {
	switch k {
	case KindDynamic:
		return "dynamic"
	case KindScript:
		return "script"
	case KindStatic:
		return "static"
	case KindGo:
		return "go"
	case KindSecureExec:
		return "secure-exec"
	case KindOtherArch:
		return "other-arch"
	}
	return "unknown"
}

// Classify reports the Kind of the program at path (looked up on $PATH if it is
// not a path). It inspects only that file, not what it goes on to execute.
func Classify(path string) Kind {
	k, _ := classify(path)
	return k
}

// classify returns the Kind and, for every Kind except KindDynamic, an error that
// wraps ErrNotInterposable and says why.
func classify(path string) (Kind, error) {
	path = lookPath(path)
	fi, err := os.Stat(path)
	if err != nil {
		return KindUnknown, fmt.Errorf("%w: %v", ErrNotInterposable, err)
	}
	if fi.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return KindSecureExec, fmt.Errorf("%w: %s is setuid/setgid, so the loader ignores LD_PRELOAD for it", ErrNotInterposable, path)
	}
	if sz, err := unix.Getxattr(path, "security.capability", nil); err == nil && sz > 0 {
		return KindSecureExec, fmt.Errorf("%w: %s has file capabilities, so the loader ignores LD_PRELOAD for it", ErrNotInterposable, path)
	}
	return classifyContent(path)
}

func lookPath(path string) string {
	if resolved, err := exec.LookPath(path); err == nil {
		return resolved
	}
	return path
}

// classifyContent is the part of classify that depends only on what is in the file. A
// file that it cannot read is a KindScript.
func classifyContent(path string) (Kind, error) {
	if _, err := buildinfo.ReadFile(path); err == nil {
		return KindGo, fmt.Errorf("%w: %s is a Go binary, whose runtime reads the vDSO directly", ErrNotInterposable, path)
	}
	f, err := elf.Open(path)
	if err != nil {
		return KindScript, fmt.Errorf("%w: %s is not an ELF binary (a script may exec something LD_PRELOAD cannot affect)", ErrNotInterposable, path)
	}
	defer f.Close()
	if f.Class != elf.ELFCLASS64 || f.Machine != nativeMachine {
		return KindOtherArch, fmt.Errorf("%w: %s is a %v %v binary, and the preload library is for %s", ErrNotInterposable, path, f.Class, f.Machine, nativeName)
	}
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return KindDynamic, nil
		}
	}
	return KindStatic, fmt.Errorf("%w: %s is statically linked", ErrNotInterposable, path)
}

// CheckStrict is CheckInterposable for a caller that must be sure, because the
// alternative to preload is a mode that always works and a wrong "yes" leaves the
// process on real time without a word. It returns nil only for a KindDynamic
// binary. Everything CheckInterposable lets through as "cannot tell" is refused
// here: a shell script or other non-ELF file (it may exec a Go or static binary),
// a setuid or setgid file or one with file capabilities (the loader ignores
// LD_PRELOAD for it), and a path that cannot be read.
//
// Errors wrap ErrNotInterposable. The check still sees only the binary itself:
// a dynamic C program that later execs a Go child passes.
func CheckStrict(path string) error {
	_, err := classify(path)
	return err
}

// CheckInterposable reports whether LD_PRELOAD can affect the binary at path,
// returning an error wrapping ErrNotInterposable when it cannot: Go binaries
// read the vDSO directly and static binaries load no dynamic loader.
//
// Anything it cannot classify (a shell script, say) passes. So does a setuid or
// setgid file, or one with file capabilities, if its content is right: the loader
// ignores LD_PRELOAD only if running it changes the user or the privileges, which for
// root it often does not. Attached reports whether the library was loaded. It inspects
// only the binary itself, not what that binary goes on to execute.
func CheckInterposable(path string) error {
	kind, err := classifyContent(lookPath(path))
	if kind == KindScript {
		return nil
	}
	return err
}
