//go:build linux

package faketime

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/inject"
	"github.com/bkaznowski/epochd/pkg/internal/elftest"
	"github.com/bkaznowski/epochd/pkg/preload"
	"github.com/bkaznowski/epochd/pkg/procmem"
)

// A statically linked launcher that execs a dynamic program (a Python .pex is the
// real-world case): the launcher cannot load the library, the program it execs can.
func TestStaticLauncherNeedsPreloadEnv(t *testing.T) {
	needTool(t, "date")
	date, err := exec.LookPath("date")
	if err != nil {
		t.Fatal(err)
	}
	launcher := elftest.Static(t, date)
	target := time.Now().Add(48 * time.Hour)

	s := NewSession(target)
	t.Cleanup(func() { s.Close() }) //nolint:errcheck

	// ModePreload looks at the launcher, finds it static, and refuses.
	if err := s.StartMode(exec.Command(launcher, "-u", "+%s"), ModePreload); !errors.Is(err, preload.ErrNotInterposable) {
		t.Fatalf("ModePreload on a static launcher: got %v, want ErrNotInterposable", err)
	}

	// ModePreloadEnv sets the environment and lets the exec'd date load the library.
	cmd := exec.Command(launcher, "-u", "+%s")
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
	if n, ok := s.handles[0].PreloadAttached(); !ok || n != 1 {
		t.Errorf("PreloadAttached() = (%d, %v), want (1, true): one process loaded the library", n, ok)
	}
}

// A static program that never execs gets nothing from ModePreloadEnv, and the only
// sign is that no process loaded the library.
func TestPreloadEnvOnPlainStaticProgramIsVisibleAsUnattached(t *testing.T) {
	plain := elftest.Static(t, "")
	s := NewSession(time.Now().Add(time.Hour))
	t.Cleanup(func() { s.Close() }) //nolint:errcheck

	cmd := exec.Command(plain)
	if err := s.StartMode(cmd, ModePreloadEnv); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if n, ok := s.handles[0].PreloadAttached(); !ok || n != 0 {
		t.Errorf("PreloadAttached() = (%d, %v), want (0, true)", n, ok)
	}
}

// The lenient auto mode sends a static launcher to ModePreloadEnv by itself, and
// the strict one sends it to ptrace.
func TestAutoModeLenientRunsStaticLauncher(t *testing.T) {
	needTool(t, "date")
	date, _ := exec.LookPath("date")
	launcher := elftest.Static(t, date)
	target := time.Now().Add(72 * time.Hour)

	s := NewSession(target, WithAutoModeLenient())
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	cmd := exec.Command(launcher, "-u", "+%s")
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

// When a process has exec'd and lost its hooks, the error has to say which one.
func TestApplyAllErrorNamesTheProcess(t *testing.T) {
	needTool(t, "sh", "sleep")
	s := NewSession(time.Now().Add(time.Hour)) // ptrace, untracked: an exec loses the hooks
	cmd := exec.Command("sh", "-c", "exec sleep 30")
	if err := s.Start(cmd); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck

	deadline := time.Now().Add(5 * time.Second)
	for !strings.HasSuffix(readBinaryPath(cmd.Process.Pid), "sleep") {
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
