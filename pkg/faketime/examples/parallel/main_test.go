//go:build linux && (amd64 || arm64)

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/faketime"
	"github.com/bkaznowski/epochd/pkg/faketime/experimental/sharedclock"
	"github.com/bkaznowski/epochd/pkg/faketime/experimental/stackpool"
)

const day = 24 * time.Hour

var start = time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)

// stack is the service and its clock. Start a database in the same session to have it on
// the same clock.
type stack struct {
	session *faketime.Session
	service *exec.Cmd
	url     string
}

var bin string // the service, built by TestMain

func startStack() (*stack, error) {
	s := &stack{session: faketime.NewSession(start), service: exec.Command(bin)}
	s.service.Stderr = os.Stderr
	// A panic or a timeout ends the tests without stop. Linux kills the service then.
	s.service.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	out, err := s.service.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := s.session.Start(s.service); err != nil {
		return nil, err
	}
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		s.stop() //nolint:errcheck
		return nil, fmt.Errorf("the service did not say where it listens: %w", err)
	}
	s.url = "http://" + strings.TrimSpace(addr)
	return s, nil
}

func (s *stack) stop() error {
	return errors.Join(s.session.Stop(s.service, os.Kill), s.session.Close())
}

func (s *stack) startTrial(t *testing.T, user string, length time.Duration) {
	t.Helper()
	r, err := http.PostForm(s.url+"/trials/"+url.PathEscape(user), url.Values{"for": {length.String()}})
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close() //nolint:errcheck
	if r.StatusCode != http.StatusOK {
		t.Fatalf("starting a trial: %s", r.Status)
	}
}

func (s *stack) expect(t *testing.T, user, want string) {
	t.Helper()
	r, err := http.Get(s.url + "/trials/" + user)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close() //nolint:errcheck
	if got, _ := io.ReadAll(r.Body); string(got) != want {
		t.Errorf("trial of %s is %s, want %s", user, got, want)
	}
}

// One way: a copy of the stack for each test that is running.
var stacks = &stackpool.Pool[*stack]{Size: 4, Start: startStack, Stop: (*stack).stop}

func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "parallel-")
		if err != nil {
			log.Fatal(err)
		}
		defer os.RemoveAll(dir) //nolint:errcheck
		bin = filepath.Join(dir, "service")
		if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, ".").CombinedOutput(); err != nil {
			log.Printf("go build: %v\n%s", err, out)
			return 1
		}
		code := m.Run()
		if err := stacks.Close(); err != nil {
			log.Print(err)
		}
		return code
	}())
}

func TestTrialsWithAPool(t *testing.T) {
	for _, days := range []int{7, 14, 30, 90, 365} {
		t.Run(fmt.Sprintf("%d days", days), func(t *testing.T) {
			t.Parallel()
			s := stacks.Get(t)
			length := time.Duration(days) * day
			s.startTrial(t, "ann", length)

			move := func(d time.Duration) {
				if err := s.session.Advance(d); err != nil {
					t.Fatal(err)
				}
			}
			move(length - time.Hour)
			s.expect(t, "ann", "active")
			move(2 * time.Hour)
			s.expect(t, "ann", "expired")
		})
	}
}

// The other way: every test uses the same session, so one service and one clock. The tests
// take turns with the clock. The data is shared too, so each test has a user of its own.
func TestTrialsOnOneSession(t *testing.T) {
	s, err := startStack()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.stop() }) //nolint:errcheck
	clock, err := sharedclock.New(s.session)
	if err != nil {
		t.Fatal(err)
	}
	for _, from := range []time.Time{
		start,
		time.Date(2032, 2, 28, 12, 0, 0, 0, time.UTC),
		time.Date(2030, 12, 25, 12, 0, 0, 0, time.UTC),
	} {
		for _, days := range []int{7, 30, 365} {
			user := fmt.Sprintf("%s for %d days", from.Format(time.DateOnly), days)
			t.Run(user, func(t *testing.T) {
				t.Parallel()
				c := clock.JoinAt(t, from)
				length := time.Duration(days) * day
				s.startTrial(t, user, length)

				c.Advance(length - time.Hour)
				s.expect(t, user, "active")
				c.Advance(2 * time.Hour)
				s.expect(t, user, "expired")
			})
		}
	}
}
