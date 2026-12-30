//go:build linux && (amd64 || arm64)

// Package parallel runs tests with different dates at the same time, on the service in the
// folder above and a PostgreSQL database. It uses the experimental packages of faketime:
// session_test.go shares one session between all tests, and pool_test.go gives each test a
// service and a database of its own.
package parallel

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
	"github.com/bkaznowski/epochd/pkg/faketime/experimental/sharedclock"
)

var start = time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)

// stack is one copy of the service and its database, on one clock.
type stack struct {
	session  *faketime.Session
	url      string
	dir      string // the database's files and socket
	database *exec.Cmd
	service  *exec.Cmd
}

// startStack starts PostgreSQL in preload mode and the service in vDSO mode, like
// preload_test.go in the folder above.
func startStack() (_ *stack, err error) {
	s := &stack{session: faketime.NewSession(start)}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.stop())
		}
	}()

	if s.dir, err = os.MkdirTemp("", "trials-"); err != nil {
		return nil, err
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(s.dir, nobody, nobody); err != nil {
			return nil, err
		}
	}
	if out, err := s.postgres("initdb", "-D", "data", "-U", "postgres", "-A", "trust", "--no-sync").CombinedOutput(); err != nil {
		return nil, fmt.Errorf("initdb: %w\n%s", err, out)
	}
	if err := s.startDatabase(); err != nil {
		return nil, err
	}
	if err := s.startService(); err != nil {
		return nil, err
	}
	return s, nil
}

// startDatabase starts PostgreSQL in the session and waits until it is ready. It listens
// only on a socket in dir, so copies cannot clash.
func (s *stack) startDatabase() error {
	s.database = s.postgres("postgres", "-D", "data", "-k", s.dir, "-c", "listen_addresses=", "-c", "fsync=off")
	s.database.SysProcAttr = withDeathSignal(s.database.SysProcAttr, syscall.SIGQUIT)
	if err := s.session.StartMode(s.database, faketime.ModePreload); err != nil {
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
func (s *stack) startService() error {
	s.service = exec.Command(serviceBin)
	s.service.Env = append(os.Environ(), "DATABASE=host="+s.dir+" user=postgres sslmode=disable")
	s.service.Stderr = os.Stderr
	s.service.SysProcAttr = withDeathSignal(nil, syscall.SIGKILL)
	out, err := s.service.StdoutPipe()
	if err != nil {
		return err
	}
	if err := s.session.StartMode(s.service, faketime.ModeVDSO); err != nil {
		return fmt.Errorf("starting the service: %w", err)
	}
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		return fmt.Errorf("the service did not say where it listens: %w", err)
	}
	s.url = "http://" + strings.TrimSpace(addr)
	return nil
}

// withDeathSignal has Linux send sig to a program when the tests end. A panic or a timeout
// ends them without stop.
func withDeathSignal(attr *syscall.SysProcAttr, sig syscall.Signal) *syscall.SysProcAttr {
	if attr == nil {
		attr = &syscall.SysProcAttr{}
	}
	attr.Pdeathsig = sig
	return attr
}

func (s *stack) stop() error {
	return errors.Join(
		s.session.Stop(s.service, syscall.SIGKILL),
		s.session.Stop(s.database, syscall.SIGQUIT), // PostgreSQL's quick way out
		s.session.Close(),
		os.RemoveAll(s.dir),
	)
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
		if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", serviceBin, "..").CombinedOutput(); err != nil {
			log.Printf("go build: %v\n%s", err, out)
			return 1
		}
		if err := startOne(); err != nil {
			log.Print(err)
			return 1
		}
		code := sharedclock.Run(m) // instead of m.Run, for clock.Parallel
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
