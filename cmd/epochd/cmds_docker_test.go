//go:build linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
	"golang.org/x/sys/unix"
)

// fakeDocker serves the given answers, by request path, as a Docker daemon would.
func fakeDocker(t *testing.T, answers map[string]string) *dockerAPI {
	t.Helper()
	dir, err := os.MkdirTemp("", "dk") // short: a socket path is limited to 108 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) }) //nolint:errcheck
	socket := filepath.Join(dir, "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := answers[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	}), ReadHeaderTimeout: time.Second}
	go srv.Serve(l)                   //nolint:errcheck
	t.Cleanup(func() { srv.Close() }) //nolint:errcheck
	t.Setenv("DOCKER_HOST", "unix://"+socket)
	api, err := newDockerAPI()
	if err != nil {
		t.Fatal(err)
	}
	return api
}

func TestDockerFind(t *testing.T) {
	const (
		listOne = `[{"Id":"aaa","Labels":{"com.docker.compose.project":"shop"}},{"Id":"bbb","Labels":{"com.docker.compose.project":"shop"}}]`
		listTwo = `[{"Id":"aaa","Labels":{"com.docker.compose.project":"shop"}},{"Id":"bbb","Labels":{"com.docker.compose.project":"blog"}}]`
		a       = `{"Id":"aaa","Name":"/shop-web-1","State":{"Pid":11}}`
		b       = `{"Id":"bbb","Name":"/shop-web-2","State":{"Pid":12}}`
	)
	for name, tc := range map[string]struct {
		answers map[string]string
		want    string // names found, or part of the error after "!"
	}{
		"by name":              {map[string]string{"/containers/web/json": a}, "shop-web-1"},
		"stopped":              {map[string]string{"/containers/web/json": `{"Id":"aaa","State":{"Pid":0}}`}, "!not running"},
		"a compose service":    {map[string]string{"/containers/json": listOne, "/containers/aaa/json": a, "/containers/bbb/json": b}, "shop-web-1 shop-web-2"},
		"in several projects":  {map[string]string{"/containers/json": listTwo, "/containers/aaa/json": a}, "!both have a service"},
		"nothing by that name": {map[string]string{"/containers/json": `[]`}, "!no running container"},
	} {
		t.Run(name, func(t *testing.T) {
			found, err := fakeDocker(t, tc.answers).find(context.Background(), "web")
			if want, isErr := strings.CutPrefix(tc.want, "!"); isErr {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("err = %v, want %q", err, want)
				}
				return
			}
			var names []string
			for _, c := range found {
				names = append(names, c.Name)
			}
			if got := strings.Join(names, " "); err != nil || got != tc.want {
				t.Errorf("found %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestDockerArguments(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://example.invalid:2375")
	for _, args := range [][]string{
		{}, {"stop"}, {"set"}, {"set", "web"}, {"set", "web", "--time=soon"}, {"set", "web", "db", "--time=2030-01-01T00:00:00Z"},
		{"reset"}, {"reset", "web"}, // a remote daemon
	} {
		if err := run(append([]string{"docker"}, args...)); err == nil {
			t.Errorf("docker %v: want an error", args)
		}
	}
}

// A process started later must be given the same clock, not the time set began at.
func TestClockFrom(t *testing.T) {
	target := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	frozen, advancing := clockFrom(target, true), clockFrom(target, false)
	time.Sleep(20 * time.Millisecond)
	if got := frozen(); !got.Equal(target) {
		t.Errorf("frozen clock reads %v", got)
	}
	if got := advancing().Sub(target); got < 20*time.Millisecond || got > 5*time.Second {
		t.Errorf("advancing clock moved %v", got)
	}
}

// testContainer starts a container that prints the time every second, and returns its name
// and a function that runs docker. It needs root and Docker; CI sets EPOCHD_REQUIRE_DOCKER
// so that the tests using it cannot be skipped there unnoticed.
func testContainer(t *testing.T) (name string, docker func(args ...string) string) {
	t.Helper()
	if os.Getenv("EPOCHD_REQUIRE_DOCKER") == "" {
		if os.Geteuid() != 0 {
			t.Skip("needs root")
		}
		if err := exec.Command("docker", "info").Run(); err != nil {
			t.Skip("needs Docker")
		}
	}
	docker = func(args ...string) string {
		t.Helper()
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// clockprinter prints the time every second. An image from scratch needs no pull.
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "clockprinter"), "../../test/targets/clockprinter")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\nCOPY clockprinter /clockprinter\nENTRYPOINT [\"/clockprinter\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	name = fmt.Sprintf("epochd-%s-%d", strings.ToLower(t.Name()), os.Getpid())
	docker("build", "-q", "-t", name, dir)
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", name).Run() }) //nolint:errcheck
	docker("run", "-d", "--name", name, name)
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", name).Run() }) //nolint:errcheck
	return name, docker
}

// waitForYear waits until the last line the container printed is in the given year.
func waitForYear(t *testing.T, docker func(args ...string) string, name, year string) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if last = docker("logs", "--tail", "1", name); strings.HasPrefix(last, year) {
			return
		}
	}
	t.Fatalf("the container never printed year %s; last line %q", year, last)
}

// TestDockerContainer changes the clock of a real container.
func TestDockerContainer(t *testing.T) {
	name, docker := testContainer(t)
	waitForYear := func(year string) { t.Helper(); waitForYear(t, docker, name, year) }

	var out bytes.Buffer
	old := stdout
	stdout = &out
	defer func() { stdout = old }()
	now := time.Now().UTC().Format("2006")
	waitForYear(now)
	if err := run([]string{"docker", "set", name, "--time=2040-06-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	waitForYear("2040")
	if err := run([]string{"docker", "reset", name}); err != nil {
		t.Fatal(err)
	}
	waitForYear(now)
	if err := run([]string{"docker", "reset", name}); err != nil || !strings.Contains(out.String(), "already on real time") {
		t.Errorf("a second reset: %v\n%s", err, out.String())
	}

	// A process started later is only covered while something watches.
	c, err := (func() (container, error) {
		api, err := newDockerAPI()
		if err != nil {
			return container{}, err
		}
		return api.inspect(context.Background(), name)
	})()
	if err != nil {
		t.Fatal(err)
	}
	f := newContainerFake(c, clockFrom(time.Date(2041, 1, 1, 0, 0, 0, 0, time.UTC), false), false)
	if n, err := f.sync(); n != 1 || err != nil {
		t.Fatalf("first sync faked %d, %v; want 1", n, err)
	}
	if n, err := f.sync(); n != 0 || err != nil {
		t.Fatalf("second sync faked %d, %v; want 0", n, err)
	}
	docker("exec", "-d", name, "/clockprinter")
	for deadline := time.Now().Add(10 * time.Second); len(f.procs) < 2; time.Sleep(100 * time.Millisecond) {
		if _, err := f.sync(); err != nil || time.Now().After(deadline) {
			t.Fatalf("the process started by docker exec was never faked: %d faked, %v", len(f.procs), err)
		}
	}
	if n, err := f.reset(); n != 2 || err != nil {
		t.Fatalf("reset %d, %v; want 2", n, err)
	}
	waitForYear(now)
}

// lockedBuffer is a buffer that one goroutine reads while another writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// awaitStdout collects what the command prints, and returns a function that waits for
// some text to be in it.
func awaitStdout(t *testing.T) (await func(what string)) {
	t.Helper()
	var out lockedBuffer
	old := stdout
	stdout = &out
	t.Cleanup(func() { stdout = old })
	return func(what string) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); !strings.Contains(out.String(), what); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("never printed %q:\n%s", what, out.String())
			}
		}
	}
}

// TestDockerWatch runs docker set --watch as a user does: programs started later get the
// clock too, and Ctrl-C puts them all back on real time.
func TestDockerWatch(t *testing.T) {
	name, docker := testContainer(t)
	await := awaitStdout(t)

	done := make(chan error, 1)
	go func() {
		done <- run([]string{"docker", "set", name, "--time=2040-06-01T00:00:00Z", "--freeze", "--watch"})
	}()
	await("watching for new processes") // from here on, an interrupt ends the watch and not the test
	waitForYear(t, docker, name, "2040")
	first := docker("logs", "--tail", "1", name)
	time.Sleep(1500 * time.Millisecond)
	if second := docker("logs", "--tail", "1", name); first != second {
		t.Errorf("a frozen container printed %s, then %s", first, second)
	}
	docker("exec", "-d", name, "/clockprinter")
	await(name + ": 1 process joined")

	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("docker set --watch: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Ctrl-C did not end the watch")
	}
	await("clock reset to real time (2 processes)")
	waitForYear(t, docker, name, time.Now().UTC().Format("2006"))
}

// A container that restarts gets the clock again, and the watch ends when it is removed.
func TestDockerWatchFollowsARestart(t *testing.T) {
	name, docker := testContainer(t)
	await := awaitStdout(t)
	done := make(chan error, 1)
	go func() { done <- run([]string{"docker", "set", name, "--time=2040-06-01T00:00:00Z", "--watch"}) }()
	await("watching for new processes")

	docker("restart", "-t", "0", name)
	await(name + ": 1 process joined")
	waitForYear(t, docker, name, "2040")

	docker("rm", "-f", name)
	await(name + ": removed")
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "every container has been removed") {
			t.Errorf("err = %v, want it to say that the container is gone", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the watch did not end")
	}
}

// zombie returns the pid of a process that has exited, but is listed until the test ends.
func zombie(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Wait() }) //nolint:errcheck
	// Wait for the exit without collecting the status.
	if err := unix.Waitid(unix.P_PID, cmd.Process.Pid, nil, unix.WEXITED|unix.WNOWAIT, nil); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// containerOf makes a running container called web appear to hold the given processes.
func containerOf(t *testing.T, pids ...int) {
	t.Helper()
	fakeDocker(t, map[string]string{"/containers/web/json": `{"Id":"aaa","Name":"/web","State":{"Pid":11}}`})
	old := lookupPIDs
	lookupPIDs = func(string) ([]int, error) { return pids, nil }
	t.Cleanup(func() { lookupPIDs = old })
}

func startSleeper(t *testing.T) int {
	t.Helper()
	requireTool(t, "sleep")
	cmd := exec.Command("sleep", "300")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	return cmd.Process.Pid
}

func needRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
}

// Many containers have a first process that never collects the status of others. Those stay
// listed for good, and any process can be for a moment.
func TestDockerPassesOverProcessesThatHaveExited(t *testing.T) {
	needRoot(t)
	sleeper := startSleeper(t)
	containerOf(t, zombie(t), sleeper)
	out := captureStdout(t)
	if err := run([]string{"docker", "set", "web", "--time=2040-06-01T00:00:00Z"}); err != nil {
		t.Errorf("set: %v", err)
	}
	if !strings.Contains(out.String(), "1 process)") {
		t.Errorf("set printed %q, want it to count 1 process", out)
	}
	if err := run([]string{"docker", "reset", "web"}); err != nil {
		t.Errorf("reset: %v", err)
	}
	if !strings.Contains(out.String(), "reset to real time (1 process)") {
		t.Errorf("reset printed %q, want it to count 1 process", out)
	}
}

// The first thread of a process can end before the others. Such a process still runs, so
// that it cannot be faked must be said.
func TestExitedSeesTheOtherThreads(t *testing.T) {
	if !exited(zombie(t), syscall.EPERM) {
		t.Error("a process that has exited is taken for a running one")
	}
	requireTool(t, "go")
	dir := t.TempDir()
	src, program := filepath.Join(dir, "main.go"), filepath.Join(dir, "leaderless")
	if err := os.WriteFile(src, []byte(`package main

import ("runtime"; "syscall"; "time")

func init() { runtime.LockOSThread() } // main runs on the first thread

func main() {
	go time.Sleep(5 * time.Minute)
	time.Sleep(10 * time.Millisecond) // other threads exist
	syscall.RawSyscall(syscall.SYS_EXIT, 0, 0, 0)
}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", program, src).CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cmd := exec.Command(program)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", cmd.Process.Pid))
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("the first thread never ended: %s, %v", b, err)
		}
		if exiting(b) {
			break
		}
	}
	if exited(cmd.Process.Pid, syscall.EPERM) {
		t.Error("a process whose first thread has ended is taken to have exited")
	}
}

// Closing the terminal must put the clock back, as Ctrl-C does.
func TestDockerWatchEndsWhenTheTerminalCloses(t *testing.T) {
	needRoot(t)
	// Go would end the test itself if nobody caught the signal.
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGHUP)
	defer signal.Stop(caught)

	containerOf(t, startSleeper(t))
	await := awaitStdout(t)
	done := make(chan error, 1)
	go func() { done <- run([]string{"docker", "set", "web", "--time=2040-06-01T00:00:00Z", "--watch"}) }()
	await("watching for new processes")
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the watch did not end")
	}
	await("web: clock reset to real time (1 process)")
}

// `docker set --watch | head` leaves epochd without a reader. It must go on, and still put
// the clock back at the end. Go ends only a program whose own standard output is closed,
// so this test runs itself as epochd.
func TestDockerWatchOutlivesTheReaderOfItsMessages(t *testing.T) {
	needRoot(t)
	if file := os.Getenv("STAND_IN_FOR_WATCH"); file != "" {
		lookupPIDs = func(string) ([]int, error) {
			b, err := os.ReadFile(file)
			if err != nil {
				return nil, err
			}
			var pids []int
			for _, f := range strings.Fields(string(b)) {
				pid, err := strconv.Atoi(f)
				if err != nil {
					return nil, err
				}
				pids = append(pids, pid)
			}
			return pids, nil
		}
		if err := run([]string{"docker", "set", "web", "--time=2040-06-01T00:00:00Z", "--watch"}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		os.Exit(0)
	}

	first, second := startSleeper(t), startSleeper(t)
	containerOf(t) // for its Docker daemon, which the program below asks too
	file := filepath.Join(t.TempDir(), "pids")
	setPIDs := func(pids string) {
		t.Helper()
		if err := os.WriteFile(file+".new", []byte(pids), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(file+".new", file); err != nil {
			t.Fatal(err)
		}
	}
	setPIDs(fmt.Sprint(first))

	watch := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	watch.Env = append(os.Environ(), "STAND_IN_FOR_WATCH="+file)
	watch.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var errOut lockedBuffer
	watch.Stderr = &errOut
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close() //nolint:errcheck
	watch.Stdout = w
	start(t, watch)
	w.Close() //nolint:errcheck
	for lines := bufio.NewScanner(r); ; {
		if !lines.Scan() {
			t.Fatalf("the watch did not start: %v\n%s", lines.Err(), errOut.String())
		}
		if strings.HasPrefix(lines.Text(), "watching for new processes") {
			break
		}
	}
	r.Close() //nolint:errcheck

	setPIDs(fmt.Sprint(first, second))
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := inject.Adopt(second); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the second process was never faked: %v\n%s", err, errOut.String())
		}
	}
	// It now says so, to nobody.
	if err := watch.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if ws := waitExit(t, watch); ws != 0 {
		t.Errorf("the watch ended with status %#x, want 0\n%s", ws, errOut.String())
	}
	for _, pid := range []int{first, second} {
		if _, err := inject.Adopt(pid); !errors.Is(err, inject.ErrNotInjected) {
			t.Errorf("pid %d: %v, want it back on real time", pid, err)
		}
	}
}

// A service can have several containers. All are changed, even if nobody reads the line
// about the first, as in `epochd docker reset web | head -1`.
func TestDockerReachesEveryContainerWithoutAReader(t *testing.T) {
	needRoot(t)
	if ids := os.Getenv("STAND_IN_FOR_SERVICE"); ids != "" {
		lookupPIDs = func(id string) ([]int, error) {
			first, second, _ := strings.Cut(ids, " ")
			pid, err := strconv.Atoi(map[string]string{"aaa": first, "bbb": second}[id])
			return []int{pid}, err
		}
		if err := run(strings.Fields(os.Getenv("STAND_IN_ARGS"))); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		os.Exit(0)
	}

	fakeDocker(t, map[string]string{
		"/containers/json":     `[{"Id":"aaa","Labels":{}},{"Id":"bbb","Labels":{}}]`,
		"/containers/aaa/json": `{"Id":"aaa","Name":"/web-1","State":{"Pid":11}}`,
		"/containers/bbb/json": `{"Id":"bbb","Name":"/web-2","State":{"Pid":12}}`,
	})
	pids := []int{startSleeper(t), startSleeper(t)}
	for _, step := range []struct {
		args  string
		faked bool
	}{
		{"docker set web --time=2040-06-01T00:00:00Z", true},
		{"docker reset web", false},
	} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		r.Close() //nolint:errcheck
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), "STAND_IN_ARGS="+step.args, fmt.Sprintf("STAND_IN_FOR_SERVICE=%d %d", pids[0], pids[1]))
		var errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = w, &errOut
		err = cmd.Run()
		w.Close() //nolint:errcheck
		if err != nil {
			t.Errorf("%s: %v\n%s", step.args, err, errOut.String())
		}
		for i, pid := range pids {
			if _, err := inject.Adopt(pid); (err == nil) != step.faked {
				t.Errorf("after %s, container %d: faked is %v, want %v (%v)", step.args, i+1, err == nil, step.faked, err)
			}
		}
	}
}

func TestDockerTakesTheContainerBetweenFlags(t *testing.T) {
	needRoot(t)
	sleeper := startSleeper(t)
	containerOf(t, sleeper)
	captureStdout(t)
	for _, args := range [][]string{
		{"docker", "set", "--freeze", "web", "--time=2040-06-01T00:00:00Z"},
		{"docker", "reset", "--debug=false", "web"},
	} {
		if err := run(args); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
}
