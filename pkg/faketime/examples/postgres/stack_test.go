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
	"github.com/bkaznowski/epochd/pkg/faketime/experimental/stackpool"
)

// For the tests in main_test.go: each running test borrows one of up to four copies of the service and its database.
var stacks = &stackpool.Pool[*stack]{Size: 4, Start: startStack, Stop: (*stack).stop}

var start = time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)

// stack is one copy of the service and its database, on one clock.
type stack struct {
	session  *faketime.Session
	url      string
	dir      string // the database's files and socket
	database *exec.Cmd
	service  *exec.Cmd
}

func startStack() (_ *stack, err error) {
	s := &stack{session: faketime.NewSession(start)}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.stop())
		}
	}()

	// Not t.TempDir: a copy outlives the test that started it.
	if s.dir, err = os.MkdirTemp("", "trials-"); err != nil {
		return nil, err
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(s.dir, nobody, nobody); err != nil {
			return nil, err
		}
	}
	data := filepath.Join(s.dir, "data")
	if out, err := s.postgres("initdb", "-D", data, "-U", "postgres", "-A", "trust", "--no-sync").CombinedOutput(); err != nil {
		return nil, fmt.Errorf("initdb: %w\n%s", err, out)
	}

	// PostgreSQL starts a process for each connection. In preload mode those are on the
	// fake clock too. It listens only on a socket in dir, so copies cannot clash.
	s.database = s.postgres("postgres", "-D", data, "-k", s.dir, "-c", "listen_addresses=", "-c", "fsync=off")
	if err := s.session.StartMode(s.database, faketime.ModePreload); err != nil {
		return nil, fmt.Errorf("starting postgres: %w", err)
	}
	for tries := 0; s.postgres("pg_isready", "-h", s.dir).Run() != nil; tries++ {
		if tries == 300 {
			return nil, errors.New("postgres was not ready after 30 seconds")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// The service picks a free port and prints it.
	s.service = exec.Command(serviceBin)
	s.service.Env = append(os.Environ(), "DATABASE=host="+s.dir+" user=postgres sslmode=disable")
	s.service.Stderr = os.Stderr
	out, err := s.service.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := s.session.StartMode(s.service, faketime.ModeVDSO); err != nil {
		return nil, fmt.Errorf("starting the service: %w", err)
	}
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("the service did not say where it listens: %w", err)
	}
	s.url = "http://" + strings.TrimSpace(addr)
	return s, nil
}

func (s *stack) stop() error {
	end(s.service, syscall.SIGKILL)
	end(s.database, syscall.SIGQUIT) // PostgreSQL's quick way out
	return errors.Join(s.session.Close(), os.RemoveAll(s.dir))
}

func end(cmd *exec.Cmd, sig os.Signal) {
	if cmd != nil && cmd.Process != nil {
		cmd.Process.Signal(sig)
		cmd.Wait()
	}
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
		if err := startOne(); err != nil {
			log.Print(err)
			return 1
		}
		code := m.Run()
		if err := one.stop(); err != nil {
			log.Print(err)
		}
		if err := stacks.Close(); err != nil {
			log.Print(err)
		}
		return code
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
