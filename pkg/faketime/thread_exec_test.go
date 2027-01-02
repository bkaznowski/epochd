//go:build linux && (amd64 || arm64)

package faketime

import (
	"fmt"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// buildLeaderless builds a program whose main thread ends at once. Its other thread waits
// for a line of input, and then runs sleep in place of the program.
//
// When a thread other than the main one calls exec, the kernel ends the main thread first.
// So for a moment every such program is in the state that this one stays in.
func buildLeaderless(t *testing.T) string {
	return buildC(t, "leaderless", `
#include <pthread.h>
#include <unistd.h>
static void *other(void *arg) {
    char c;
    if (read(0, &c, 1) == 1) execlp("sleep", "sleep", "60", (char *)0);
    _exit(1);
}
int main(void) {
    pthread_t t;
    pthread_create(&t, 0, other, 0);
    pthread_exit(0);
}
`, "-pthread")
}

func mainThreadEnded(pid int) bool {
	main, ok := readTask("/proc/" + strconv.Itoa(pid) + "/stat")
	return ok && main.zombie
}

// A change of the clock must reach a program whose main thread has ended, and must not make
// the session or the tracker forget it: when another of its threads then calls exec, the new
// program has to be on the clock as well.
func TestClockChangeWithoutAMainThread(t *testing.T) {
	needTool(t, "sleep")
	bin := buildLeaderless(t)
	for _, c := range []struct {
		name  string
		opts  []SessionOption
		child bool
	}{
		{"itself", []SessionOption{WithTracking()}, false},
		{"child", []SessionOption{WithTracking()}, true},
		{"itself, main thread tracking", []SessionOption{WithMainThreadTracking()}, false},
		{"child, main thread tracking", []SessionOption{WithMainThreadTracking()}, true},
		{"untracked", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSession(in2030, c.opts...)
			t.Cleanup(func() { s.Close() }) //nolint:errcheck
			cmd := exec.Command(bin)
			if c.child {
				cmd = exec.Command("sh", "-c", `exec 3<&0; "$0" <&3 & echo $!; wait`, bin)
			}
			killGroup(t, cmd)
			in, out := startWith(t, s, cmd)
			pid := cmd.Process.Pid
			if c.child {
				if _, err := fmt.Fscan(out, &pid); err != nil {
					t.Fatal(err)
				}
			}
			eventually(t, "the main thread to end", func() bool { return mainThreadEnded(pid) })

			if err := s.SetTime(in2040); err != nil {
				t.Errorf("SetTime: %v", err)
			}
			if tid := liveThread(pid); !inYear(tid, 2040) {
				now, ok := clockIn(tid)
				t.Errorf("the program is on %v (hooked: %t), want 2040", now, ok)
			}
			if n := s.Prune(); n != 0 || len(s.PIDs()) != 1 {
				t.Errorf("Prune() = %d and PIDs() = %v, want the program to stay", n, s.PIDs())
			}
			if len(c.opts) == 0 {
				return // an exec loses the clock without tracking
			}
			if err := s.Freeze(in2030); err != nil {
				t.Errorf("Freeze: %v", err)
			}

			fmt.Fprintln(in, "go") //nolint:errcheck
			eventually(t, "the new program to be on the clock", func() bool {
				return processName(pid) == "sleep" && inYear(pid, 2030)
			})
			// Not at once: the new hooks may not be in the books yet.
			eventually(t, "the new program to follow SetTime", func() bool {
				if err := s.SetTime(in2040); err != nil {
					t.Fatal(err)
				}
				return inYear(pid, 2040)
			})
			if err := loopError(s.trackers[0]); err != nil {
				t.Error(err)
			}
		})
	}
}

// Killing such a program ends it as any other, and a change of the clock lets go of it.
func TestClockChangeAfterAProgramWithoutAMainThreadIsKilled(t *testing.T) {
	bin := buildLeaderless(t)
	s := NewSession(in2030)
	cmd := exec.Command(bin)
	killGroup(t, cmd)
	startWith(t, s, cmd)
	pid := cmd.Process.Pid
	eventually(t, "the main thread to end", func() bool { return mainThreadEnded(pid) })
	syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck
	eventually(t, "the program to be gone", func() bool { return !processRunning(pid) })
	if err := s.SetTime(in2040); err != nil {
		t.Errorf("SetTime: %v", err)
	}
	if pids := s.PIDs(); len(pids) != 0 {
		t.Errorf("PIDs() = %v, want none", pids)
	}
	if _, err := s.WaitPID(pid); err != nil {
		t.Error(err)
	}
}

// The same with nothing held up: the clock keeps changing while a thread that is not the
// main one calls exec.
func TestClockChangesDuringAnExecFromAnotherThread(t *testing.T) {
	needTool(t, "sleep")
	bin := buildC(t, "threadexec", `
#include <pthread.h>
#include <unistd.h>
static void *other(void *arg) {
    usleep(20000);
    execlp("sleep", "sleep", "60", (char *)0);
    _exit(1);
}
static void *idle(void *arg) { for (;;) pause(); }
int main(void) {
    pthread_t t;
    for (int i = 0; i < 60; i++) pthread_create(&t, 0, idle, 0); /* the kernel has to end them all */
    pthread_create(&t, 0, other, 0);
    for (;;) pause();
}
`, "-pthread")
	for range 20 {
		func() {
			s := NewSession(in2030, WithTracking())
			defer s.Close() //nolint:errcheck
			cmd := exec.Command("sh", "-c", `"$0" & echo $!; "$0"`, bin)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			_, out := startWith(t, s, cmd)
			defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) //nolint:errcheck
			var pid int
			if _, err := fmt.Fscan(out, &pid); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the exec", func() bool {
				if err := s.SetTime(in2030); err != nil {
					t.Fatalf("SetTime: %v", err)
				}
				return processName(pid) == "sleep"
			})
			eventually(t, "the new program to follow SetTime", func() bool {
				if err := s.SetTime(in2040); err != nil {
					t.Fatalf("SetTime: %v", err)
				}
				return inYear(pid, 2040)
			})
			if pids := s.PIDs(); len(pids) != 1 {
				t.Errorf("PIDs() = %v, want the program", pids)
			}
		}()
	}
}

// What /proc says is not proof that a process has gone, as it may be in the middle of an
// exec. So the tracker keeps an attached process until it is told that it has exited.
func TestClockChangeLeavesExitsToTheTracker(t *testing.T) {
	needTool(t, "sleep")
	s := NewTestSession(t, in2030)
	held, release := holdTracker(t, "sleep")
	// The first child waits for the end of its input, and never calls exec.
	cmd := exec.Command("sh", "-c", `exec 3<&0; (while :; do read x; done) <&3 & echo $!; sleep 60`)
	killGroup(t, cmd)
	_, out := startWith(t, s, cmd)
	var child int
	if _, err := fmt.Fscan(out, &child); err != nil {
		t.Fatal(err)
	}
	<-held
	ct := s.trackers[0]
	h := ct.handleOf(child)
	if h == nil {
		t.Fatalf("the tracker does not follow the child %d", child)
	}
	syscall.Kill(child, syscall.SIGKILL) //nolint:errcheck
	eventually(t, "the child to exit", func() bool { return !processRunning(child) })
	if err := s.SetTime(in2040); err != nil {
		t.Errorf("SetTime: %v", err)
	}
	if ct.handleOf(child) != h {
		t.Error("the tracker has dropped the child before it was told of its exit")
	}
	release()
	eventually(t, "the tracker to drop the child", func() bool { return ct.handleOf(child) == nil })
}

// buildThreadExec builds a program that runs sleep in its place, from a thread that is not
// the main one, after 2 milliseconds.
func buildThreadExec(t *testing.T) string {
	return buildC(t, "threadexec", `
#include <pthread.h>
#include <unistd.h>
static void *other(void *arg) {
    usleep(2000);
    execlp("sleep", "sleep", "60", (char *)0);
    _exit(1);
}
int main(void) {
    pthread_t t;
    pthread_create(&t, 0, other, 0);
    for (;;) pause();
}
`, "-pthread")
}

// The thread that calls exec takes over the id of the main thread. A look at the threads
// that falls in that moment must not find that they have all ended.
func TestLiveThreadDuringAnExec(t *testing.T) {
	needTool(t, "sleep")
	bin := buildThreadExec(t)
	execs := 0
	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); execs++ {
		cmd := exec.Command(bin)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid, ended := cmd.Process.Pid, false
		for began := time.Now(); !ended && processName(pid) != "sleep" && time.Since(began) < 10*time.Second; {
			ended = liveThread(pid) == 0
		}
		cmd.Process.Kill() //nolint:errcheck
		cmd.Wait()         //nolint:errcheck
		if ended {
			t.Fatalf("after %d execs, a running program was taken for one that has ended", execs)
		}
	}
}

// If only the main thread is followed, no event will tell that the program has gone, so a
// change of the clock decides by itself. At that moment /proc can lack the process.
func TestClockChangeDuringAnExecWithMainThreadTracking(t *testing.T) {
	needTool(t, "sleep")
	bin := buildThreadExec(t)
	execs := 0
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); execs++ {
		s := NewSession(in2030, WithMainThreadTracking())
		cmd := exec.Command(bin)
		if err := s.Start(cmd); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		for began := time.Now(); processName(pid) != "sleep" && time.Since(began) < 10*time.Second; {
			s.SetTime(in2030) //nolint:errcheck // what counts is that the program stays
		}
		n := len(s.PIDs())
		syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck
		s.Close()                          //nolint:errcheck
		cmd.Wait()                         //nolint:errcheck
		if n != 1 {
			t.Fatalf("after %d execs, the session dropped a running program", execs)
		}
	}
}
