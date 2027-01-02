//go:build linux

package main

import (
	"bufio"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// threadsProgram starts programs from threads other than its main one, as any Go
// program may. Its first argument says what to do, its second names the output file.
const threadsProgram = `package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	out := os.Args[2]
	switch os.Args[1] {
	case "children": // start a program from each of 40 threads
		var wg sync.WaitGroup
		years := make([]string, 40)
		for i := range years {
			wg.Add(1)
			go func() {
				defer wg.Done()
				runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
				b, err := exec.Command("date", "-u", "+%Y").CombinedOutput()
				years[i] = strings.TrimSpace(string(b))
				if err != nil {
					years[i] = err.Error()
				}
			}()
		}
		wg.Wait()
		os.WriteFile(out, []byte(strings.Join(years, "\n")), 0o600)
	case "exec": // replace the whole program from a thread that is not the main one
		runtime.LockOSThread()
		go func() {
			runtime.LockOSThread()
			syscall.Exec("/bin/sh", []string{"sh", "-c", "date -u +%Y > " + out}, os.Environ())
		}()
		select {}
	case "daemon": // leave a program with several threads running
		c := exec.Command(os.Args[0], "tick", out)
		if err := c.Start(); err != nil {
			panic(err)
		}
		time.Sleep(300 * time.Millisecond)
	case "busy": // write from several threads, until it is killed
		os.WriteFile(out+".pid", fmt.Appendf(nil, "%d", os.Getpid()), 0o600)
		f, err := os.OpenFile(out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			panic(err)
		}
		for range 6 {
			go func() {
				runtime.LockOSThread()
				for {
					f.Write([]byte("x"))
					time.Sleep(time.Millisecond)
				}
			}()
		}
		time.Sleep(time.Hour)
	case "tick":
		for range 4 {
			go func() {
				runtime.LockOSThread()
				select {}
			}()
		}
		for i := range 40 {
			os.WriteFile(out+".new", fmt.Appendf(nil, "%d %d %d", os.Getpid(), i, time.Now().UTC().Year()), 0o600)
			os.Rename(out+".new", out)
			time.Sleep(100 * time.Millisecond)
		}
	}
}
`

func buildThreadsProgram(t *testing.T) (program, out string) {
	t.Helper()
	requireTool(t, "go")
	requireTool(t, "date")
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(threadsProgram), 0o600); err != nil {
		t.Fatal(err)
	}
	program = filepath.Join(dir, "threads")
	if b, err := exec.Command("go", "build", "-o", program, src).CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, b)
	}
	return program, filepath.Join(dir, "out")
}

func runTracked(t *testing.T, args ...string) {
	t.Helper()
	stderr := captureStderr(t)
	if err := cmdRun(append([]string{"--track", "--time=2030-06-01T00:00:00Z", "--"}, args...)); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
}

// Only a traced thread reports a fork. When only the main thread was traced, most of
// the programs a Go program started read real time.
func TestRunTrackReachesChildrenOfEveryThread(t *testing.T) {
	program, out := buildThreadsProgram(t)
	runTracked(t, program, "children", out)
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	years := strings.Split(string(b), "\n")
	for i, y := range years {
		if y != "2030" {
			t.Errorf("child %d of %d printed %q, want 2030", i, len(years), y)
		}
	}
}

// exec from another thread ends every other thread, and the caller takes over the pid.
func TestRunTrackFollowsExecFromAnotherThread(t *testing.T) {
	program, out := buildThreadsProgram(t)
	for range 10 {
		runTracked(t, program, "exec", out)
		if b, err := os.ReadFile(out); err != nil || strings.TrimSpace(string(b)) != "2030" {
			t.Fatalf("after exec, date printed %q, %v; want 2030", b, err)
		}
		os.Remove(out) //nolint:errcheck
	}
}

// A program that outlives the command is let go: every thread of it must run on, and
// none may be left stopped.
func TestRunTrackLeavesSurvivorsRunning(t *testing.T) {
	program, out := buildThreadsProgram(t)
	runTracked(t, program, "daemon", out)

	read := func() (pid, tick int, year string) {
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		f := strings.Fields(string(b))
		pid, _ = strconv.Atoi(f[0])
		tick, _ = strconv.Atoi(f[1])
		return pid, tick, f[2]
	}
	pid, first, _ := read()
	t.Cleanup(func() {
		if p, err := os.FindProcess(pid); err == nil {
			p.Kill() //nolint:errcheck
		}
	})
	time.Sleep(time.Second)
	_, later, year := read()
	if later <= first || year != "2030" {
		t.Errorf("the program left running went from tick %d to %d in a second and reads year %s; want progress, and 2030", first, later, year)
	}
	tasks, err := filepath.Glob("/proc/" + strconv.Itoa(pid) + "/task/*/status")
	if err != nil || len(tasks) < 5 {
		t.Fatalf("found %d threads, %v; want at least 5", len(tasks), err)
	}
	for _, task := range tasks {
		b, _ := os.ReadFile(task) // a thread may have ended
		for _, l := range strings.Split(string(b), "\n") {
			if state, ok := strings.CutPrefix(l, "State:"); ok && strings.ContainsAny(strings.TrimSpace(state)[:1], "Tt") {
				t.Errorf("%s is left stopped: %s", task, l)
			}
			if tracer, ok := strings.CutPrefix(l, "TracerPid:"); ok && strings.TrimSpace(tracer) != "0" {
				t.Errorf("%s is still traced", task)
			}
		}
	}
}

// A command can exit straight after starting a program, before that program has made the
// first stop every new tracee makes. Letting go must not leave it stopped.
func TestRunTrackDoesNotFreezeNewbornPrograms(t *testing.T) {
	requireTool(t, "sh")
	requireTool(t, "sleep")
	dir := t.TempDir()
	captureStderr(t)
	const runs, each = 60, 4
	for i := range runs {
		out := filepath.Join(dir, strconv.Itoa(i))
		// Each child says it ran by making a file; one left stopped never does.
		script := `for c in 1 2 3 4; do (: > "$0.$c") & done; exit 0`
		if err := cmdRun([]string{"--track", "--time=2030-06-01T00:00:00Z", "--", "sh", "-c", script, out}); err != nil {
			t.Fatal(err)
		}
	}
	var ran []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ran, _ = filepath.Glob(filepath.Join(dir, "*")); len(ran) == runs*each {
			return
		}
	}
	t.Errorf("%d of %d programs ran; the rest were left stopped", len(ran), runs*each)
}

// execClock notes how far its clock is ahead of the real one, execs itself, and notes it
// again. A raw system call reads the real clock, as only the vDSO is faked.
const execClock = `package main

import (
	"fmt"
	"math"
	"os"
	"syscall"
	"time"
	"unsafe"
)

func realNow() int64 {
	var ts syscall.Timespec
	syscall.RawSyscall(syscall.SYS_CLOCK_GETTIME, 0, uintptr(unsafe.Pointer(&ts)), 0)
	return ts.Nano()
}

func main() {
	ahead, best := int64(0), int64(math.MaxInt64)
	for range 1000 { // keep the reading that was interrupted least
		before := realNow()
		fake := time.Now().UnixNano()
		after := realNow()
		if after-before < best {
			ahead, best = fake-before, after-before
		}
	}
	f, err := os.OpenFile(os.Args[1], os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		panic(err)
	}
	fmt.Fprintln(f, ahead)
	f.Close()
	if len(os.Args) == 2 {
		panic(syscall.Exec(os.Args[0], append(os.Args, "again"), nil))
	}
}
`

// A program that the command execs must read the same clock as the command. It was behind
// by the time the command took to start, so that time went backwards.
func TestRunTrackKeepsTheClockAcrossExec(t *testing.T) {
	requireTool(t, "go")
	dir := t.TempDir()
	src, program := filepath.Join(dir, "main.go"), filepath.Join(dir, "execclock")
	if err := os.WriteFile(src, []byte(execClock), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := exec.Command("go", "build", "-o", program, src).CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, b)
	}
	// The clocks can always be a little apart, if epochd loses the CPU at the wrong
	// moment. Starting the command takes over half a millisecond every time.
	const enough = 300 * time.Microsecond
	var behind []time.Duration
	for i := range 20 {
		out := filepath.Join(dir, strconv.Itoa(i))
		runTracked(t, program, out)
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		f := strings.Fields(string(b))
		if len(f) != 2 {
			t.Fatalf("the program noted %q, want two numbers", b)
		}
		first, _ := strconv.ParseInt(f[0], 10, 64)
		second, _ := strconv.ParseInt(f[1], 10, 64)
		behind = append(behind, time.Duration(first-second))
		if behind[i].Abs() < enough {
			return
		}
	}
	t.Errorf("after exec, the clock was behind by %v; want about nothing at least once", behind)
}

// SIGTRAP is also what ptrace reports events with, but one the command gets is its own.
func TestRunTrackPassesOnSIGTRAP(t *testing.T) {
	requireTool(t, "sh")
	captureStderr(t)
	code := captureExit(t)
	if err := run([]string{"run", "--track", "--time=2030-01-01T00:00:00Z", "--", "sh", "-c", "kill -TRAP $$; exit 3"}); err != nil {
		t.Fatal(err)
	}
	if want := 128 + int(syscall.SIGTRAP); *code != want {
		t.Errorf("exit status %d, want %d: the command should have been killed", *code, want)
	}
}

// SIGSTOP has to pause a followed program until SIGCONT, and not just for a moment.
func TestRunTrackLeavesAPausedProgramPaused(t *testing.T) {
	program, out := buildThreadsProgram(t)
	stderr := captureStderr(t)
	done := make(chan error, 1)
	go func() { done <- cmdRun([]string{"--track", "--time=2030-06-01T00:00:00Z", "--", program, "tick", out}) }()
	tick := func() (pid, n int) {
		b, _ := os.ReadFile(out) // it may not be there yet
		if f := strings.Fields(string(b)); len(f) == 3 {
			pid, _ = strconv.Atoi(f[0])
			n, _ = strconv.Atoi(f[1])
		}
		return pid, n
	}
	pid, n := tick()
	for deadline := time.Now().Add(20 * time.Second); n < 2; pid, n = tick() {
		if time.Now().After(deadline) {
			t.Fatalf("the program did not start\n%s", stderr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for range 2 {
		syscall.Kill(pid, syscall.SIGSTOP) //nolint:errcheck // the ticks show whether it works
		time.Sleep(200 * time.Millisecond) // for the tick that is under way
		_, before := tick()
		time.Sleep(500 * time.Millisecond)
		if _, after := tick(); after != before {
			t.Errorf("a paused program went from tick %d to %d", before, after)
		}
		syscall.Kill(pid, syscall.SIGCONT) //nolint:errcheck
		time.Sleep(300 * time.Millisecond)
		if _, after := tick(); after == before {
			t.Errorf("the program did not go on after SIGCONT")
		}
	}
	if err := <-done; err != nil {
		t.Errorf("run: %v", err)
	}
}

// When many signals come close together, some are reported late. The program must still end
// up as the last one left it.
func TestRunTrackPausesAfterManySignals(t *testing.T) {
	program, out := buildThreadsProgram(t)
	run := exec.Command(buildEpochd(t), "run", "--track", "--time=2030-06-01T00:00:00Z", "--", program, "busy", out)
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		run.Process.Kill() //nolint:errcheck // it has ended already, unless the program did not start
		run.Wait()         //nolint:errcheck
	})
	size := func() int64 {
		info, err := os.Stat(out)
		if err != nil {
			return 0
		}
		return info.Size()
	}
	grows := func(when string) {
		t.Helper()
		from := size()
		for deadline := time.Now().Add(20 * time.Second); size() == from; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the program does not run", when)
			}
		}
	}
	grows("at first")
	b, err := os.ReadFile(out + ".pid")
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(b))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) }) //nolint:errcheck
	signal := func(sig syscall.Signal) {
		t.Helper()
		if err := syscall.Kill(pid, sig); err != nil {
			t.Fatal(err)
		}
	}
	pause := func() { time.Sleep(time.Duration(rand.Intn(400)) * time.Microsecond) }
	for round := range 40 {
		for range 1 + rand.Intn(12) {
			signal(syscall.SIGSTOP)
			pause()
			signal(syscall.SIGCONT)
			pause()
		}
		signal(syscall.SIGSTOP)
		for deadline := time.Now().Add(5 * time.Second); ; {
			before := size()
			time.Sleep(50 * time.Millisecond)
			if size() == before {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("round %d: the program does not stay paused", round)
			}
		}
		signal(syscall.SIGCONT)
		grows(fmt.Sprintf("round %d, after the last SIGCONT", round))
	}
}

// A program that is killed while its clock is put back after exec has ended like any other.
// run said that it had lost track of it, and ended with status 1.
func TestRunTrackSeesAProgramKilledDuringExec(t *testing.T) {
	bin := buildEpochd(t)
	script := filepath.Join(t.TempDir(), "again.sh")
	if err := os.WriteFile(script, []byte("echo $$\nexec sh \"$0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for round := range 30 {
		cmd := exec.Command(bin, "run", "--quiet", "--track", "--time=2030-06-01T00:00:00Z", "--", "sh", script)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // to kill epochd and the program at once
		var stderr strings.Builder
		cmd.Stderr = &stderr
		output, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		// The program goes on for ever, and so would this if it or epochd were stuck.
		var late atomic.Bool
		limit := time.AfterFunc(20*time.Second, func() {
			late.Store(true)
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) //nolint:errcheck
		})
		lines, pid := bufio.NewScanner(output), 0
		for range 2 { // the second is from after an exec
			if lines.Scan() {
				pid, _ = strconv.Atoi(lines.Text())
			}
		}
		if pid > 0 {
			time.Sleep(time.Duration(rand.Intn(3000)) * time.Microsecond)
			syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck // the status shows whether it worked
		}
		for lines.Scan() {
		}
		cmd.Wait() //nolint:errcheck // see below
		limit.Stop()
		said := stderr.String()
		said = said[max(0, len(said)-2000):]
		if late.Load() {
			t.Fatalf("round %d: not over after 20 seconds (pid of the program: %d):\n%s", round, pid, said)
		}
		if code := cmd.ProcessState.ExitCode(); pid == 0 || code != 128+int(syscall.SIGKILL) || said != "" {
			t.Fatalf("round %d: pid %d, status %d, want 137 and nothing said:\n%s", round, pid, code, said)
		}
	}
}

// While a program is paused, the others must not have to wait for the next look at it.
func TestRunTrackIsNotSlowedByAPausedProgram(t *testing.T) {
	const forty = "i=0; while [ $i -lt 40 ]; do /bin/true; i=$((i+1)); done; "
	best := func(script string) time.Duration {
		var least time.Duration
		for i := range 3 {
			start := time.Now()
			runTracked(t, "sh", "-c", script)
			if d := time.Since(start); i == 0 || d < least {
				least = d
			}
		}
		return least
	}
	plain := best("sleep 60 & " + forty + "kill -KILL $!")
	paused := best("sleep 60 & kill -STOP $!; " + forty + "kill -KILL $!")
	t.Logf("40 programs: %v, and %v with another one paused", plain, paused)
	if paused > 5*plain {
		t.Errorf("starting 40 programs took %v while another was paused, and %v otherwise", paused, plain)
	}
}
