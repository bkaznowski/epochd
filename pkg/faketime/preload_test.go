//go:build linux && (amd64 || arm64)

package faketime

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/elftest"
)

// The preload backend needs no ptrace, so none of these tests are gated on
// ptrace_scope. They run `date`/`sh` because the helper child used by the vDSO
// tests is a Go binary, which LD_PRELOAD cannot affect.

func needTool(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			t.Skipf("%s not available: %v", n, err)
		}
	}
}

func near(got, want int64) bool {
	d := got - want
	return d >= -3 && d <= 3
}

func parseEpoch(t *testing.T, s string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		t.Fatalf("unexpected output %q: %v", s, err)
	}
	return n
}

// loopProc is a long-lived `sh` that prints the date it sees each time it is
// poked, so a test can read the clock of a running process repeatedly.
type loopProc struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func newLoopProc(t *testing.T) *loopProc {
	t.Helper()
	cmd := exec.Command("sh", "-c", "while read x; do date -u +%s; done")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	return &loopProc{cmd: cmd, in: in, out: bufio.NewReader(out)}
}

func (p *loopProc) epoch(t *testing.T) int64 {
	t.Helper()
	if _, err := fmt.Fprintln(p.in, "go"); err != nil {
		t.Fatalf("poke: %v", err)
	}
	line, err := p.out.ReadString('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return parseEpoch(t, line)
}

func TestStartPreload(t *testing.T) {
	needTool(t, "date")
	target := time.Now().Add(48 * time.Hour)

	cmd := exec.Command("date", "-u", "+%s")
	var out bytes.Buffer
	cmd.Stdout = &out
	h, err := StartPreload(cmd, target)
	if err != nil {
		t.Fatalf("StartPreload: %v", err)
	}
	defer h.Close()

	if h.PID() != cmd.Process.Pid {
		t.Errorf("PID() = %d, want %d", h.PID(), cmd.Process.Pid)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if got := parseEpoch(t, out.String()); !near(got, target.Unix()) {
		t.Errorf("process saw %d, want ~%d", got, target.Unix())
	}
	if h.IsAlive() {
		t.Error("IsAlive() should be false after the process exited")
	}
	if d := h.EffectiveTime().Sub(target); d < 0 || d > 5*time.Second {
		t.Errorf("EffectiveTime() is %v off the target, want a small positive drift", d)
	}
}

func TestStartFrozenPreloadHoldsAcrossChildren(t *testing.T) {
	needTool(t, "sh", "date", "sleep")
	target := time.Date(2034, 6, 7, 8, 9, 10, 0, time.UTC)

	cmd := exec.Command("sh", "-c", "date -u +%s; sleep 1.2; date -u +%s")
	var out bytes.Buffer
	cmd.Stdout = &out
	h, err := StartFrozenPreload(cmd, target)
	if err != nil {
		t.Fatalf("StartFrozenPreload: %v", err)
	}
	defer h.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if !h.IsFrozen() {
		t.Error("IsFrozen() = false, want true")
	}
	lines := strings.Fields(out.String())
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %q", out.String())
	}
	for i, l := range lines {
		if got := parseEpoch(t, l); got != target.Unix() {
			t.Errorf("reading %d = %d, want exactly %d", i, got, target.Unix())
		}
	}
}

// SetTime, Freeze, Advance and Reset all take effect on a process that is
// already running, through the same Handle methods the vDSO backend has.
func TestPreloadHandleLiveUpdates(t *testing.T) {
	needTool(t, "sh", "date")
	p := newLoopProc(t)
	h, err := StartPreload(p.cmd, time.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatalf("StartPreload: %v", err)
	}
	defer func() {
		p.in.Close()
		p.cmd.Wait() //nolint:errcheck
		h.Close()
	}()

	if got, want := p.epoch(t), time.Now().Add(24*time.Hour).Unix(); !near(got, want) {
		t.Errorf("initial: %d, want ~%d", got, want)
	}

	later := time.Now().Add(10 * 24 * time.Hour)
	if err := h.SetTime(later); err != nil {
		t.Fatal(err)
	}
	if got := p.epoch(t); !near(got, later.Unix()) {
		t.Errorf("after SetTime: %d, want ~%d", got, later.Unix())
	}

	if err := h.Advance(time.Hour); err != nil {
		t.Fatal(err)
	}
	if got, want := p.epoch(t), later.Add(time.Hour).Unix(); !near(got, want) {
		t.Errorf("after Advance(1h): %d, want ~%d", got, want)
	}

	pinned := time.Date(2041, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := h.Freeze(pinned); err != nil {
		t.Fatal(err)
	}
	if got := p.epoch(t); got != pinned.Unix() {
		t.Errorf("after Freeze: %d, want exactly %d", got, pinned.Unix())
	}
	if !h.IsFrozen() {
		t.Error("IsFrozen() = false after Freeze")
	}

	if err := h.Reset(); err != nil {
		t.Fatal(err)
	}
	if got := p.epoch(t); !near(got, time.Now().Unix()) {
		t.Errorf("after Reset: %d, want ~%d (real time)", got, time.Now().Unix())
	}
}

func TestSessionPreloadSharesOneClock(t *testing.T) {
	needTool(t, "sh", "date")
	target := time.Now().Add(72 * time.Hour)
	s := NewSession(target, WithMode(ModePreload))

	procs := []*loopProc{newLoopProc(t), newLoopProc(t)}
	for _, p := range procs {
		if err := s.Start(p.cmd); err != nil {
			t.Fatalf("Start: %v", err)
		}
	}
	if s.Len() != 2 || len(s.PIDs()) != 2 {
		t.Fatalf("Len=%d PIDs=%v, want 2 processes", s.Len(), s.PIDs())
	}

	check := func(label string, want func() int64, exact bool) {
		t.Helper()
		for i, p := range procs {
			got := p.epoch(t)
			ok := near(got, want())
			if exact {
				ok = got == want()
			}
			if !ok {
				t.Errorf("%s: process %d saw %d, want %d", label, i, got, want())
			}
		}
	}
	check("initial", func() int64 { return target.Unix() }, false)

	later := time.Now().Add(9 * 24 * time.Hour)
	if err := s.SetTime(later); err != nil {
		t.Fatal(err)
	}
	check("SetTime", func() int64 { return later.Unix() }, false)

	pinned := time.Date(2037, 7, 8, 9, 10, 11, 0, time.UTC)
	if err := s.Freeze(pinned); err != nil {
		t.Fatal(err)
	}
	check("Freeze", func() int64 { return pinned.Unix() }, true)

	if err := s.Advance(2 * time.Hour); err != nil {
		t.Fatal(err)
	}
	check("Advance", func() int64 { return pinned.Add(2 * time.Hour).Unix() }, true)

	for _, p := range procs {
		p.in.Close()
		ws, err := s.WaitPID(p.cmd.Process.Pid)
		if err != nil || ws.ExitStatus() != 0 {
			t.Errorf("WaitPID(%d) = (%v, %v), want clean exit", p.cmd.Process.Pid, ws, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// Descendants inherit the clock, so WithTracking has nothing to track and must
// not start a tracer (which would also demand ptrace).
func TestSessionPreloadIgnoresTracking(t *testing.T) {
	needTool(t, "date")
	s := NewSession(time.Now().Add(time.Hour), WithMode(ModePreload), WithTracking())

	cmd := exec.Command("date")
	cmd.Stdout = io.Discard
	if err := s.Start(cmd); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(s.trackers) != 0 {
		t.Errorf("preload sessions should not create ChildTrackers, got %d", len(s.trackers))
	}
	if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
		t.Errorf("WaitPID: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestSessionPreloadRefusesGoBinary(t *testing.T) {
	s := NewSession(time.Now(), WithMode(ModePreload))
	t.Cleanup(func() { s.Close() }) //nolint:errcheck // it removes the library's temporary directory
	err := s.Start(exec.Command(os.Args[0]))
	if !errors.Is(err, ErrNotInterposable) {
		t.Errorf("Start = %v, want an error wrapping ErrNotInterposable", err)
	}
	if s.Len() != 0 {
		t.Errorf("Len = %d, a refused process must not be added", s.Len())
	}
}

func TestSessionPreloadRejectsAttach(t *testing.T) {
	s := NewSession(time.Now(), WithMode(ModePreload))
	err := s.Attach(os.Getpid())
	if err == nil || !strings.Contains(err.Error(), "ModePreload") {
		t.Errorf("Attach = %v, want an error explaining ModePreload cannot attach", err)
	}
	if s.Len() != 0 {
		t.Errorf("Len = %d, want 0", s.Len())
	}
}

func TestSessionPreloadHonoursFakeTimeFilter(t *testing.T) {
	needTool(t, "date")
	s := NewSession(time.Now().Add(100*24*time.Hour), WithMode(ModePreload),
		WithFakeTimeFilter(func(string) bool { return false }))

	cmd := exec.Command("date", "-u", "+%s")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := s.Start(cmd); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
		t.Fatalf("WaitPID: %v", err)
	}
	if got := parseEpoch(t, out.String()); !near(got, time.Now().Unix()) {
		t.Errorf("filtered-out process saw %d, want real time ~%d", got, time.Now().Unix())
	}
	if s.Len() != 0 {
		t.Errorf("Len = %d, a filtered-out process must not get a handle", s.Len())
	}
}

func TestSessionPreloadPruneReleasesDeadHandles(t *testing.T) {
	needTool(t, "true")
	s := NewSession(time.Now().Add(time.Hour), WithMode(ModePreload))
	cmd := exec.Command("true")
	if err := s.Start(cmd); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
		t.Fatalf("WaitPID: %v", err)
	}
	if n := s.Prune(); n != 1 {
		t.Errorf("Prune() = %d, want 1", n)
	}
	if s.Len() != 0 {
		t.Errorf("Len = %d after Prune, want 0", s.Len())
	}
	// Close must still succeed: the pruned handle was already released.
	if err := s.Close(); err != nil {
		t.Errorf("Close after Prune: %v", err)
	}
}

func TestDefaultModeIsVDSO(t *testing.T) {
	if s := NewSession(time.Now()); s.mode != ModeVDSO {
		t.Errorf("default mode = %v, want ModeVDSO so existing callers are unaffected", s.mode)
	}
	if ModeVDSO != 0 {
		t.Error("ModeVDSO must be the zero value")
	}
}

func TestPreloadAttachedExposedOnHandles(t *testing.T) {
	needTool(t, "date")
	cmd := exec.Command("date")
	h, err := StartPreload(cmd, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	cmd.Wait() //nolint:errcheck
	if n, ok := h.PreloadAttached(); !ok || n != 1 {
		t.Errorf("PreloadAttached() = (%d, %v), want (1, true)", n, ok)
	}
	if _, ok := (&Handle{}).PreloadAttached(); ok {
		t.Error("a handle with no preload backend must report ok=false")
	}
}

func TestPickModePrecedence(t *testing.T) {
	needTool(t, "date")
	vdso, pre := ModeVDSO, ModePreload
	always := func(m Mode) ModeFilter { return func(string) Mode { return m } }
	script := func(t *testing.T) string {
		p := t.TempDir() + "/s.sh"
		if err := os.WriteFile(p, []byte("#!/bin/sh\ntrue\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	self, _ := os.Executable() // a Go binary
	static := elftest.Static(t, "")

	cases := []struct {
		name     string
		path     string
		attach   bool
		explicit *Mode
		def      Mode
		filter   ModeFilter
		auto     autoPolicy
		want     Mode
	}{
		{"default", "date", false, nil, ModeVDSO, nil, autoOff, ModeVDSO},
		{"WithMode default", "date", false, nil, ModePreload, nil, autoOff, ModePreload},

		{"strict: dynamic C binary gets preload", "date", false, nil, ModeVDSO, nil, autoStrict, ModePreload},
		{"strict: Go binary gets vdso", self, false, nil, ModeVDSO, nil, autoStrict, ModeVDSO},
		{"strict: script gets vdso", script(t), false, nil, ModeVDSO, nil, autoStrict, ModeVDSO},
		{"strict: static binary gets vdso", static, false, nil, ModeVDSO, nil, autoStrict, ModeVDSO},
		{"strict: unreadable path gets vdso", "/nonexistent/x", false, nil, ModeVDSO, nil, autoStrict, ModeVDSO},
		{"strict overrides WithMode(preload) for a Go binary", self, false, nil, ModePreload, nil, autoStrict, ModeVDSO},
		{"strict: attach is always vdso", "date", true, nil, ModeVDSO, nil, autoStrict, ModeVDSO},

		{"lenient: dynamic C binary gets preload", "date", false, nil, ModeVDSO, nil, autoLenient, ModePreload},
		{"lenient: script gets preload", script(t), false, nil, ModeVDSO, nil, autoLenient, ModePreload},
		{"lenient: static binary gets preload-env", static, false, nil, ModeVDSO, nil, autoLenient, ModePreloadEnv},
		{"lenient: Go binary still gets vdso", self, false, nil, ModeVDSO, nil, autoLenient, ModeVDSO},
		{"lenient: unreadable path gets vdso", "/nonexistent/x", false, nil, ModeVDSO, nil, autoLenient, ModeVDSO},
		{"lenient: attach is always vdso", "date", true, nil, ModeVDSO, nil, autoLenient, ModeVDSO},

		{"filter beats auto", self, false, nil, ModeVDSO, always(pre), autoStrict, ModePreload},
		{"explicit beats filter", "date", false, &vdso, ModeVDSO, always(pre), autoStrict, ModeVDSO},
		{"explicit beats auto", "date", false, &vdso, ModeVDSO, nil, autoLenient, ModeVDSO},
		{"explicit preload beats auto", self, false, &pre, ModeVDSO, nil, autoStrict, ModePreload},
	}
	for _, c := range cases {
		if got := pickMode(c.path, c.attach, c.explicit, c.def, c.filter, c.auto); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// End to end: a session with auto mode fakes a dynamic binary through preload
// (no tracer) and a Go binary through ptrace, on one clock.
func TestSessionAutoModeMixesBackends(t *testing.T) {
	needTool(t, "date")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := NewSession(time.Now().Add(100*24*time.Hour), WithAutoMode())
	t.Cleanup(func() { s.Close() }) //nolint:errcheck

	dateCmd := exec.Command("date", "-u", "+%s")
	var out bytes.Buffer
	dateCmd.Stdout = &out
	if err := s.Start(dateCmd); err != nil {
		t.Fatalf("Start date: %v", err)
	}
	goCmd := exec.Command(exe, "-test.run=TestFaketimeHelper", "-test.v")
	goCmd.Env = append(os.Environ(), helperEnv+"=1")
	if err := s.Start(goCmd); err != nil {
		t.Fatalf("Start Go helper: %v", err)
	}
	t.Cleanup(func() { goCmd.Process.Kill(); goCmd.Wait() }) //nolint:errcheck

	if _, err := s.WaitPID(dateCmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if got, want := parseEpoch(t, out.String()), time.Now().Add(100*24*time.Hour).Unix(); !near(got, want) {
		t.Errorf("date saw %d, want ~%d", got, want)
	}

	var pre, vdso int
	s.mu.Lock()
	for _, h := range s.handles {
		if h.pre != nil {
			pre++
		} else {
			vdso++
		}
	}
	s.mu.Unlock()
	if pre != 1 || vdso != 1 {
		t.Errorf("handles: %d preload, %d vdso; want one of each", pre, vdso)
	}
}
