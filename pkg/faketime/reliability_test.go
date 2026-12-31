//go:build linux && (amd64 || arm64)

package faketime

// Reliability tests. They exercise the package the way a test framework would: real
// programs reading the clock through libc, many processes at once, the clock being
// moved while processes start, shell workloads under tracking, leaks, zombies. Most
// came out of exploratory testing and each guards a defect that was found there.
// The C programs need gcc and are skipped without it.
//
//	go test -race -run 'TestReliability' -v .

import (
	"bufio"
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/procmem"
	"github.com/bkaznowski/epochd/internal/trampoline"
)

// buildC compiles a small C program with the system compiler and returns its path.
func buildC(t *testing.T, name, src string, flags ...string) string {
	t.Helper()
	cc, err := exec.LookPath("gcc")
	if err != nil {
		t.Skip("gcc not available")
	}
	dir := t.TempDir()
	c := filepath.Join(dir, name+".c")
	if err := os.WriteFile(c, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, name)
	args := append([]string{"-O1", "-o", out, c}, flags...)
	if b, err := exec.Command(cc, args...).CombinedOutput(); err != nil {
		t.Skipf("cannot build %s: %v\n%s", name, err, b)
	}
	return out
}

// clockreader prints, every interval ms, the wall clock as seen through each of the
// three libc entry points: "R sec nsec G sec T sec".
const clockreaderC = `
#define _GNU_SOURCE
#include <stdio.h>
#include <stdlib.h>
#include <time.h>
#include <unistd.h>
#include <sys/time.h>
int main(int argc, char **argv) {
    int interval = argc > 1 ? atoi(argv[1]) : 100;
    int count = argc > 2 ? atoi(argv[2]) : 1000000;
    setvbuf(stdout, NULL, _IOLBF, 0);
    for (int i = 0; i < count; i++) {
        struct timespec ts; struct timeval tv;
        clock_gettime(CLOCK_REALTIME, &ts);
        gettimeofday(&tv, NULL);
        time_t t = time(NULL);
        printf("R %ld %ld G %ld T %ld\n", (long)ts.tv_sec, ts.tv_nsec, (long)tv.tv_sec, (long)t);
        usleep(interval * 1000);
    }
    return 0;
}
`

type clockLine struct{ r, rn, g, tm int64 }

func parseClockLine(s string) (clockLine, bool) {
	f := strings.Fields(s)
	if len(f) != 7 || f[0] != "R" {
		return clockLine{}, false
	}
	var l clockLine
	var err error
	if l.r, err = strconv.ParseInt(f[1], 10, 64); err != nil {
		return l, false
	}
	l.rn, _ = strconv.ParseInt(f[2], 10, 64)
	l.g, _ = strconv.ParseInt(f[4], 10, 64)
	l.tm, _ = strconv.ParseInt(f[6], 10, 64)
	return l, true
}

// lineReader gives access to the latest line a process printed.
type lineReader struct {
	mu   sync.Mutex
	last string
	n    int
	// watch, if set, is tried on every line read after it was set; matched records that
	// one satisfied it. Unlike latest it cannot miss a line that was overwritten before
	// the caller looked.
	watch   func(clockLine) bool
	matched bool
}

func (l *lineReader) run(r interface{ Read([]byte) (int, error) }) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		l.mu.Lock()
		l.last, l.n = sc.Text(), l.n+1
		if l.watch != nil && !l.matched {
			if c, ok := parseClockLine(l.last); ok && l.watch(c) {
				l.matched = true
			}
		}
		l.mu.Unlock()
	}
}

// expect starts watching for a line that satisfies pred; lines read before it was called
// do not count. sawExpected reports whether one has been seen since.
func (l *lineReader) expect(pred func(clockLine) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.watch, l.matched = pred, false
}

func (l *lineReader) sawExpected() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.matched
}

func (l *lineReader) latest() (clockLine, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return parseClockLine(l.last)
}

func fdCount() int { e, _ := os.ReadDir("/proc/self/fd"); return len(e) }
func threadCount() int {
	e, _ := os.ReadDir("/proc/self/task")
	return len(e)
}

// ---------------------------------------------------------------------------
// E2: leaks. Start and wait for many processes in each mode, then look at the
// fds, OS threads and goroutines this process has left.
// ---------------------------------------------------------------------------
func TestReliabilityLeaks(t *testing.T) {
	needTool(t, "true", "date")
	exe, _ := os.Executable()
	type mk func() *exec.Cmd
	date := func() *exec.Cmd { return exec.Command("date", "-u", "+%s") }
	gohelper := func() *exec.Cmd {
		c := exec.Command(exe, "-test.run=TestFaketimeHelper$", "-test.v")
		c.Env = append(os.Environ(), helperEnv+"=1")
		return c
	}
	cases := []struct {
		name string
		opts []SessionOption
		mk   mk
		kill bool
	}{
		{"preload", []SessionOption{WithMode(ModePreload)}, date, false},
		{"vdso untracked", nil, date, false},
		{"vdso tracked", []SessionOption{WithTracking()}, date, false},
		{"vdso go helper (killed)", nil, gohelper, true},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			runtime.GC()
			fd0, th0, g0 := fdCount(), threadCount(), runtime.NumGoroutine()
			s := NewSession(time.Now().Add(time.Hour), c.opts...)
			const n = 60
			for i := 0; i < n; i++ {
				cmd := c.mk()
				if err := s.Start(cmd); err != nil {
					t.Fatalf("Start %d: %v", i, err)
				}
				if c.kill {
					cmd.Process.Kill() //nolint:errcheck
				}
				if _, err := s.WaitPID(cmd.Process.Pid); err != nil && !c.kill {
					t.Fatalf("WaitPID %d: %v", i, err)
				}
			}
			s.Prune()
			if err := s.Close(); err != nil {
				t.Logf("Close: %v", err)
			}
			// A tracked process keeps one pidfd inside its os.Process until a finalizer
			// closes it (nothing calls cmd.Wait for it), so collect twice: the first GC
			// queues the finalizers, the second lets them finish.
			time.Sleep(300 * time.Millisecond)
			runtime.GC()
			time.Sleep(300 * time.Millisecond)
			runtime.GC()
			time.Sleep(200 * time.Millisecond)
			fd1, th1, g1 := fdCount(), threadCount(), runtime.NumGoroutine()
			t.Logf("after %d processes: fds %d -> %d, threads %d -> %d, goroutines %d -> %d", n, fd0, fd1, th0, th1, g0, g1)
			if fd1 > fd0+3 {
				t.Errorf("leaked %d file descriptors", fd1-fd0)
			}
			if g1 > g0+3 {
				t.Errorf("leaked %d goroutines", g1-g0)
			}
			if th1 > th0+8 {
				t.Errorf("thread count grew by %d", th1-th0)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// E3: job control. A tracked process that stops itself (as a shell does) and is
// continued by someone else must go on.
// ---------------------------------------------------------------------------
func TestReliabilityTrackedStopCont(t *testing.T) {
	needTool(t, "sh")
	s := NewSession(time.Now().Add(time.Hour), WithTracking())
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	outPath := filepath.Join(t.TempDir(), "out")
	f, _ := os.Create(outPath)
	defer f.Close()
	cmd := exec.Command("sh", "-c", "kill -STOP $$; echo resumed")
	cmd.Stdout = f
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	syscall.Kill(cmd.Process.Pid, syscall.SIGCONT) //nolint:errcheck
	done := make(chan struct{})
	go func() { s.WaitPID(cmd.Process.Pid); close(done) }() //nolint:errcheck
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", cmd.Process.Pid))
		t.Fatalf("the stopped process never resumed after SIGCONT (stat: %.40s)", b)
	}
	if b, _ := os.ReadFile(outPath); !strings.Contains(string(b), "resumed") {
		t.Errorf("output %q does not show the process continued", b)
	}
}

// ---------------------------------------------------------------------------
// E5: a process started while SetTime runs must end up on the session's clock.
// ---------------------------------------------------------------------------
func TestReliabilityStartRacesSetTime(t *testing.T) {
	prog := buildC(t, "clockreader", clockreaderC)
	for _, mode := range []Mode{ModePreload, ModeVDSO} {
		mode := mode
		t.Run(mode.String(), func(t *testing.T) {
			s := NewSession(time.Now().Add(time.Hour), WithMode(mode))
			t.Cleanup(func() { s.Close() }) //nolint:errcheck

			var stop atomic.Bool
			var wg sync.WaitGroup
			var final atomic.Int64
			wg.Add(1)
			go func() { // keeps moving the clock between a few distinct values
				defer wg.Done()
				for i := 0; !stop.Load(); i++ {
					d := time.Duration(2+i%5) * 24 * time.Hour
					s.SetTime(time.Now().Add(d)) //nolint:errcheck
					final.Store(int64(d / time.Hour))
					time.Sleep(time.Millisecond)
				}
			}()

			type proc struct {
				cmd *exec.Cmd
				lr  *lineReader
			}
			var procs []proc
			for i := 0; i < 24; i++ {
				cmd := exec.Command(prog, "50", "1000")
				stdout, _ := cmd.StdoutPipe()
				lr := &lineReader{}
				go lr.run(stdout)
				if err := s.Start(cmd); err != nil {
					t.Fatalf("Start %d: %v", i, err)
				}
				procs = append(procs, proc{cmd, lr})
			}
			stop.Store(true)
			wg.Wait()
			// No final SetTime: that would repair any process that missed an update, which is
			// the thing being looked for. Compare against what the session itself says.
			settle := s.EffectiveTime()
			time.Sleep(800 * time.Millisecond)
			settle = settle.Add(800 * time.Millisecond)

			stale := 0
			for i, p := range procs {
				l, ok := p.lr.latest()
				if !ok {
					t.Errorf("process %d printed nothing", i)
					continue
				}
				if d := l.r - settle.Unix(); d < -3 || d > 3 {
					stale++
					t.Errorf("process %d is %+d s (%.1f days) from the session's clock", i, d, float64(d)/86400)
				}
			}
			t.Logf("%d of %d processes ended on a stale clock", stale, len(procs))
			for _, p := range procs {
				p.cmd.Process.Kill() //nolint:errcheck
				p.cmd.Wait()         //nolint:errcheck
			}
		})
	}
}

// ---------------------------------------------------------------------------
// E6: torn reads. A reader in the target must only ever see one of the two clocks
// the writer alternates between, never a mix of the two.
// ---------------------------------------------------------------------------
const tornreaderC = `
#define _GNU_SOURCE
#include <stdio.h>
#include <stdlib.h>
#include <time.h>
int main(int argc, char **argv) {
    long as = atol(argv[1]), an = atol(argv[2]), bs = atol(argv[3]), bn = atol(argv[4]);
    int ms = atoi(argv[5]);
    struct timespec t0, ts; clock_gettime(CLOCK_MONOTONIC, &t0);
    long samples = 0, bad = 0, first_s = 0, first_n = 0;
    for (;;) {
        clock_gettime(CLOCK_REALTIME, &ts);
        samples++;
        int isA = ts.tv_sec == as && ts.tv_nsec == an, isB = ts.tv_sec == bs && ts.tv_nsec == bn;
        if (!isA && !isB) { if (!bad) { first_s = ts.tv_sec; first_n = ts.tv_nsec; } bad++; }
        if ((samples & 0xfff) == 0) {
            struct timespec now; clock_gettime(CLOCK_MONOTONIC, &now);
            if ((now.tv_sec - t0.tv_sec) * 1000 + (now.tv_nsec - t0.tv_nsec) / 1000000 >= ms) break;
        }
    }
    printf("samples=%ld bad=%ld first=%ld.%09ld\n", samples, bad, first_s, first_n);
    return 0;
}
`

func TestReliabilityTornReads(t *testing.T) {
	prog := buildC(t, "tornreader", tornreaderC)
	a := time.Unix(1_800_000_000, 111_111_111)
	b := time.Unix(1_900_000_000, 222_222_222)
	for _, mode := range []Mode{ModePreload, ModeVDSO} {
		mode := mode
		t.Run(mode.String(), func(t *testing.T) {
			s := NewSession(a, WithMode(mode))
			t.Cleanup(func() { s.Close() }) //nolint:errcheck
			if err := s.Freeze(a); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(prog, fmt.Sprint(a.Unix()), fmt.Sprint(a.Nanosecond()), fmt.Sprint(b.Unix()), fmt.Sprint(b.Nanosecond()), "1500")
			var out bytes.Buffer
			cmd.Stdout = &out
			if err := s.Start(cmd); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { cmd.Wait(); close(done) }() //nolint:errcheck
			writes := 0
		loop:
			for {
				select {
				case <-done:
					break loop
				default:
				}
				if writes%2 == 0 {
					s.Freeze(b) //nolint:errcheck
				} else {
					s.Freeze(a) //nolint:errcheck
				}
				writes++
			}
			t.Logf("%d clock updates; reader says: %s", writes, strings.TrimSpace(out.String()))
			if !strings.Contains(out.String(), "bad=0 ") {
				t.Errorf("torn reads observed: %s", strings.TrimSpace(out.String()))
			}
		})
	}
}

// ---------------------------------------------------------------------------
// E12: the two mechanisms must agree, through every kind of change.
// ---------------------------------------------------------------------------
func TestReliabilityModesAgree(t *testing.T) {
	prog := buildC(t, "clockreader", clockreaderC)
	s := NewSession(time.Now().Add(time.Hour), WithModeFilter(func(p string) Mode { return ModePreload }))
	t.Cleanup(func() { s.Close() }) //nolint:errcheck

	start := func(mode Mode) *lineReader {
		cmd := exec.Command(prog, "20", "100000")
		stdout, _ := cmd.StdoutPipe()
		lr := &lineReader{}
		go lr.run(stdout)
		if err := s.StartMode(cmd, mode); err != nil {
			t.Fatalf("StartMode %v: %v", mode, err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
		return lr
	}
	pre, vdso := start(ModePreload), start(ModeVDSO)

	check := func(step string, wantFrozen bool) {
		time.Sleep(250 * time.Millisecond)
		a, ok1 := pre.latest()
		b, ok2 := vdso.latest()
		if !ok1 || !ok2 {
			t.Fatalf("%s: no output (%v %v)", step, ok1, ok2)
		}
		// advancing: both read within a fraction of a second of each other
		if d := a.r - b.r; d < -1 || d > 1 {
			t.Errorf("%s: preload and vdso differ by %d s (preload %d, vdso %d)", step, d, a.r, b.r)
		}
		for name, l := range map[string]clockLine{"preload": a, "vdso": b} {
			if l.g-l.r < -1 || l.g-l.r > 1 || l.tm-l.r < -1 || l.tm-l.r > 1 {
				t.Errorf("%s/%s: clock_gettime=%d gettimeofday=%d time=%d disagree", step, name, l.r, l.g, l.tm)
			}
		}
		if wantFrozen {
			a2, _ := pre.latest()
			time.Sleep(300 * time.Millisecond)
			a3, _ := pre.latest()
			if a2.r != a3.r || a2.rn != a3.rn {
				// compare after a fresh line
				if a3.r != a2.r || a3.rn != a2.rn {
					t.Errorf("%s: preload clock moved while frozen", step)
				}
			}
		}
	}

	steps := []struct {
		name   string
		do     func() error
		frozen bool
	}{
		{"SetTime +2d", func() error { return s.SetTime(time.Now().Add(48 * time.Hour)) }, false},
		{"Freeze +9d", func() error { return s.Freeze(time.Now().Add(9 * 24 * time.Hour)) }, true},
		{"Advance +1h (frozen)", func() error { return s.Advance(time.Hour) }, true},
		{"SetTime -3d", func() error { return s.SetTime(time.Now().Add(-72 * time.Hour)) }, false},
		{"Advance -2d", func() error { return s.Advance(-48 * time.Hour) }, false},
		{"Freeze across 2038", func() error { return s.Freeze(time.Date(2038, 1, 19, 3, 14, 7, 999_999_999, time.UTC)) }, true},
		{"SetTime year 2106", func() error { return s.SetTime(time.Date(2106, 2, 7, 6, 28, 16, 0, time.UTC)) }, false},
		{"Reset", func() error { return s.Reset() }, false},
	}
	for _, st := range steps {
		if err := st.do(); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		check(st.name, st.frozen)
	}
}

// ---------------------------------------------------------------------------
// E14-E18: odd targets and bad starts must fail cleanly and leave nothing behind.
// ---------------------------------------------------------------------------
func TestReliabilityBadStarts(t *testing.T) {
	needTool(t, "sh", "sleep")
	dir := t.TempDir()
	noexec := filepath.Join(dir, "noexec")
	os.WriteFile(noexec, []byte("#!/bin/sh\ntrue\n"), 0o644) //nolint:errcheck
	noshebang := filepath.Join(dir, "noshebang")
	os.WriteFile(noshebang, []byte("echo hi\n"), 0o755) //nolint:errcheck
	badinterp := filepath.Join(dir, "badinterp")
	os.WriteFile(badinterp, []byte("#!/nonexistent/interp\n"), 0o755) //nolint:errcheck

	cases := []struct {
		name string
		mk   func() *exec.Cmd
	}{
		{"missing binary", func() *exec.Cmd { return exec.Command(filepath.Join(dir, "nope")) }},
		{"not executable", func() *exec.Cmd { return exec.Command(noexec) }},
		{"script without shebang", func() *exec.Cmd { return exec.Command(noshebang) }},
		{"bad interpreter", func() *exec.Cmd { return exec.Command(badinterp) }},
		{"bad working directory", func() *exec.Cmd { c := exec.Command("sleep", "1"); c.Dir = "/nonexistent"; return c }},
		{"already started", func() *exec.Cmd { c := exec.Command("sleep", "1"); c.Start(); return c }},
	}
	for _, mode := range []Mode{ModeVDSO, ModePreload} {
		for _, c := range cases {
			mode, c := mode, c
			t.Run(mode.String()+"/"+c.name, func(t *testing.T) {
				fd0, th0 := fdCount(), threadCount()
				s := NewSession(time.Now().Add(time.Hour), WithMode(mode))
				cmd := c.mk()
				err := s.Start(cmd)
				t.Logf("Start: %v", err)
				if err == nil && c.name != "script without shebang" {
					t.Errorf("expected an error")
				}
				if cmd.Process != nil {
					cmd.Process.Kill() //nolint:errcheck
					cmd.Wait()         //nolint:errcheck
				}
				if s.Len() != 0 && err != nil {
					t.Errorf("a failed Start left %d handle(s) in the session", s.Len())
				}
				s.Close() //nolint:errcheck
				time.Sleep(200 * time.Millisecond)
				if fd1 := fdCount(); fd1 > fd0+1 {
					t.Errorf("leaked %d fds", fd1-fd0)
				}
				if th1 := threadCount(); th1 > th0+3 {
					t.Logf("threads %d -> %d", th0, th1)
				}
			})
		}
	}
	t.Run("attach to impossible pids", func(t *testing.T) {
		s := NewSession(time.Now().Add(time.Hour))
		for _, pid := range []int{0, -1, 99999999} {
			err := s.Attach(pid)
			t.Logf("Attach(%d): %v", pid, err)
			if err == nil {
				t.Errorf("Attach(%d) succeeded", pid)
			}
		}
		// a zombie
		cmd := exec.Command("true")
		cmd.Start() //nolint:errcheck
		time.Sleep(200 * time.Millisecond)
		err := s.Attach(cmd.Process.Pid)
		t.Logf("Attach(zombie): %v", err)
		if err == nil {
			t.Errorf("Attach to a zombie succeeded")
		}
		cmd.Wait() //nolint:errcheck
		// a stopped process
		st := exec.Command("sleep", "30")
		st.Start()                                    //nolint:errcheck
		syscall.Kill(st.Process.Pid, syscall.SIGSTOP) //nolint:errcheck
		time.Sleep(200 * time.Millisecond)
		done := make(chan error, 1)
		go func() { done <- s.Attach(st.Process.Pid) }()
		select {
		case err := <-done:
			t.Logf("Attach(stopped process): %v", err)
		case <-time.After(15 * time.Second):
			t.Errorf("Attach to a stopped process hung")
		}
		syscall.Kill(st.Process.Pid, syscall.SIGKILL) //nolint:errcheck
		st.Wait()                                     //nolint:errcheck
	})
}

// ---------------------------------------------------------------------------
// E15: attaching to a process with many threads that are all reading the clock.
// ---------------------------------------------------------------------------
const threaderC = `
#define _GNU_SOURCE
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <time.h>
#include <unistd.h>
static volatile long maxbackwards = 0, reads = 0;
static void *spin(void *arg) {
    struct timespec prev = {0, 0}, ts;
    for (;;) {
        clock_gettime(CLOCK_REALTIME, &ts);
        __sync_fetch_and_add(&reads, 1);
        prev = ts;
    }
    return NULL;
}
int main(int argc, char **argv) {
    int n = atoi(argv[1]);
    pthread_t th[512];
    for (int i = 0; i < n; i++) pthread_create(&th[i], NULL, spin, NULL);
    setvbuf(stdout, NULL, _IOLBF, 0);
    for (;;) {
        struct timespec ts; clock_gettime(CLOCK_REALTIME, &ts);
        printf("R %ld %ld G %ld T %ld\n", (long)ts.tv_sec, ts.tv_nsec, (long)ts.tv_sec, (long)ts.tv_sec);
        usleep(50000);
    }
}
`

func TestReliabilityAttachManyThreads(t *testing.T) {
	prog := buildC(t, "threader", threaderC, "-lpthread")
	for _, n := range []int{8, 64, 200} {
		n := n
		t.Run(fmt.Sprintf("%d threads", n), func(t *testing.T) {
			cmd := exec.Command(prog, fmt.Sprint(n))
			stdout, _ := cmd.StdoutPipe()
			var lr lineReader
			go lr.run(stdout)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
			if !waitFor(5*time.Second, func() bool { _, ok := lr.latest(); return ok }) {
				t.Fatal("no output")
			}
			target := time.Now().Add(48 * time.Hour)
			s := NewSession(target)
			t.Cleanup(func() { s.Close() }) //nolint:errcheck
			began := time.Now()
			if err := s.Attach(cmd.Process.Pid); err != nil {
				t.Fatalf("Attach: %v", err)
			}
			t.Logf("Attach took %v", time.Since(began).Round(time.Millisecond))
			// hammer the clock from our side while the threads read it
			for i := 0; i < 200; i++ {
				s.SetTime(time.Now().Add(time.Duration(2+i%3) * 24 * time.Hour)) //nolint:errcheck
			}
			// The last value is one no hammer step used, so a line near it can only have been
			// printed after that SetTime took effect. Checking the newest line read is not
			// enough: the threads spin, so on a small machine the printing thread is starved
			// and lines printed earlier are still waiting in the pipe, and that read the
			// last hammer step (3 days ahead) as a failure.
			final := time.Now().Add(10 * 24 * time.Hour)
			lr.expect(func(l clockLine) bool { d := l.r - final.Unix(); return d >= -3 && d <= 3 })
			if err := s.SetTime(final); err != nil {
				t.Fatalf("SetTime: %v", err)
			}
			if !waitFor(90*time.Second, lr.sawExpected) {
				l, _ := lr.latest()
				t.Fatalf("no line showed the final time (10 days ahead); the newest is %+d s from the first target", l.r-target.Unix())
			}
			if processState(cmd.Process.Pid) == 'Z' || syscall.Kill(cmd.Process.Pid, 0) != nil {
				t.Fatalf("the target died")
			}
		})
	}
}

func processState(pid int) byte {
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	i := bytes.LastIndexByte(b, ')')
	if i < 0 || i+2 >= len(b) {
		return 0
	}
	return b[i+2]
}

// ---------------------------------------------------------------------------
// E14: many starts at once.
// ---------------------------------------------------------------------------
func TestReliabilityConcurrentStarts(t *testing.T) {
	prog := buildC(t, "clockreader", clockreaderC)
	for _, mode := range []Mode{ModeVDSO, ModePreload} {
		mode := mode
		t.Run(mode.String(), func(t *testing.T) {
			target := time.Now().Add(36 * time.Hour)
			s := NewSession(target, WithMode(mode))
			t.Cleanup(func() { s.Close() }) //nolint:errcheck
			const n = 60
			var wg sync.WaitGroup
			var bad atomic.Int64
			var firstErr atomic.Value
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					cmd := exec.Command(prog, "10", "3")
					var out bytes.Buffer
					cmd.Stdout = &out
					if err := s.Start(cmd); err != nil {
						firstErr.CompareAndSwap(nil, err)
						bad.Add(1)
						return
					}
					cmd.Wait() //nolint:errcheck
					lines := strings.Split(strings.TrimSpace(out.String()), "\n")
					l, ok := parseClockLine(lines[len(lines)-1])
					if !ok || l.r-target.Unix() < -3 || l.r-target.Unix() > 3 {
						bad.Add(1)
					}
				}()
			}
			wg.Wait()
			if bad.Load() != 0 {
				t.Errorf("%d of %d concurrent starts failed or ran on the wrong clock (first error: %v)", bad.Load(), n, firstErr.Load())
			}
		})
	}
}

// ---------------------------------------------------------------------------
// E19: the tracker under shell workloads.
// ---------------------------------------------------------------------------
func runTrackedScript(t *testing.T, script string, timeout time.Duration) (out string, elapsed time.Duration, target time.Time) {
	t.Helper()
	target = time.Now().Add(72 * time.Hour)
	s := NewSession(target, WithTracking())
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	outPath := filepath.Join(t.TempDir(), "out")
	f, _ := os.Create(outPath)
	defer f.Close()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Stdout = f
	began := time.Now()
	if err := s.Start(cmd); err != nil {
		t.Fatalf("Start: %v", err)
	}
	done := make(chan struct{})
	go func() { s.WaitPID(cmd.Process.Pid); close(done) }() //nolint:errcheck
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("the script did not finish in %v", timeout)
	}
	elapsed = time.Since(began)
	b, _ := os.ReadFile(outPath)
	return string(b), elapsed, target
}

func countFaked(out string, target time.Time) (faked, total int) {
	for _, f := range strings.Fields(out) {
		if v, err := strconv.ParseInt(f, 10, 64); err == nil {
			total++
			if d := v - target.Unix(); d >= -5 && d <= 5 {
				faked++
			}
		}
	}
	return
}

func TestReliabilityTrackerWorkloads(t *testing.T) {
	needTool(t, "sh", "date")
	t.Run("fork storm", func(t *testing.T) {
		out, el, target := runTrackedScript(t, `for i in $(seq 1 120); do /bin/date -u +%s & done; wait`, 60*time.Second)
		f, n := countFaked(out, target)
		t.Logf("%d of %d children on the fake clock, finished in %v", f, n, el.Round(time.Millisecond))
		if n != 120 || f != n {
			t.Errorf("only %d of %d (of 120 expected) were faked", f, n)
		}
	})
	t.Run("same storm without tracking, for the time", func(t *testing.T) {
		s := NewSession(time.Now().Add(time.Hour))
		defer s.Close() //nolint:errcheck
		cmd := exec.Command("/bin/sh", "-c", `for i in $(seq 1 120); do /bin/date -u +%s & done; wait`)
		began := time.Now()
		if err := s.Start(cmd); err != nil {
			t.Fatal(err)
		}
		s.WaitPID(cmd.Process.Pid) //nolint:errcheck
		t.Logf("untracked: %v", time.Since(began).Round(time.Millisecond))
	})
	t.Run("sequential forks", func(t *testing.T) {
		out, el, target := runTrackedScript(t, `for i in $(seq 1 60); do /bin/date -u +%s; done`, 60*time.Second)
		f, n := countFaked(out, target)
		t.Logf("%d of %d on the fake clock, 60 sequential fork+exec in %v (%.1f ms each)", f, n, el.Round(time.Millisecond), float64(el.Milliseconds())/60)
		if f != n || n != 60 {
			t.Errorf("only %d of %d faked", f, n)
		}
	})
	t.Run("nested shells and exec chains", func(t *testing.T) {
		out, _, target := runTrackedScript(t, `/bin/date -u +%s; sh -c '/bin/date -u +%s; sh -c "/bin/date -u +%s; exec /bin/date -u +%s"'; (/bin/date -u +%s)`, 20*time.Second)
		f, n := countFaked(out, target)
		t.Logf("%d of %d faked (%q)", f, n, strings.Fields(out))
		if f != n || n != 5 {
			t.Errorf("only %d of %d (of 5 expected) faked", f, n)
		}
	})
	t.Run("SIGTERM reaches a tracked process", func(t *testing.T) {
		s := NewSession(time.Now().Add(time.Hour), WithTracking())
		defer s.Close() //nolint:errcheck
		cmd := exec.Command("sleep", "60")
		if err := s.Start(cmd); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
		syscall.Kill(cmd.Process.Pid, syscall.SIGTERM) //nolint:errcheck
		done := make(chan syscall.WaitStatus, 1)
		go func() { ws, _ := s.WaitPID(cmd.Process.Pid); done <- syscall.WaitStatus(ws) }()
		select {
		case ws := <-done:
			if !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
				t.Errorf("status %v, want killed by SIGTERM", ws)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("SIGTERM never took effect")
		}
	})
}

// A daemonising shell: check the grandchild's output after the parent has gone.
func TestReliabilityTrackerDaemonizeOutput(t *testing.T) {
	needTool(t, "sh", "date")
	target := time.Now().Add(72 * time.Hour)
	s := NewSession(target, WithTracking())
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	late := filepath.Join(t.TempDir(), "late")
	cmd := exec.Command("/bin/sh", "-c", `(sleep 0.5; /bin/date -u +%s > "$1") >/dev/null 2>&1 </dev/null & echo started`, "sh", late)
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	s.WaitPID(cmd.Process.Pid) //nolint:errcheck
	if !waitFor(8*time.Second, func() bool { b, _ := os.ReadFile(late); return len(bytes.TrimSpace(b)) > 0 }) {
		t.Fatal("the late grandchild never wrote its output")
	}
	b, _ := os.ReadFile(late)
	v, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if d := v - target.Unix(); d < -5 || d > 5 {
		t.Errorf("a grandchild that execs after its parent exited printed %+d s from the fake time: it was not re-injected", d)
	}
}

// ---------------------------------------------------------------------------
// E20: zombies. Nothing should be left defunct under this process.
// ---------------------------------------------------------------------------
func defunctChildren() []string {
	var z []string
	tasks, _ := os.ReadDir("/proc/self/task")
	for _, tk := range tasks {
		b, _ := os.ReadFile("/proc/self/task/" + tk.Name() + "/children")
		for _, p := range strings.Fields(string(b)) {
			if pid, _ := strconv.Atoi(p); pid > 0 && processState(pid) == 'Z' {
				z = append(z, p)
			}
		}
	}
	return z
}

func TestReliabilityZombies(t *testing.T) {
	needTool(t, "date", "sh")
	for _, c := range []struct {
		name string
		opts []SessionOption
	}{{"untracked", nil}, {"tracked", []SessionOption{WithTracking()}}, {"preload", []SessionOption{WithMode(ModePreload)}}} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			// Only what this session leaves behind counts: other tests in the binary may
			// have left a zombie of their own.
			known := map[string]bool{}
			for _, z := range defunctChildren() {
				known[z] = true
			}
			s := NewSession(time.Now().Add(time.Hour), c.opts...)
			for i := 0; i < 20; i++ {
				cmd := exec.Command("/bin/sh", "-c", "/bin/date >/dev/null; /bin/date >/dev/null")
				if err := s.Start(cmd); err != nil {
					t.Fatal(err)
				}
				s.WaitPID(cmd.Process.Pid) //nolint:errcheck
			}
			s.Prune()
			s.Close() //nolint:errcheck
			time.Sleep(300 * time.Millisecond)
			var fresh []string
			for _, z := range defunctChildren() {
				if !known[z] {
					fresh = append(fresh, z)
				}
			}
			if len(fresh) > 0 {
				t.Errorf("%d defunct children left behind: %v", len(fresh), fresh)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// E21: real programs. A certificate that expires tomorrow must be expired in two days.
// ---------------------------------------------------------------------------
func TestReliabilityRealPrograms(t *testing.T) {
	needTool(t, "openssl")
	dir := t.TempDir()
	cert := filepath.Join(dir, "c.pem")
	key := filepath.Join(dir, "k.pem")
	if b, err := exec.Command("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", key, "-out", cert, "-days", "1", "-subj", "/CN=test").CombinedOutput(); err != nil {
		t.Skipf("cannot make a certificate: %v\n%s", err, b)
	}
	run := func(mode Mode, offset time.Duration) int {
		s := NewSession(time.Now().Add(offset), WithMode(mode))
		defer s.Close() //nolint:errcheck
		cmd := exec.Command("openssl", "x509", "-in", cert, "-noout", "-checkend", "0")
		if err := s.Start(cmd); err != nil {
			t.Fatalf("Start: %v", err)
		}
		ws, err := s.WaitPID(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		return int(syscall.WaitStatus(ws).ExitStatus())
	}
	for _, mode := range []Mode{ModePreload, ModeVDSO} {
		if got := run(mode, 0); got != 0 {
			t.Errorf("%v: a fresh certificate reported as expired (exit %d)", mode, got)
		}
		if got := run(mode, 48*time.Hour); got != 1 {
			t.Errorf("%v: +2 days: the one-day certificate is not reported expired (exit %d)", mode, got)
		}
		if got := run(mode, -48*time.Hour); got != 0 {
			t.Logf("%v: -2 days: exit %d (not yet valid is still reported by -checkend as valid)", mode, got)
		}
	}
}

// ---------------------------------------------------------------------------
// E7: everything at once on one Session, for the race detector.
// ---------------------------------------------------------------------------
func TestReliabilityAPIFuzz(t *testing.T) {
	needTool(t, "date", "sleep")
	s := NewSession(time.Now().Add(time.Hour),
		WithTracking(),
		WithModeFilter(func(path string) Mode {
			if strings.HasSuffix(path, "date") {
				return ModePreload
			}
			return ModeVDSO
		}))

	var wg sync.WaitGroup
	var stop atomic.Bool
	var starts, errs atomic.Int64
	op := func(name string, fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				fn(i)
			}
		}()
		_ = name
	}
	op("start-preload", func(i int) {
		cmd := exec.Command("date", "-u", "+%s")
		if err := s.Start(cmd); err == nil {
			starts.Add(1)
			s.WaitPID(cmd.Process.Pid) //nolint:errcheck
		} else {
			errs.Add(1)
		}
	})
	op("start-vdso", func(i int) {
		cmd := exec.Command("sleep", "0.05")
		if err := s.Start(cmd); err == nil {
			starts.Add(1)
			s.WaitPID(cmd.Process.Pid) //nolint:errcheck
		} else {
			errs.Add(1)
		}
	})
	op("settime", func(i int) { s.SetTime(time.Now().Add(time.Duration(i%7) * time.Hour)) }) //nolint:errcheck
	op("freeze", func(i int) {
		s.Freeze(time.Now().Add(time.Duration(i%5) * time.Hour))
		time.Sleep(2 * time.Millisecond)
	}) //nolint:errcheck
	op("advance", func(i int) { s.Advance(time.Minute); time.Sleep(time.Millisecond) }) //nolint:errcheck
	op("reads", func(i int) { s.Len(); s.PIDs(); s.IsFrozen(); s.EffectiveTime(); runtime.Gosched() })
	op("prune", func(i int) { s.Prune(); time.Sleep(5 * time.Millisecond) })
	op("attach", func(i int) {
		cmd := exec.Command("sleep", "0.2")
		if err := cmd.Start(); err != nil {
			return
		}
		s.Attach(cmd.Process.Pid) //nolint:errcheck
		cmd.Wait()                //nolint:errcheck
	})

	time.Sleep(4 * time.Second)
	stop.Store(true)
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		t.Fatalf("deadlock: operations did not finish\n%s", buf[:n])
	}
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		t.Logf("Close: %v", err)
	case <-time.After(30 * time.Second):
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		t.Fatalf("Close hung\n%s", buf[:n])
	}
	t.Logf("%d starts, %d start errors", starts.Load(), errs.Load())
}

// A tracked fork+exec involves three ptrace stops (the fork event, the child's first
// stop and the exec). When the tracker found them by polling every 5 ms that cost
// about 18 ms per fork+exec, against 0.1 ms untracked; it now sleeps until the
// kernel's SIGCHLD says a tracee stopped.
func TestReliabilityTrackedForkExecIsFast(t *testing.T) {
	needTool(t, "sh", "date")
	const n = 60
	// Something else on the machine can slow down one try. A tracker that polls slows down all.
	best := time.Hour
	for try := 0; try < 3 && best > 8*time.Millisecond; try++ {
		out, el, target := runTrackedScript(t, `for i in $(seq 1 60); do /bin/date -u +%s; done`, 60*time.Second)
		f, got := countFaked(out, target)
		if got != n || f != n {
			t.Fatalf("%d of %d faked (of %d)", f, got, n)
		}
		per := el / n
		t.Logf("%d sequential tracked fork+exec in %v: %v each", n, el.Round(time.Millisecond), per.Round(10*time.Microsecond))
		best = min(best, per)
	}
	if best > 8*time.Millisecond {
		t.Errorf("a tracked fork+exec took %v on average: the tracker is polling instead of waiting for the kernel's notification", best)
	}
}

// An idle tracked process must cost next to nothing. Polling every 5 ms cost about
// 1.15% of a CPU each (40 of them used half a core while doing nothing).
func TestReliabilityIdleTrackedProcessesCostLittle(t *testing.T) {
	needTool(t, "sleep")
	s := NewSession(time.Now().Add(time.Hour), WithTracking())
	const n = 20
	var cmds []*exec.Cmd
	for i := 0; i < n; i++ {
		cmd := exec.Command("sleep", "60")
		if err := s.Start(cmd); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	t.Cleanup(func() {
		for _, c := range cmds {
			c.Process.Kill() //nolint:errcheck
		}
		s.Close() //nolint:errcheck
	})
	time.Sleep(500 * time.Millisecond)
	c0, sleeps0, w0 := cpuSeconds(), timesAsleep(t), time.Now()
	time.Sleep(3 * time.Second)
	elapsed := time.Since(w0).Seconds()
	pct := 100 * (cpuSeconds() - c0) / elapsed
	sleeps := float64(timesAsleep(t)-sleeps0) / elapsed / n
	t.Logf("%d idle tracked processes: %.2f%% of one CPU, and each made a thread go to sleep %.0f times a second", n, pct, sleeps)
	if sleeps > 200 { // about 70 when waiting, and 440 when polling every 5 ms
		t.Errorf("each idle tracked process made a thread go to sleep %.0f times a second; they should be waiting, not polling", sleeps)
	}
	if pct > 10 { // about 3%, and up to twice that with -race
		t.Errorf("%d idle tracked processes use %.1f%% of a CPU; they should cost next to nothing", n, pct)
	}
}

// timesAsleep is how often a thread of this process has gone to sleep so far. How often a
// tracker looks for something to do shows here, whatever the speed of the machine.
func timesAsleep(t *testing.T) int64 {
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		t.Fatal(err)
	}
	return int64(u.Nvcsw)
}

// cpuSeconds is this process's user plus system CPU time so far.
func cpuSeconds() float64 {
	b, _ := os.ReadFile("/proc/self/stat")
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+2:])
	ut, _ := strconv.ParseFloat(f[11], 64)
	st, _ := strconv.ParseFloat(f[12], 64)
	return (ut + st) / 100
}

// Trackers come and go while others are running: the SIGCHLD hub is shared and must
// survive subscribe, cancel and dispatch from many goroutines at once (this is for
// the race detector as much as for the assertions).
func TestReliabilitySigchldHubUnderChurn(t *testing.T) {
	var wg sync.WaitGroup
	var woke atomic.Int64
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				wake, cancel, ok := hub.subscribe()
				if !ok {
					t.Error("SIGCHLD reported as ignored")
					return
				}
				select {
				case <-wake:
					woke.Add(1)
				default:
				}
				cancel()
			}
		}()
	}
	// children coming and going produce real SIGCHLDs while that happens
	for i := 0; i < 40; i++ {
		exec.Command("true").Run() //nolint:errcheck
	}
	wg.Wait()

	// and the hub still delivers afterwards
	wake, cancel, _ := hub.subscribe()
	defer cancel()
	exec.Command("true").Run() //nolint:errcheck
	select {
	case <-wake:
	case <-time.After(5 * time.Second):
		t.Fatal("no wake-up after a child exited: the hub stopped delivering after the churn")
	}
	hub.mu.Lock()
	n := len(hub.subs)
	hub.mu.Unlock()
	if n != 1 {
		t.Errorf("%d subscriptions left, want only this test's", n)
	}
}

// Closing a session while its tracked processes are busy forking must return, and must
// leave those processes running (not stopped, not traced).
func TestReliabilityCloseWithBusyTrackedProcesses(t *testing.T) {
	needTool(t, "sh", "date")
	s := NewSession(time.Now().Add(time.Hour), WithTracking())
	var cmds []*exec.Cmd
	for i := 0; i < 6; i++ {
		cmd := exec.Command("sh", "-c", "while true; do /bin/date >/dev/null; done")
		if err := s.Start(cmd); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	t.Cleanup(func() {
		for _, c := range cmds {
			c.Process.Kill() //nolint:errcheck
		}
	})
	time.Sleep(500 * time.Millisecond)

	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("Close: %v", err)
		}
	case <-time.After(20 * time.Second):
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		t.Fatalf("Close hung with busy tracked processes\n%s", buf[:n])
	}

	// untraced and running: still alive, not in a ptrace stop ('t') or a job-control stop ('T')
	time.Sleep(300 * time.Millisecond)
	for i, c := range cmds {
		st := processState(c.Process.Pid)
		if st == 't' || st == 'T' || st == 'Z' || st == 0 {
			t.Errorf("process %d is in state %q after Close, want it running\n%s", i, st, kernelView(c.Process.Pid))
		}
		b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", c.Process.Pid))
		if tr := regexpTracerPid(string(b)); tr != "0" {
			t.Errorf("process %d is still traced by %s after Close\n%s", i, tr, kernelView(c.Process.Pid))
		}
	}
}

func regexpTracerPid(status string) string {
	for _, l := range strings.Split(status, "\n") {
		if v, ok := strings.CutPrefix(l, "TracerPid:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return "?"
}

// Moving the clock of a few hundred processes must be quick and must reach all of them.
func TestReliabilitySetTimeAtScale(t *testing.T) {
	needTool(t, "sleep")
	for _, mode := range []Mode{ModeVDSO, ModePreload} {
		mode := mode
		t.Run(mode.String(), func(t *testing.T) {
			s := NewSession(time.Now().Add(time.Hour), WithMode(mode))
			t.Cleanup(func() { s.Close() }) //nolint:errcheck
			const n = 150
			var cmds []*exec.Cmd
			for i := 0; i < n; i++ {
				cmd := exec.Command("sleep", "600")
				if err := s.Start(cmd); err != nil {
					t.Fatalf("Start %d: %v", i, err)
				}
				cmds = append(cmds, cmd)
			}
			t.Cleanup(func() {
				for _, c := range cmds {
					c.Process.Kill() //nolint:errcheck
					c.Wait()         //nolint:errcheck
				}
			})
			target := time.Now().Add(9 * 24 * time.Hour)
			began := time.Now()
			if err := s.SetTime(target); err != nil {
				t.Fatalf("SetTime over %d processes: %v", n, err)
			}
			took := time.Since(began)
			t.Logf("SetTime over %d %v processes took %v", n, mode, took.Round(time.Millisecond))
			if took > 5*time.Second {
				t.Errorf("SetTime over %d processes took %v", n, took)
			}
			s.mu.Lock()
			handles := append([]*Handle(nil), s.handles...)
			s.mu.Unlock()
			if len(handles) != n {
				t.Fatalf("%d handles, want %d", len(handles), n)
			}
			for i, h := range handles {
				read := func() (time.Time, bool) { return clockIn(h.PID()) }
				if mode == ModePreload {
					read = func() (time.Time, bool) { return preloadClockIn(h) }
				}
				// A program may not have loaded the library yet.
				var now time.Time
				eventually(t, fmt.Sprintf("process %d has a clock", i), func() (ok bool) { now, ok = read(); return ok })
				if now.Sub(target).Abs() > time.Hour {
					t.Errorf("the clock of process %d is at %v, want %v", i, now, target)
				}
			}
		})
	}
}

// preloadClockIn reads the clock of a process in preload mode from the state that the
// library in it has mapped.
func preloadClockIn(h *Handle) (now time.Time, ok bool) {
	var file string
	for _, kv := range h.pre.Env([]string{}) {
		if v, found := strings.CutPrefix(kv, "EPOCHD_STATE_FILE="); found {
			file = v
		}
	}
	maps, _ := os.ReadFile(fmt.Sprintf("/proc/%d/maps", h.PID()))
	for _, line := range strings.Split(string(maps), "\n") {
		if !strings.HasSuffix(line, " "+file) {
			continue
		}
		start, _, _ := strings.Cut(line, "-")
		addr, err := strconv.ParseUint(start, 16, 64)
		if err != nil {
			return time.Time{}, false
		}
		b := make([]byte, trampoline.StateSize)
		if _, err := procmem.ReadMem(h.PID(), uintptr(addr), b); err != nil {
			return time.Time{}, false
		}
		sec, nsec, _, _, err := trampoline.DecodeState(b)
		return shift{sec, nsec}.at(time.Now()).UTC(), err == nil
	}
	return time.Time{}, false
}

// kernelView is what the kernel says about pid and its children, for a failure message.
func kernelView(pid int) string {
	var b strings.Builder
	st, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	for _, l := range strings.Split(string(st), "\n") {
		for _, k := range []string{"State:", "TracerPid:", "SigPnd:", "ShdPnd:", "SigBlk:", "SigIgn:", "Threads:"} {
			if strings.HasPrefix(l, k) {
				b.WriteString("    " + l + "\n")
			}
		}
	}
	tasks, _ := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	for _, tk := range tasks {
		ch, _ := os.ReadFile(fmt.Sprintf("/proc/%d/task/%s/children", pid, tk.Name()))
		if len(strings.TrimSpace(string(ch))) > 0 {
			fmt.Fprintf(&b, "    children of task %s: %s\n", tk.Name(), strings.TrimSpace(string(ch)))
		}
	}
	return b.String()
}

// The session used to keep every command it ever started, and a command keeps the
// process descriptor Go opened for it: a long-lived session starting short tracked
// processes pinned one descriptor per process until Close, and WaitPID scanned the
// whole list. A finished process must be let go.
func TestReliabilitySessionLetsGoOfFinishedCommands(t *testing.T) {
	needTool(t, "true")
	for _, tc := range []struct {
		name string
		opts []SessionOption
	}{
		{"tracked", []SessionOption{WithTracking()}},
		{"vdso", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSession(time.Now().Add(time.Hour), tc.opts...)
			t.Cleanup(func() { s.Close() }) //nolint:errcheck
			const n = 400
			base := fdCount()
			for i := 0; i < n; i++ {
				cmd := exec.Command("true")
				if err := s.Start(cmd); err != nil {
					t.Fatalf("Start %d: %v", i, err)
				}
				if _, err := s.WaitPID(cmd.Process.Pid); err != nil {
					t.Fatalf("WaitPID %d: %v", i, err)
				}
				s.Prune()
			}
			if !waitFor(5*time.Second, func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return len(s.cmds) == 0
			}) {
				t.Errorf("the session still holds %d finished commands", len(s.cmds))
			}
			// What is left is for the garbage collector, as documented; nothing in the
			// session may still point at the commands.
			var after int
			for i := 0; i < 5; i++ {
				runtime.GC()
				time.Sleep(50 * time.Millisecond)
			}
			after = fdCount()
			if after > base+40 {
				t.Errorf("%d descriptors open after %d finished commands (%d before): the session still holds them", after, n, base)
			}
		})
	}
}

// Prune closes the tracker of a process that has exited, so the session can learn of both
// at once. It must let go of the command then too.
func TestSessionForgetsACommandWhoseTrackerIsClosed(t *testing.T) {
	cmd := &exec.Cmd{Process: &os.Process{Pid: 4242}}
	for i := 0; i < 100; i++ { // select picks at random
		ct := &ChildTracker{parentExitCh: make(chan struct{}), done: make(chan struct{})}
		close(ct.parentExitCh)
		close(ct.done)
		s := &Session{cmds: map[int]*exec.Cmd{4242: cmd}}
		s.forgetCmdWhenGone(ct, 4242, cmd)
		if len(s.cmds) != 0 {
			t.Fatal("the session still holds a command that has exited")
		}
	}

	// Closed while the process runs: it stays, so that it can still be stopped.
	ct := &ChildTracker{parentExitCh: make(chan struct{}), done: make(chan struct{})}
	close(ct.done)
	s := &Session{cmds: map[int]*exec.Cmd{4242: cmd}}
	s.forgetCmdWhenGone(ct, 4242, cmd)
	if len(s.cmds) != 1 {
		t.Fatal("the session let go of a command that is still running")
	}
}

// A pid can be reused. The result cached for the earlier process must not be handed to
// a later one that has the same pid.
func TestSessionWaitPIDDoesNotReturnAReusedPidsOldResult(t *testing.T) {
	s := NewSession(time.Now(), WithTracking())
	s.mu.Lock()
	s.cmdWaiters = map[int]*cmdWaiter{4242: {}}
	s.addCmdLocked(&exec.Cmd{Process: &os.Process{Pid: 4242}})
	_, stale := s.cmdWaiters[4242]
	s.mu.Unlock()
	if stale {
		t.Error("a new command with a pid that already had a cached wait result inherited the result")
	}
}

// A death signal fires when the thread that created the child exits. Whatever thread
// forked a child with SysProcAttr.Pdeathsig must therefore outlive the session's use
// of it, in every mode and through Close: closing a session detaches from its
// processes, it must not kill them.
func TestReliabilityPdeathsigAcrossModesAndClose(t *testing.T) {
	needTool(t, "sleep")
	for i := 0; i < 50; i++ { // Go never ends the main thread; do not let the tracer use it
		tr := procmem.NewTracer()
		tid, _ := tr.TID()
		tr.Close()
		if tid != os.Getpid() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, tc := range []struct {
		name string
		opts []SessionOption
	}{
		{"vdso", nil},
		{"vdso-tracked", []SessionOption{WithTracking()}},
		{"preload", []SessionOption{WithMode(ModePreload)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSession(time.Now().Add(time.Hour), tc.opts...)
			threads := threadCount()
			cmd := exec.Command("sleep", "30")
			cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
			if err := s.Start(cmd); err != nil {
				t.Fatalf("Start: %v", err)
			}
			pid := cmd.Process.Pid
			t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL); cmd.Wait() }) //nolint:errcheck
			time.Sleep(500 * time.Millisecond)
			alive := func(when string) {
				t.Helper()
				if st := processState(pid); st == 0 || st == 'Z' {
					t.Fatalf("the child is dead (state %q) %s", st, when)
				}
			}
			alive("after Start")
			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			time.Sleep(500 * time.Millisecond)
			alive("after Session.Close")
			t.Logf("OS threads: %d before, %d after Close, with the child still running", threads, threadCount())
		})
	}
}

// WithLogger is how a user finds out what a session did and why: the mode each process
// got and the rule that chose it, the clock changes and how many processes they reached,
// and the ptrace layer's own trace. A session without it must stay silent.
func TestWithLoggerRecordsWhatTheSessionDoes(t *testing.T) {
	var buf bytes.Buffer
	l := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	t.Cleanup(func() { procmem.SetLogger(nil) })

	s := NewSession(time.Now().Add(time.Hour), WithLogger(l), WithTracking())
	cmd := exec.Command("sleep", "30")
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); s.WaitPID(cmd.Process.Pid) }) //nolint:errcheck
	if err := s.SetTime(time.Now().Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	got := buf.String()
	for _, want := range []string{
		"component=faketime",
		"msg=starting", "mode=vdso", `why="session default"`,
		"msg=started", "pid=" + strconv.Itoa(cmd.Process.Pid),
		"msg=SetTime", "processes=1",
		"component=procmem", // the ptrace trace follows the same logger
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the log is missing %q:\n%s", want, got)
		}
	}
}

func TestWithLoggerSaysWhyAutoModePickedAMode(t *testing.T) {
	var buf bytes.Buffer
	l := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	t.Cleanup(func() { procmem.SetLogger(nil) })

	s := NewSession(time.Now().Add(time.Hour), WithLogger(l), WithAutoMode())
	t.Cleanup(func() { s.Close() }) //nolint:errcheck
	cmd := exec.Command("sleep", "30")
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	if !strings.Contains(buf.String(), "auto:") {
		t.Errorf("the log should say that auto mode chose, and why:\n%s", buf.String())
	}
}

func TestWithLoggerLogsAFailureAtWarn(t *testing.T) {
	var buf bytes.Buffer
	l := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	t.Cleanup(func() { procmem.SetLogger(nil) })

	s := NewSession(time.Now(), WithLogger(l))
	if err := s.Start(exec.Command("/nonexistent/program")); err == nil {
		t.Fatal("starting a program that does not exist should fail")
	}
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "start failed") {
		t.Errorf("a failed start should be logged at warn:\n%s", buf.String())
	}
}

func TestASessionWithoutALoggerIsSilent(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	s := NewSession(time.Now())
	cmd := exec.Command("sleep", "30")
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	if err := s.SetTime(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Errorf("a session without WithLogger wrote to the default logger:\n%s", buf.String())
	}
}
