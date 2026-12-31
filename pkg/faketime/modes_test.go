//go:build linux && (amd64 || arm64)

package faketime

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/elftest"
	"github.com/bkaznowski/epochd/internal/inject"
	"github.com/bkaznowski/epochd/internal/preload"
	"github.com/bkaznowski/epochd/internal/procmem"
)

// epochPrinter returns a dynamic program that prints the Unix time, and the arguments to
// run it with. It is `date` where that is a program of its own. Where date is an applet of
// a multi-call binary (busybox, or coreutils on Alpine) the applet is chosen by argv[0],
// which the static launcher does not pass on, so a small C program stands in.
func epochPrinter(t *testing.T) (string, []string) {
	t.Helper()
	if date, err := exec.LookPath("date"); err == nil {
		if real, err := filepath.EvalSymlinks(date); err == nil && filepath.Base(real) == "date" {
			return date, []string{"-u", "+%s"}
		}
	}
	return buildC(t, "epoch", `#include <stdio.h>
#include <time.h>
int main(void) { printf("%ld\n", (long)time(NULL)); return 0; }
`), nil
}

// A statically linked launcher that execs a dynamic program (a Python .pex is the
// real-world case): the launcher cannot load the library, the program it execs can.
func TestStaticLauncherNeedsPreloadEnv(t *testing.T) {
	prog, progArgs := epochPrinter(t)
	launcher := elftest.Static(t, prog)
	target := time.Now().Add(48 * time.Hour)

	s := NewSession(target)
	t.Cleanup(func() { s.Close() }) //nolint:errcheck

	// ModePreload looks at the launcher, finds it static, and refuses.
	if err := s.StartMode(exec.Command(launcher, progArgs...), ModePreload); !errors.Is(err, ErrNotInterposable) {
		t.Fatalf("ModePreload on a static launcher: got %v, want ErrNotInterposable", err)
	}

	// ModePreloadEnv sets the environment and lets the exec'd date load the library.
	cmd := exec.Command(launcher, progArgs...)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := s.StartMode(cmd, ModePreloadEnv); err != nil {
		t.Fatalf("ModePreloadEnv: %v", err)
	}
	if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if got := parseEpoch(t, out.String()); !near(got, target.Unix()) {
		t.Errorf("the program behind the launcher saw %d, want ~%d", got, target.Unix())
	}
	// The launcher did not load the library; the date it exec'd did.
	if n, ok := s.PreloadAttached(); !ok || n != 1 {
		t.Errorf("PreloadAttached() = (%d, %v), want (1, true): one process loaded the library", n, ok)
	}
}

// A static program that never execs gets nothing from ModePreloadEnv, and the only
// sign is that no process loaded the library.
func TestPreloadEnvOnPlainStaticProgramIsVisibleAsUnattached(t *testing.T) {
	plain := elftest.Static(t, "")
	s := NewSession(time.Now().Add(time.Hour))
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	if _, ok := s.PreloadAttached(); ok {
		t.Error("PreloadAttached() is ok before the session used preload mode")
	}

	cmd := exec.Command(plain)
	if err := s.StartMode(cmd, ModePreloadEnv); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if n, ok := s.PreloadAttached(); !ok || n != 0 {
		t.Errorf("PreloadAttached() = (%d, %v), want (0, true)", n, ok)
	}
}

// The lenient auto mode sends a static launcher to ModePreloadEnv by itself, and
// the strict one sends it to ptrace.
func TestAutoModeLenientRunsStaticLauncher(t *testing.T) {
	prog, progArgs := epochPrinter(t)
	launcher := elftest.Static(t, prog)
	target := time.Now().Add(72 * time.Hour)

	s := NewSession(target, WithAutoModeLenient())
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	cmd := exec.Command(launcher, progArgs...)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := s.Start(cmd); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if got := parseEpoch(t, out.String()); !near(got, target.Unix()) {
		t.Errorf("saw %d, want ~%d", got, target.Unix())
	}
	if s.handles[0].pre == nil {
		t.Error("the launcher was not started in a preload mode")
	}
}

// Sixty processes must not make sixty directories and library copies.
func TestSessionSharesOnePreloadDir(t *testing.T) {
	needTool(t, "date")
	dir := filepath.Join(t.TempDir(), "preload") // does not exist yet: the session creates it
	s := NewSession(time.Now().Add(time.Hour), WithMode(ModePreload), WithPreloadDir(dir))

	for i := 0; i < 5; i++ {
		cmd := exec.Command("date")
		if err := s.Start(cmd); err != nil {
			t.Fatalf("Start %d: %v", i, err)
		}
		if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
			t.Fatal(err)
		}
	}
	dirs, _ := filepath.Glob(filepath.Join(dir, "epochd-preload-*"))
	if len(dirs) != 1 {
		t.Fatalf("5 processes made %d preload directories under %s, want 1: %v", len(dirs), dir, dirs)
	}
	if _, err := os.Stat(filepath.Join(dirs[0], "libepochd_preload.so")); err != nil {
		t.Errorf("library not in the configured directory: %v", err)
	}
	// Every handle shares the one clock, so closing one must not pull it from the others.
	if err := s.handles[0].Close(); err != nil {
		t.Errorf("Handle.Close on a session's handle: %v", err)
	}
	if _, err := os.Stat(dirs[0]); err != nil {
		t.Errorf("closing one handle removed the shared directory: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "epochd-preload-*")); len(left) != 0 {
		t.Errorf("Close left %v behind", left)
	}
}

// The clock belongs to the session, so a process that outlives its leader keeps
// following SetTime after the leader's handle is pruned.
func TestPreloadDescendantFollowsSetTimeAfterLeaderPruned(t *testing.T) {
	needTool(t, "sh", "date", "sleep")
	s := NewSession(time.Now().Add(time.Hour), WithMode(ModePreload))
	t.Cleanup(func() { s.Close() }) //nolint:errcheck

	stamp := filepath.Join(t.TempDir(), "stamp")
	// A background loop that keeps writing the date it sees; the shell then exits.
	script := `while true; do date -u +%s > "$1.tmp"; mv "$1.tmp" "$1"; sleep 0.2; done >/dev/null 2>&1 </dev/null & echo $!`
	cmd := exec.Command("sh", "-c", script, "sh", stamp)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := s.Start(cmd); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	loop, err := strconv.Atoi(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatalf("pid of the background loop from %q: %v", out.String(), err)
	}
	t.Cleanup(func() { syscall.Kill(loop, syscall.SIGKILL) }) //nolint:errcheck

	if n := s.Prune(); n != 1 {
		t.Fatalf("Prune() = %d, want 1: the leader has exited", n)
	}
	if s.Len() != 0 {
		t.Fatalf("Len = %d after pruning the only handle", s.Len())
	}

	target := time.Now().Add(5 * 24 * time.Hour)
	if err := s.SetTime(target); err != nil {
		t.Fatalf("SetTime with no process handles left: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, _ := os.ReadFile(stamp)
		if got, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil && near(got, target.Unix()) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the orphaned loop never moved to %d; stamp = %q", target.Unix(), b)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A process that has exited but has not been waited for yet is a zombie. Nothing
// can be written to it; the session must carry on rather than fail.
func TestSetTimeSkipsProcessThatHasExited(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := NewSession(time.Now().Add(time.Hour))
	cmd := exec.Command(exe, "-test.run=TestFaketimeHelper", "-test.v")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	if err := s.Start(cmd); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck

	cmd.Process.Kill() //nolint:errcheck
	deadline := time.Now().Add(5 * time.Second)
	for processRunning(cmd.Process.Pid) { // exited, not yet reaped
		if time.Now().After(deadline) {
			t.Fatal("process did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if s.handles[0].IsAlive() {
		t.Error("IsAlive() = true for a zombie")
	}

	if err := s.SetTime(time.Now().Add(2 * time.Hour)); err != nil {
		t.Fatalf("SetTime with an exited process in the session: %v", err)
	}
	if s.Len() != 0 {
		t.Errorf("Len = %d, the exited process should have been dropped", s.Len())
	}
}

func execedSleep(pid int) bool {
	if strings.HasSuffix(readBinaryPath(pid), "sleep") {
		return true
	}
	comm, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	return strings.TrimSpace(string(comm)) == "sleep"
}

// When a process has exec'd and lost its hooks, the error has to say which one.
func TestApplyAllErrorNamesTheProcess(t *testing.T) {
	needTool(t, "sh", "sleep")
	s := NewSession(time.Now().Add(time.Hour)) // ptrace, untracked: an exec loses the hooks
	cmd := exec.Command("sh", "-c", "exec sleep 30")
	if err := s.Start(cmd); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck

	// On a system whose sleep is an applet of one multi-call binary (Alpine's busybox or
	// coreutils) the executable is that binary, so the name the shell exec'd is read from
	// comm as well: the kernel takes it from the path given to execve.
	deadline := time.Now().Add(5 * time.Second)
	for !execedSleep(cmd.Process.Pid) {
		if time.Now().After(deadline) {
			t.Fatalf("the shell never exec'd sleep (exe = %q)", readBinaryPath(cmd.Process.Pid))
		}
		time.Sleep(10 * time.Millisecond)
	}

	err := s.SetTime(time.Now().Add(2 * time.Hour))
	if !errors.Is(err, inject.ErrHooksLost) {
		t.Fatalf("SetTime = %v, want an error wrapping ErrHooksLost", err)
	}
	for _, want := range []string{"pid " + strconv.Itoa(cmd.Process.Pid), cmd.Path} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// A death signal is tied to the thread that created the child. The child is
// created on the tracer's pinned thread, which used to exit as soon as the
// injection was done, killing the child with it.
func TestStartKeepsChildWithPdeathsigAlive(t *testing.T) {
	needTool(t, "sleep")
	// Go never ends the process's main thread, so a tracer that happens to run on
	// it would never signal anything; use up that case first (see procmem tests).
	for i := 0; i < 50; i++ {
		tr := procmem.NewTracer()
		tid, _ := tr.TID()
		tr.Close()
		if tid != os.Getpid() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	h, err := Start(cmd, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck

	time.Sleep(700 * time.Millisecond)
	if !h.IsAlive() {
		t.Fatal("the child was killed by its death signal right after Start")
	}
}

// A target far from now used to be squeezed through a time.Duration, which holds
// about ±292 years and saturates silently: a clock set to the year 9999 read 2319.
func TestTargetsFarFromNowAreNotClamped(t *testing.T) {
	needTool(t, "date")
	cases := []struct {
		name   string
		target time.Time
	}{
		{"+50y", time.Now().AddDate(50, 0, 0)},
		{"+400y", time.Now().AddDate(400, 0, 0)},
		{"year 9999", time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"1946, before the epoch", time.Now().AddDate(-80, 0, 0)},
		{"-400y", time.Now().AddDate(-400, 0, 0)},
		{"zero time.Time", time.Time{}},
	}
	for _, mode := range []Mode{ModePreload, ModeVDSO} {
		for _, c := range cases {
			mode, c := mode, c
			t.Run(mode.String()+"/"+c.name, func(t *testing.T) {
				s := NewSession(c.target, WithMode(mode))
				t.Cleanup(func() { s.Close() }) //nolint:errcheck
				cmd := exec.Command("date", "-u", "+%s")
				var out bytes.Buffer
				cmd.Stdout = &out
				if err := s.Start(cmd); err != nil {
					t.Fatalf("Start: %v", err)
				}
				cmd.Wait() //nolint:errcheck
				got, err := strconv.ParseInt(strings.TrimSpace(out.String()), 10, 64)
				if err != nil {
					t.Fatalf("date printed %q", out.String())
				}
				if d := got - c.target.Unix(); d < -3 || d > 3 {
					t.Errorf("date printed %d, want ~%d: off by %d s (%.1f years)", got, c.target.Unix(), d, float64(d)/31556952)
				}
				if d := s.EffectiveTime().Sub(c.target).Abs(); c.target.Year() > 1700 && c.target.Year() < 2300 && d > 5*time.Second {
					t.Errorf("Session.EffectiveTime is %v from the target", d)
				}
			})
		}
	}
	// the session's own bookkeeping, with no process involved
	for _, target := range []time.Time{time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), {}, time.Now().AddDate(-500, 0, 0)} {
		s := NewSession(target)
		if d := s.EffectiveTime().Sub(target); d < 0 || d > 2*time.Second {
			// Sub saturates too, so compare in seconds
			if diff := s.EffectiveTime().Unix() - target.Unix(); diff < 0 || diff > 2 {
				t.Errorf("Session.EffectiveTime for target %v is %d s off", target, diff)
			}
		}
	}
}

// A tracked process that exits on its own is not a failure: Close, Err and Wait
// must not report one. (Close used to return "parent process N exited
// unexpectedly" after every normal exit.)
func TestTrackedProcessExitingIsNotAnError(t *testing.T) {
	needTool(t, "true")
	s := NewSession(time.Now().Add(time.Hour), WithTracking())
	cmd := exec.Command("true")
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	ws, err := s.WaitPID(cmd.Process.Pid)
	if err != nil || !ws.Exited() || ws.ExitStatus() != 0 {
		t.Fatalf("WaitPID = %v, %v", ws, err)
	}
	for _, ct := range s.trackers {
		if err := ct.Err(); err != nil {
			t.Errorf("Err after a normal exit: %v", err)
		}
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close after a normal exit: %v", err)
	}
}

// Many Advances at once must add up: each reads the clock and writes the shifted
// one, and two that both started from the same time used to lose one of them.
func TestConcurrentAdvancesAddUp(t *testing.T) {
	s := NewSession(time.Now().Add(time.Hour))
	const goroutines, each = 8, 40
	base := s.EffectiveTime()
	began := time.Now()
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if err := s.Advance(time.Hour); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	want := base.Add(goroutines * each * time.Hour).Add(time.Since(began))
	if d := s.EffectiveTime().Sub(want); d < -2*time.Second || d > 2*time.Second {
		t.Errorf("after %d concurrent Advance(1h) the clock is %v from where it should be (an Advance was lost)", goroutines*each, d)
	}
}

// A process started while the clock is being moved must end up on the session's
// clock, not on the one it was started with.
func TestProcessStartedDuringSetTimeEndsUpOnTheSessionClock(t *testing.T) {
	needTool(t, "date", "sleep")
	exe, _ := os.Executable()
	for _, mode := range []Mode{ModeVDSO, ModePreload} {
		mode := mode
		t.Run(mode.String(), func(t *testing.T) {
			s := NewSession(time.Now().Add(time.Hour), WithMode(mode))
			t.Cleanup(func() { s.Close() }) //nolint:errcheck

			var stop atomic.Bool
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; !stop.Load(); i++ {
					s.SetTime(time.Now().Add(time.Duration(2+i%5) * 24 * time.Hour)) //nolint:errcheck
				}
			}()
			var procs []*exec.Cmd
			for i := 0; i < 16; i++ {
				cmd := exec.Command(exe, "-test.run=TestFaketimeHelper$", "-test.v")
				cmd.Env = append(os.Environ(), helperEnv+"=1")
				if mode == ModePreload {
					cmd = exec.Command("sleep", "30")
				}
				if err := s.Start(cmd); err != nil {
					t.Fatalf("Start: %v", err)
				}
				procs = append(procs, cmd)
			}
			stop.Store(true)
			wg.Wait()
			t.Cleanup(func() {
				for _, c := range procs {
					c.Process.Kill() //nolint:errcheck
					c.Wait()         //nolint:errcheck
				}
			})
			// Every handle must agree with the session. (Reading a process's clock
			// would need output; the handle records what it was last told.)
			want := s.EffectiveTime()
			s.mu.Lock()
			handles := append([]*Handle(nil), s.handles...)
			s.mu.Unlock()
			for i, h := range handles {
				h.mu.Lock()
				got := h.effectiveTime()
				h.mu.Unlock()
				if d := got.Sub(want); d < -2*time.Second || d > 2*time.Second {
					t.Errorf("handle %d is %v from the session's clock", i, d)
				}
			}
		})
	}
}

// A SetTime that cannot reach every process must still leave the session, the
// shared preload clock and the processes it did reach on one clock.
func TestPartialSetTimeFailureKeepsTheSessionConsistent(t *testing.T) {
	needTool(t, "sh", "sleep")
	s := NewSession(time.Now().Add(time.Hour), WithModeFilter(func(p string) Mode {
		if strings.HasSuffix(p, "sleep") && !strings.Contains(p, "sh") {
			return ModePreload
		}
		return ModeVDSO
	}))
	t.Cleanup(func() { s.Close() }) //nolint:errcheck

	// ptrace-faked, then execs: it loses its hooks, so it can no longer be reached.
	lost := exec.Command("sh", "-c", "exec sleep 30")
	if err := s.StartMode(lost, ModeVDSO); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lost.Process.Kill(); lost.Wait() }) //nolint:errcheck
	waitFor(5*time.Second, func() bool { return strings.HasSuffix(readBinaryPath(lost.Process.Pid), "sleep") })

	pre := exec.Command("sleep", "30")
	if err := s.StartMode(pre, ModePreload); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pre.Process.Kill(); pre.Wait() }) //nolint:errcheck

	target := time.Now().Add(5 * 24 * time.Hour)
	err := s.SetTime(target)
	if err == nil || !errors.Is(err, inject.ErrHooksLost) {
		t.Fatalf("SetTime = %v, want an error wrapping ErrHooksLost for the process that exec'd", err)
	}
	if d := s.EffectiveTime().Sub(target); d < -2*time.Second || d > 2*time.Second {
		t.Errorf("after a partial failure Session.EffectiveTime is %v from the requested time: the session and the processes it did reach disagree", d)
	}
	// and what the session says is what a new process gets
	s.mu.Lock()
	var preH *Handle
	for _, h := range s.handles {
		if h.pre != nil {
			preH = h
		}
	}
	s.mu.Unlock()
	preH.mu.Lock()
	got := preH.effectiveTime()
	preH.mu.Unlock()
	if d := got.Sub(target); d < -2*time.Second || d > 2*time.Second {
		t.Errorf("the preload process is %v from the requested time", d)
	}
}

// waitFor polls cond until it is true or the timeout passes.
func waitFor(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

// Attaching to a process that already has the preload library loaded would shift
// its clock twice (the library calls the real clock_gettime, which the vDSO patch
// shifts again). Refused instead.
func TestAttachRefusesAProcessThatHasThePreloadLibrary(t *testing.T) {
	needTool(t, "sleep")
	pre := NewSession(time.Now().Add(24*time.Hour), WithMode(ModePreload))
	t.Cleanup(func() { pre.Close() }) //nolint:errcheck
	cmd := exec.Command("sleep", "30")
	if err := pre.Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	// the loader maps the library before main runs, but give exec a moment
	waitFor(3*time.Second, func() bool { return checkNotPreloaded(cmd.Process.Pid) != nil })

	for name, attach := range map[string]func() error{
		"Attach":               func() error { _, err := Attach(cmd.Process.Pid, time.Now()); return err },
		"AttachFrozen":         func() error { _, err := AttachFrozen(cmd.Process.Pid, time.Now()); return err },
		"AttachWithTracking":   func() error { _, err := AttachWithTracking(cmd.Process.Pid, time.Now()); return err },
		"Session.Attach":       func() error { return NewSession(time.Now()).Attach(cmd.Process.Pid) },
		"AttachFrozenTracking": func() error { _, err := AttachFrozenWithTracking(cmd.Process.Pid, time.Now()); return err },
	} {
		if err := attach(); !errors.Is(err, ErrPreloadLoaded) {
			t.Errorf("%s = %v, want ErrPreloadLoaded", name, err)
		}
	}

	// a process without the library is still attachable
	plain := exec.Command("sleep", "30")
	plain.Start()                                            //nolint:errcheck
	t.Cleanup(func() { plain.Process.Kill(); plain.Wait() }) //nolint:errcheck
	if err := NewSession(time.Now().Add(time.Hour)).Attach(plain.Process.Pid); err != nil {
		t.Errorf("Attach to an ordinary process: %v", err)
	}
}

// A command started in a ptrace mode from a process that is itself under a
// preload clock must not inherit the library.
func TestPtraceModeDropsAnInheritedPreloadEnvironment(t *testing.T) {
	needTool(t, "sh")
	outer, err := preload.New(time.Now().Add(100 * 24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer outer.Close()
	cmd := exec.Command("sh", "-c", `printf '%s|%s' "$LD_PRELOAD" "$EPOCHD_STATE_FILE"`)
	cmd.Env = outer.Env(append(os.Environ(), "LD_PRELOAD=/lib/unrelated.so"))
	var out bytes.Buffer
	cmd.Stdout = &out
	s := NewSession(time.Now().Add(time.Hour)) // ModeVDSO
	if err := s.Start(cmd); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cmd.Wait() //nolint:errcheck
	got := out.String()
	if strings.Contains(got, "libepochd_preload") || strings.Contains(got, "epochd-preload") {
		t.Errorf("the command inherited the preload library: %q", got)
	}
	if !strings.Contains(got, "/lib/unrelated.so") {
		t.Errorf("an unrelated LD_PRELOAD entry was lost: %q", got)
	}
}

// "operation not permitted" from a failed fork/exec reads like a problem with the
// program; when it is really ptrace being refused the error says so.
func TestExplainPtrace(t *testing.T) {
	err := explainPtrace(fmt.Errorf("fork/exec /usr/bin/sleep: %w", syscall.EPERM))
	if !strings.Contains(err.Error(), "ptrace") || !errors.Is(err, syscall.EPERM) {
		t.Errorf("hint missing or the error no longer wraps EPERM: %v", err)
	}
	// What a program that runs as another user gives.
	err = explainPtrace(fmt.Errorf("opening mem: %w", &fs.PathError{Op: "open", Path: "/proc/1/mem", Err: syscall.EACCES}))
	if !strings.Contains(err.Error(), "another user") || !strings.Contains(err.Error(), "CAP_SYS_PTRACE") || !errors.Is(err, syscall.EACCES) {
		t.Errorf("hint missing or the error no longer wraps EACCES: %v", err)
	}
	err = explainPtrace(fmt.Errorf("ptrace: %w", syscall.ENOSYS))
	if !strings.Contains(err.Error(), "does not have a call") || strings.Contains(err.Error(), "not to be permitted") || !errors.Is(err, syscall.ENOSYS) {
		t.Errorf("hint missing or wrong, or the error no longer wraps ENOSYS: %v", err)
	}
	for _, plain := range []error{
		fmt.Errorf("no such file: %w", syscall.ENOENT),
		&fs.PathError{Op: "fork/exec", Path: "/etc/passwd", Err: syscall.EACCES}, // not executable
	} {
		if explainPtrace(plain) != plain {
			t.Errorf("an unrelated error was changed: %v", plain)
		}
	}
}
