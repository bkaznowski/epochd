//go:build linux && (amd64 || arm64)

package faketime

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// threadsProgram is a Go program with several threads. For each line it reads it starts
// that many copies of date, each from a new thread, and prints the years they report.
// Meanwhile it serves HTTP requests and collects garbage, to be busy.
const threadsProgram = `package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

func main() {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, strings.Repeat("x", 4096)+fmt.Sprint(time.Now().UTC().Year()))
	}))
	if len(os.Args) > 1 {
		for range 4 {
			go func() {
				for {
					r, err := http.Get("http://" + l.Addr().String())
					if err != nil {
						panic(err)
					}
					io.Copy(io.Discard, r.Body)
					r.Body.Close()
				}
			}()
		}
		go func() {
			for {
				runtime.GC()
			}
		}()
	}
	fmt.Println("ready")
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var n int
		fmt.Sscan(in.Text(), &n)
		years := make([]string, n)
		var wg sync.WaitGroup
		for i := range years {
			wg.Add(1)
			go func() {
				defer wg.Done()
				runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
				b, err := exec.Command("date", "-u", "+%Y").CombinedOutput()
				years[i] = strings.TrimSpace(string(b))
				if err != nil {
					years[i] = "error:" + strings.ReplaceAll(err.Error(), " ", "_")
				}
			}()
		}
		wg.Wait()
		fmt.Println(strings.Join(years, " "), time.Now().UTC().Year())
	}
}
`

type threads struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Scanner
}

func newThreads(t *testing.T, args ...string) *threads {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	src, bin := filepath.Join(dir, "main.go"), filepath.Join(dir, "threads")
	if err := os.WriteFile(src, []byte(threadsProgram), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, b)
	}
	var err error
	p := &threads{cmd: exec.Command(bin, args...)}
	p.cmd.Stderr = os.Stderr
	if p.in, err = p.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe() // not StdoutPipe, which needs a cmd.Wait
	if err != nil {
		t.Fatal(err)
	}
	p.cmd.Stdout, p.out = w, bufio.NewScanner(r)
	t.Cleanup(func() {
		if p.cmd.Process != nil {
			p.cmd.Process.Kill() //nolint:errcheck
		}
		w.Close() //nolint:errcheck
		r.Close() //nolint:errcheck
	})
	return p
}

func (p *threads) read(t *testing.T) string {
	t.Helper()
	got := make(chan string, 1)
	go func() { p.out.Scan(); got <- p.out.Text() }()
	select {
	case s := <-got:
		return s
	case <-time.After(30 * time.Second):
		t.Fatal("the program does not answer")
		return ""
	}
}

// expect starts n programs from n threads and checks that they and the program itself
// are in the given year.
func (p *threads) expect(t *testing.T, n int, year string) {
	t.Helper()
	fmt.Fprintln(p.in, n) //nolint:errcheck
	wrong := map[string]int{}
	got := strings.Fields(p.read(t))
	for _, y := range got {
		if y != year {
			wrong[y]++
		}
	}
	if len(got) != n+1 || len(wrong) > 0 {
		t.Errorf("of %d answers, want %d, all %s; the others: %v", len(got), n+1, year, wrong)
	}
}

// expectReleased checks that no thread of the program is traced or stopped.
func (p *threads) expectReleased(t *testing.T) {
	t.Helper()
	tasks, _ := filepath.Glob("/proc/" + strconv.Itoa(p.cmd.Process.Pid) + "/task/*/status")
	if len(tasks) < 3 {
		t.Errorf("found %d threads, want several", len(tasks))
	}
	for _, task := range tasks {
		b, _ := os.ReadFile(task) // the thread may have ended
		for _, l := range strings.Split(string(b), "\n") {
			state, isState := strings.CutPrefix(l, "State:")
			tracer, isTracer := strings.CutPrefix(l, "TracerPid:")
			if isState && strings.ContainsAny(strings.TrimSpace(state)[:1], "Tt") || isTracer && strings.TrimSpace(tracer) != "0" {
				t.Errorf("%s: %s", task, l)
			}
		}
	}
}

func date(year int) time.Time { return time.Date(year, 6, 1, 0, 0, 0, 0, time.UTC) }

// The point of following every thread: no program reads real time, even briefly, and
// each change of the clock reaches those started after it.
func TestTrackingReachesChildrenOfEveryThread(t *testing.T) {
	for _, how := range []string{"start", "attach"} {
		for _, load := range []string{"idle", "busy"} {
			t.Run(how+"/"+load, func(t *testing.T) {
				var args []string
				if load == "busy" {
					args = []string{load}
				}
				p := newThreads(t, args...)
				s := NewSession(date(2030), WithTracking())
				if how == "start" {
					if err := s.Start(p.cmd); err != nil {
						t.Fatal(err)
					}
					p.read(t)
				} else {
					if err := p.cmd.Start(); err != nil {
						t.Fatal(err)
					}
					p.read(t)
					p.expect(t, 10, strconv.Itoa(time.Now().UTC().Year())) // more threads to attach to
					if err := s.Attach(p.cmd.Process.Pid); err != nil {
						t.Fatal(err)
					}
				}
				p.expect(t, 30, "2030")
				if err := s.SetTime(date(2035)); err != nil {
					t.Fatal(err)
				}
				p.expect(t, 30, "2035")
				if err := s.Freeze(date(2040)); err != nil {
					t.Fatal(err)
				}
				p.expect(t, 30, "2040")
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				p.expectReleased(t)
				p.expect(t, 0, "2040") // it still answers; new programs are on their own now
			})
		}
	}
}

// Each tracker waits for whatever its own OS thread is attached to. One that took
// another's events would leave threads stopped, and lose children.
func TestTrackersDoNotTakeEachOthersEvents(t *testing.T) {
	const programs = 8
	s := NewSession(date(2030), WithTracking())
	defer s.Close() //nolint:errcheck
	ps := make([]*threads, programs)
	for i := range ps {
		ps[i] = newThreads(t)
	}
	var wg sync.WaitGroup
	errs := make([]error, programs)
	for i, p := range ps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.Start(p.cmd)
		}()
	}
	wg.Wait()
	for i, p := range ps {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		p.read(t)
	}
	for range 3 {
		for _, p := range ps {
			fmt.Fprintln(p.in, 10) //nolint:errcheck
		}
		for i, p := range ps {
			if got := p.read(t); strings.Count(got, "2030") != 11 {
				t.Errorf("program %d: %s; want 2030 eleven times", i, got)
			}
		}
	}
}

// The option for programs that cannot afford it still follows the main thread's children
// at once, leaves the other threads alone, and finds their children by looking.
func TestMainThreadTracking(t *testing.T) {
	p := newThreads(t)
	s := NewSession(date(2030), WithMainThreadTracking())
	defer s.Close() //nolint:errcheck
	if err := s.Start(p.cmd); err != nil {
		t.Fatal(err)
	}
	p.read(t)
	pid := p.cmd.Process.Pid
	tids, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*", pid))
	traced := 0
	for _, dir := range tids {
		if tid, _ := strconv.Atoi(filepath.Base(dir)); tracerOf(tid) > 0 {
			traced++
		}
	}
	if traced != 1 || len(tids) < 2 {
		t.Errorf("%d of %d threads are traced, want only the main one", traced, len(tids))
	}

	out := filepath.Join(t.TempDir(), "year")
	sh := exec.Command("sh", "-c", `date -u +%Y > "$0"; :`, out)
	if err := s.Start(sh); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, _ := os.ReadFile(out); len(b) > 0 {
			if y := strings.TrimSpace(string(b)); y != "2030" {
				t.Errorf("a child of the main thread is in %s", y)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no answer")
		}
	}
}

// Postgres starts a process for each connection. One opened before the clock moves has to
// follow, and so does one opened after.
func TestTrackingPostgres(t *testing.T) {
	found, _ := filepath.Glob("/usr/lib/postgresql/*/bin/postgres")
	if len(found) == 0 {
		t.Skip("postgres is not installed")
	}
	bin := filepath.Dir(found[len(found)-1])
	dir, err := os.MkdirTemp("/tmp", "faketime-pg-") // short, for the socket's path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) }) //nolint:errcheck
	command := func(name string, args ...string) *exec.Cmd {
		c := exec.Command(filepath.Join(bin, name), args...)
		c.Dir = dir
		if os.Getuid() == 0 { // which postgres refuses to run as
			c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		}
		return c
	}
	if os.Getuid() == 0 {
		if err := os.Chown(dir, 65534, 65534); err != nil {
			t.Fatal(err)
		}
	}
	data := filepath.Join(dir, "data")
	if out, err := command("initdb", "-D", data, "-U", "postgres", "-A", "trust", "--no-sync").CombinedOutput(); err != nil {
		t.Fatalf("initdb: %v\n%s", err, out)
	}

	s := NewSession(date(2030), WithTracking())
	server := command("postgres", "-D", data, "-k", dir, "-c", "listen_addresses=", "-c", "fsync=off")
	if err := s.Start(server); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Process.Signal(syscall.SIGQUIT) //nolint:errcheck
		time.Sleep(200 * time.Millisecond)
		s.Close() //nolint:errcheck
	})
	psql := func() *exec.Cmd { return command("psql", "-h", dir, "-U", "postgres", "-At") }
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		c := psql()
		c.Stdin = strings.NewReader("select 1;")
		out, err := c.CombinedOutput()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("postgres does not answer: %v\n%s", err, out)
		}
	}

	open := psql()
	in, err := open.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := open.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := open.Start(); err != nil {
		t.Fatal(err)
	}
	defer open.Wait() //nolint:errcheck
	defer in.Close()  //nolint:errcheck
	answers := bufio.NewScanner(stdout)
	const year = "select extract(year from now());\n"
	for _, want := range []int{2030, 2035, 2040} {
		if err := s.SetTime(date(want)); err != nil {
			t.Fatal(err)
		}
		io.WriteString(in, year) //nolint:errcheck
		answers.Scan()
		fresh := psql()
		fresh.Stdin = strings.NewReader(year)
		out, err := fresh.Output()
		if y := strconv.Itoa(want); answers.Text() != y || strings.TrimSpace(string(out)) != y {
			t.Errorf("the open connection is in %s, a new one in %s, %v; want %s", answers.Text(), out, err, y)
		}
	}
}
