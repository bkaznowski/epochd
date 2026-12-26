//go:build linux && (amd64 || arm64)

package main

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/faketime"
)

var start = time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)

// stack is the service and its database, on one clock.
type stack struct {
	session  *faketime.Session
	url      string
	dir      string // the database's files and socket
	database *exec.Cmd
	service  *exec.Cmd
}

// newStack makes an empty database, on the real clock, and starts nothing yet.
func newStack(t *testing.T, session *faketime.Session) *stack {
	t.Helper()
	s := &stack{session: session}
	var err error
	if s.dir, err = os.MkdirTemp("", "trials-"); err != nil { // short, as the path of a socket has to be
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.stop(); err != nil {
			t.Error(err)
		}
	})
	if os.Geteuid() == 0 {
		if err := os.Chown(s.dir, nobody, nobody); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := s.postgres("initdb", "-D", "data", "-U", "postgres", "-A", "trust", "--no-sync").CombinedOutput(); err != nil {
		t.Fatalf("initdb: %v\n%s", err, out)
	}
	return s
}

// startDatabase starts PostgreSQL in the session and waits until it is ready. It listens
// only on a socket in dir.
func (s *stack) startDatabase(mode faketime.Mode) error {
	s.database = s.postgres("postgres", "-D", "data", "-k", s.dir, "-c", "listen_addresses=", "-c", "fsync=off")
	if err := s.session.StartMode(s.database, mode); err != nil {
		return fmt.Errorf("starting postgres: %w", err)
	}
	for tries := 0; s.postgres("pg_isready", "-h", s.dir).Run() != nil; tries++ {
		if tries == 300 {
			return errors.New("postgres was not ready after 30 seconds")
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// startService starts the service in the session. It picks a free port and prints it.
func (s *stack) startService(mode faketime.Mode) error {
	s.service = exec.Command(serviceBin)
	s.service.Env = append(os.Environ(), "DATABASE=host="+s.dir+" user=postgres sslmode=disable")
	s.service.Stderr = os.Stderr
	out, err := s.service.StdoutPipe()
	if err != nil {
		return err
	}
	if err := s.session.StartMode(s.service, mode); err != nil {
		return fmt.Errorf("starting the service: %w", err)
	}
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		return fmt.Errorf("the service did not say where it listens: %w", err)
	}
	s.url = "http://" + strings.TrimSpace(addr)
	return nil
}

func (s *stack) stop() error {
	return errors.Join(
		s.end(s.service, syscall.SIGKILL),
		s.end(s.database, syscall.SIGQUIT), // PostgreSQL's quick way out
		s.session.Close(),
		os.RemoveAll(s.dir),
	)
}

// end stops a program of the session. It uses WaitPID because cmd.Wait does not work for
// a program that the session tracks: it can return early, and the signal can get lost.
func (s *stack) end(cmd *exec.Cmd, sig os.Signal) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if err := cmd.Process.Signal(sig); err != nil {
		return err
	}
	_, err := s.session.WaitPID(cmd.Process.Pid)
	return err
}

var (
	serviceBin  string // the service, built by TestMain
	postgresBin string // the directory of the PostgreSQL programs
)

func TestMain(m *testing.M) {
	os.Exit(func() int {
		var err error
		if postgresBin, err = findPostgres(); err != nil {
			log.Print(err)
			return 1
		}
		dir, err := os.MkdirTemp("", "trials-bin-")
		if err != nil {
			log.Print(err)
			return 1
		}
		defer os.RemoveAll(dir)
		serviceBin = filepath.Join(dir, "service")
		if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", serviceBin, ".").CombinedOutput(); err != nil {
			log.Printf("go build: %v\n%s", err, out)
			return 1
		}
		return m.Run()
	}())
}

// findPostgres looks on the PATH, and then where Debian and Ubuntu keep the programs.
func findPostgres() (string, error) {
	if path, err := exec.LookPath("postgres"); err == nil {
		return filepath.Dir(path), nil
	}
	found, _ := filepath.Glob("/usr/lib/postgresql/*/bin/postgres")
	if len(found) == 0 {
		return "", errors.New("this example needs PostgreSQL: install it, for example with: apt-get install postgresql")
	}
	return filepath.Dir(found[len(found)-1]), nil
}

const nobody = 65534

// postgres is a command for one of the PostgreSQL programs. They refuse to run as root, so
// a test that is root runs them as nobody.
func (s *stack) postgres(program string, args ...string) *exec.Cmd {
	cmd := exec.Command(filepath.Join(postgresBin, program), args...)
	cmd.Dir = s.dir
	if os.Geteuid() == 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: nobody, Gid: nobody}}
	}
	return cmd
}
