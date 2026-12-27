//go:build linux

package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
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
