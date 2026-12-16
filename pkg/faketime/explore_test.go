//go:build linux && amd64 && explore

package faketime

// Exploratory probes: slow, environment-specific or informational (idle CPU of tracked
// processes, what a tracked process leaves behind, behaviour with ptrace blocked, ...).
// They are not part of the normal suite; they share the helpers in reliability_test.go.
//
//	go test -tags explore -race -run 'TestExplore' -v .

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestExploreIdleTrackedCPU(t *testing.T) {
	needTool(t, "sleep")
	for _, n := range []int{1, 10, 40} {
		s := NewSession(time.Now().Add(time.Hour), WithTracking())
		var cmds []*exec.Cmd
		for i := 0; i < n; i++ {
			cmd := exec.Command("sleep", "60")
			if err := s.Start(cmd); err != nil {
				t.Fatalf("Start: %v", err)
			}
			cmds = append(cmds, cmd)
		}
		time.Sleep(500 * time.Millisecond)
		c0, w0 := cpuSeconds(), time.Now()
		time.Sleep(4 * time.Second)
		c1, w1 := cpuSeconds(), time.Now()
		t.Logf("%2d idle tracked processes: %.1f%% of one CPU", n, 100*(c1-c0)/w1.Sub(w0).Seconds())
		for _, c := range cmds {
			c.Process.Kill() //nolint:errcheck
		}
		s.Close() //nolint:errcheck
	}
}

func TestExploreWhatLeaksWhenTracked(t *testing.T) {
	needTool(t, "true")
	kinds := func() map[string]int {
		m := map[string]int{}
		es, _ := os.ReadDir("/proc/self/fd")
		for _, e := range es {
			l, _ := os.Readlink("/proc/self/fd/" + e.Name())
			if strings.Contains(l, "pidfd") {
				l = "pidfd"
			}
			m[l]++
		}
		return m
	}
	before := kinds()
	s := NewSession(time.Now().Add(time.Hour), WithTracking())
	for i := 0; i < 40; i++ {
		cmd := exec.Command("true")
		if err := s.Start(cmd); err != nil {
			t.Fatal(err)
		}
		s.WaitPID(cmd.Process.Pid) //nolint:errcheck
	}
	s.Close() //nolint:errcheck
	after := kinds()
	for k, v := range after {
		if v > before[k] {
			t.Logf("%-28s %d -> %d", k, before[k], v)
		}
	}
	runtime.GC()
	time.Sleep(300 * time.Millisecond)
	runtime.GC()
	time.Sleep(300 * time.Millisecond)
	t.Logf("after two GCs: %v pidfds", kinds()["pidfd"])
}

// ---------------------------------------------------------------------------
// E4: both mechanisms on one process shift the clock twice.
// ---------------------------------------------------------------------------
func TestExploreDoubleShift(t *testing.T) {
	prog := buildC(t, "clockreader", clockreaderC)
	const off = 24 * time.Hour
	target := time.Now().Add(off)

	s := NewSession(target, WithMode(ModePreload))
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	cmd := exec.Command(prog, "50", "400")
	stdout, _ := cmd.StdoutPipe()
	var lr lineReader
	go lr.run(stdout)
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	if !waitFor(5*time.Second, func() bool { _, ok := lr.latest(); return ok }) {
		t.Fatal("no output")
	}
	l, _ := lr.latest()
	t.Logf("under preload alone: clock is %+d s from the target", l.r-target.Unix())

	// A second, vdso-mode, session attaches to the same process.
	s2 := NewSession(target)
	t.Cleanup(func() { s2.Close() }) //nolint:errcheck
	if err := s2.Attach(cmd.Process.Pid); err != nil {
		t.Logf("Attach to a process that already has the preload library: %v (good: refused)", err)
		return
	}
	time.Sleep(300 * time.Millisecond)
	l, _ = lr.latest()
	if d := l.r - target.Unix(); d < -5 || d > 5 {
		t.Errorf("after Attach the clock is %+d s (%.1f h) from the target: the two mechanisms stacked", d, float64(d)/3600)
	}
}

// ---------------------------------------------------------------------------
// E13: a 32-bit binary cannot load the 64-bit preload library, nor be patched.
// ---------------------------------------------------------------------------
func TestExploreClassify32Bit(t *testing.T) {
	// A minimal ELF32 (i386) file with a PT_INTERP header: dynamically linked.
	var b bytes.Buffer
	w := func(v any) { binaryWrite(&b, v) }
	b.Write([]byte{0x7f, 'E', 'L', 'F', 1, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	w(uint16(2))
	w(uint16(3))
	w(uint32(1)) // ET_EXEC, EM_386, version
	w(uint32(0x08048000))
	w(uint32(52))
	w(uint32(0))
	w(uint32(0))
	w(uint16(52))
	w(uint16(32))
	w(uint16(1))
	w(uint16(40))
	w(uint16(0))
	w(uint16(0))
	w(uint32(3))
	w(uint32(52 + 32))
	w(uint32(0x08048000))
	w(uint32(0x08048000)) // PT_INTERP
	w(uint32(0))
	w(uint32(0))
	w(uint32(4))
	w(uint32(1))
	p := filepath.Join(t.TempDir(), "elf32")
	if err := os.WriteFile(p, b.Bytes(), 0o755); err != nil {
		t.Fatal(err)
	}
	s := NewSession(time.Now().Add(time.Hour), WithMode(ModePreload))
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	err := s.Start(exec.Command(p))
	t.Logf("Start of a dynamic 32-bit ELF in preload mode: %v", err)
	if err == nil {
		t.Errorf("a 32-bit binary was accepted for preload mode: the 64-bit library cannot load into it, so it would run on real time")
	}
}

// ---------------------------------------------------------------------------
// E1: targets far from now. time.Duration saturates at about +-292 years, so a
// target beyond that would silently get the wrong offset.
// ---------------------------------------------------------------------------
func TestExploreFarTargets(t *testing.T) {
	prog := buildC(t, "clockreader", clockreaderC)
	cases := []struct {
		name   string
		target time.Time
	}{
		{"+50y", time.Now().AddDate(50, 0, 0)},
		{"+250y", time.Now().AddDate(250, 0, 0)},
		{"+400y", time.Now().AddDate(400, 0, 0)},
		{"year 9999", time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"-30y (1996)", time.Now().AddDate(-30, 0, 0)},
		{"-80y (1946, before the epoch)", time.Now().AddDate(-80, 0, 0)},
		{"-400y", time.Now().AddDate(-400, 0, 0)},
		{"zero time.Time", time.Time{}},
	}
	for _, mode := range []Mode{ModePreload, ModeVDSO} {
		for _, c := range cases {
			c := c
			t.Run(mode.String()+"/"+c.name, func(t *testing.T) {
				s := NewSession(c.target, WithMode(mode))
				t.Cleanup(func() { s.Close() }) //nolint:errcheck
				cmd := exec.Command(prog, "50", "6")
				var out bytes.Buffer
				cmd.Stdout = &out
				if err := s.Start(cmd); err != nil {
					t.Fatalf("Start: %v", err)
				}
				cmd.Wait() //nolint:errcheck
				lines := strings.Split(strings.TrimSpace(out.String()), "\n")
				l, ok := parseClockLine(lines[len(lines)-1])
				if !ok {
					t.Fatalf("no output: %q", out.String())
				}
				want := c.target.Unix()
				// 6 reads 50ms apart: allow 3s
				if d := l.r - want; d < -3 || d > 3 {
					t.Errorf("clock_gettime = %d (%s), want ~%d (%s): off by %d s (%.1f years)",
						l.r, time.Unix(l.r, 0).UTC().Format("2006-01-02"), want, c.target.UTC().Format("2006-01-02"),
						d, float64(d)/31556952)
				}
				if eff := s.EffectiveTime(); eff.Sub(c.target).Abs() > 5*time.Second && c.target.Year() > 1700 && c.target.Year() < 2300 {
					t.Errorf("Session.EffectiveTime = %v, want ~%v", eff, c.target)
				}
			})
		}
	}
}

// ---------------------------------------------------------------------------
// E9: SetTime that cannot reach one process: where does that leave everything?
// ---------------------------------------------------------------------------
func TestExplorePartialFailure(t *testing.T) {
	prog := buildC(t, "clockreader", clockreaderC)
	needTool(t, "sh", "sleep")
	s := NewSession(time.Now().Add(time.Hour), WithModeFilter(func(p string) Mode {
		if strings.HasSuffix(p, "clockreader") {
			return ModePreload
		}
		return ModeVDSO
	}))
	t.Cleanup(func() { s.Close() }) //nolint:errcheck

	// A ptrace-faked process that execs, so it loses its hooks.
	bad := exec.Command("sh", "-c", "exec sleep 30")
	if err := s.Start(bad); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bad.Process.Kill(); bad.Wait() }) //nolint:errcheck
	waitFor(5*time.Second, func() bool { return strings.HasSuffix(readBinaryPath(bad.Process.Pid), "sleep") })

	cmd := exec.Command(prog, "50", "1000")
	stdout, _ := cmd.StdoutPipe()
	var lr lineReader
	go lr.run(stdout)
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck

	t2 := time.Now().Add(5 * 24 * time.Hour)
	err := s.SetTime(t2)
	time.Sleep(300 * time.Millisecond)
	l, _ := lr.latest()
	eff := s.EffectiveTime()
	t.Logf("SetTime error: %v", err)
	t.Logf("preload process: %+d s from the requested time; Session.EffectiveTime: %+d s from it",
		l.r-t2.Unix(), eff.Unix()-t2.Unix())
	if err != nil {
		if d := eff.Unix() - t2.Unix(); d < -3 || d > 3 {
			// the preload process moved but the session did not: they now disagree
			if pd := l.r - t2.Unix(); pd >= -3 && pd <= 3 {
				t.Errorf("after a failed SetTime the preload process is at the new time but Session.EffectiveTime is %.1f days away: the session and its processes disagree", float64(d)/86400)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// E10: no permission to ptrace (a container without CAP_SYS_PTRACE, say). The
// ptrace modes must fail with a clear error and leave nothing running; the
// preload mode must keep working.
// ---------------------------------------------------------------------------
func TestExploreNoPtrace(t *testing.T) {
	needTool(t, "sleep", "date")
	s := NewSession(time.Now().Add(time.Hour))
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	cmd := exec.Command("sleep", "30")
	began := time.Now()
	err := s.Start(cmd)
	t.Logf("vdso Start: %v (took %v)", err, time.Since(began).Round(time.Millisecond))
	if err == nil {
		cmd.Process.Kill() //nolint:errcheck
		cmd.Wait()         //nolint:errcheck
		t.Skip("ptrace is permitted here; nothing to test")
	}
	if cmd.Process != nil {
		if syscall.Kill(cmd.Process.Pid, 0) == nil && processState(cmd.Process.Pid) != 'Z' {
			t.Errorf("a failed Start left its child (pid %d) running", cmd.Process.Pid)
			cmd.Process.Kill() //nolint:errcheck
		}
		cmd.Wait() //nolint:errcheck
	}
	if s.Len() != 0 {
		t.Errorf("a failed Start left %d handle(s)", s.Len())
	}
	t.Logf("error text: %q", err)
	if !strings.Contains(err.Error(), "ptrace") && !strings.Contains(err.Error(), "permitted") && !strings.Contains(err.Error(), "permission") {
		t.Errorf("the error does not say what is wrong or how to fix it: %v", err)
	}

	// Attach to a running process
	vic := exec.Command("sleep", "30")
	vic.Start()                                       //nolint:errcheck
	defer func() { vic.Process.Kill(); vic.Wait() }() //nolint:errcheck
	t.Logf("Attach: %v", s.Attach(vic.Process.Pid))

	// preload still works
	p := NewSession(time.Now().Add(48*time.Hour), WithMode(ModePreload))
	defer p.Close() //nolint:errcheck
	d := exec.Command("date", "-u", "+%s")
	var out bytes.Buffer
	d.Stdout = &out
	if err := p.Start(d); err != nil {
		t.Fatalf("preload Start without ptrace: %v", err)
	}
	p.WaitPID(d.Process.Pid) //nolint:errcheck
	if v, _ := strconv.ParseInt(strings.TrimSpace(out.String()), 10, 64); v < time.Now().Add(47*time.Hour).Unix() {
		t.Errorf("preload did not shift the clock without ptrace: %q", out.String())
	}
}

// ---------------------------------------------------------------------------
// E27: repeated Advance must not drift.
// ---------------------------------------------------------------------------
func TestExploreAdvanceDrift(t *testing.T) {
	s := NewSession(time.Now().Add(time.Hour))
	want := s.EffectiveTime()
	const n = 3000
	for i := 0; i < n; i++ {
		if err := s.Advance(0); err != nil {
			t.Fatal(err)
		}
	}
	got := s.EffectiveTime()
	t.Logf("after %d Advance(0): drift %v", n, got.Sub(want)-time.Since(want.Add(-time.Hour).Add(time.Hour)).Round(0)*0)
	// Advance(0) must leave the clock where it was, give or take the time that passed.
	elapsed := time.Since(time.Now())
	_ = elapsed
	if d := got.Sub(want); d < -50*time.Millisecond || d > 2*time.Second {
		t.Errorf("drift %v after %d calls of Advance(0)", d, n)
	}
}

func binaryWrite(b *bytes.Buffer, v any) { _ = binary.Write(b, binary.LittleEndian, v) }

// ---------------------------------------------------------------------------
// E8: what do idle tracked processes cost?
// ---------------------------------------------------------------------------
func cpuSeconds() float64 {
	b, _ := os.ReadFile("/proc/self/stat")
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+2:])
	ut, _ := strconv.ParseFloat(f[11], 64)
	st, _ := strconv.ParseFloat(f[12], 64)
	return (ut + st) / 100
}
