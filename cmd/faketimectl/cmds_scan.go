//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// scanTailLines is how much of a failing run's output is shown without --verbose.
const scanTailLines = 30

// scanSelf is the faketimectl binary a scan starts for each run; tests replace it.
var scanSelf = os.Executable

func cmdScan(args []string) error {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	only := fs.String("only", "", "comma-separated `names` of built-in dates to use (see --list)")
	list := fs.Bool("list", false, "print the dates and exit")
	verbose := fs.Bool("verbose", false, "show the command's output as it runs")
	quick := fs.Bool("quick", false, "run once per date: do not check failures again, or look for the day they start")
	var extra []string
	fs.Func("at", "also run at this `date`, 2030-01-31 or RFC 3339; may be repeated. Without --only, replaces the built-in dates", func(s string) error {
		extra = append(extra, s)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}

	now := time.Now()
	dates := scanDates(now)
	var err error
	switch {
	case *only != "":
		if dates, err = pickDates(dates, *only); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
	case len(extra) > 0:
		dates = nil
	}
	for _, s := range extra {
		d, err := parseScanDate(s, now.Location())
		if err != nil {
			return fmt.Errorf("scan: %w", err)
		}
		dates = append(dates, d)
	}
	if *list {
		for _, d := range dates {
			fmt.Fprintf(stdout, "%-15s %s  %s\n", d.Name, d.Time.Format("2006-01-02 15:04"), d.Why)
		}
		return nil
	}

	command := fs.Args()
	if len(command) == 0 {
		return fmt.Errorf("scan: a command is required\nusage: faketimectl scan [--only=NAMES] [--at=DATE]... [--quick] [--verbose] [--] COMMAND [ARGS]")
	}
	self, err := scanSelf()
	if err != nil {
		return fmt.Errorf("scan: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	s := &scanner{self: self, command: command, verbose: *verbose, quick: *quick}
	if err := s.prepare(); err != nil {
		return fmt.Errorf("scan: %w", err)
	}
	defer s.cleanup()

	failed, err := s.scan(ctx, dates)
	if err != nil {
		return fmt.Errorf("scan: %w", err)
	}
	if failed > 0 {
		s.cleanup() // exitFunc skips deferred calls
		exitFunc(1)
	}
	return nil
}

// scanner runs one command at several dates.
type scanner struct {
	self    string
	command []string
	verbose bool
	quick   bool

	goTool bool   // the command is the go tool, so only what it runs is faked
	dir    string // holds the two below
	cache  string // a throwaway GOCACHE for whatever runs on the fake clock
	state  string // where go's test binaries are noted; see scanNote

	// Set if go test fails today, to scan the rest. See leaveOut.
	passing []string // the package directories to scan
	skip    []string // those whose tests fail today
	left    int      // how many packages are left out, with those that do not build
}

// prepare decides how to fake the clock of the command.
//
// The go tool itself must not run on a fake clock. It would answer from its test
// cache, which knows nothing of the date, and it deletes build cache entries that
// look old, which is all of them once it believes it is 2038. So go stays on real
// time, and its -exec flag puts each test binary on the fake clock.
//
// What runs on the fake clock may run go in turn, as make does and as some tests do.
// It gets a cache of its own, to keep it away from the real one.
func (s *scanner) prepare() error {
	switch filepath.Base(s.command[0]) {
	case "go", "gotestsum":
		if filepath.Base(s.command[0]) == "go" && !slices.Contains(s.command, "test") && !slices.Contains(s.command, "run") {
			return errors.New("of the go commands, only go test and go run can be scanned")
		}
		for _, a := range append(strings.Fields(os.Getenv("GOFLAGS")), s.command...) {
			if a = strings.Trim(a, `"'`); strings.HasPrefix(a, "-exec") || strings.HasPrefix(a, "--exec") {
				return errors.New("scan uses go's -exec flag itself, so it cannot be combined with another one")
			}
		}
		for _, path := range []string{s.self, os.TempDir()} {
			if strings.ContainsAny(path, `"'`) {
				return fmt.Errorf("the paths of faketimectl and of the temporary directory must not contain quotes: %s", path)
			}
		}
		s.goTool = true
	}
	dir, err := os.MkdirTemp("", "faketimectl-scan-")
	if err != nil {
		return err
	}
	s.dir, s.cache, s.state = dir, filepath.Join(dir, "cache"), filepath.Join(dir, "state")
	for _, d := range []string{s.cache, s.state} {
		if err := os.Mkdir(d, 0o700); err != nil {
			s.cleanup()
			return err
		}
	}
	return nil
}

func (s *scanner) cleanup() {
	if s.dir != "" {
		os.RemoveAll(s.dir) //nolint:errcheck
	}
}

// commandAt builds the command with its clock starting at t.
func (s *scanner) commandAt(ctx context.Context, t time.Time) *exec.Cmd {
	stamp := t.Format(time.RFC3339)
	// Say that the cache was cleaned at t. Otherwise the first go to run there cleans it,
	// and deletes what others running at the same time have just written.
	os.WriteFile(filepath.Join(s.cache, "trim.txt"), strconv.AppendInt(nil, t.Unix(), 10), 0o600) //nolint:errcheck // at worst it is cleaned
	var cmd *exec.Cmd
	if s.goTool {
		cmd = exec.CommandContext(ctx, s.command[0], s.command[1:]...)
		flags := strings.TrimSpace(os.Getenv("GOFLAGS") + fmt.Sprintf(` -count=1 '-exec=env "GOCACHE=%s" "%s" run --quiet --track --time=%s --'`, s.cache, s.self, stamp))
		cmd.Env = append(os.Environ(), "GOFLAGS="+flags, scanStateEnv+"="+s.state)
	} else {
		args := append([]string{"run", "--quiet", "--track", "--time=" + stamp, "--"}, s.command...)
		cmd = exec.CommandContext(ctx, s.self, args...)
		cmd.Env = append(os.Environ(), "GOCACHE="+s.cache)
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

// try runs cmd and reports whether it succeeded, and what it printed. err is set
// only if it could not be run at all, or the scan was interrupted.
func (s *scanner) try(ctx context.Context, cmd *exec.Cmd) (ok bool, output string, err error) {
	var buf bytes.Buffer
	var w io.Writer = &buf
	if s.verbose {
		w = io.MultiWriter(&buf, stderr)
	}
	cmd.Stdout, cmd.Stderr = w, w
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return false, "", errors.New("interrupted")
	}
	var exit *exec.ExitError
	if runErr != nil && !errors.As(runErr, &exit) {
		return false, "", runErr
	}
	return runErr == nil, buf.String(), nil
}

// scan runs the command at the current date, to be sure that it works there, and
// then at each of dates. A failure is checked again, to be sure that the date is the
// cause, and then the day it starts is looked for. It returns how many dates failed.
func (s *scanner) scan(ctx context.Context, dates []scanDate) (failed int, err error) {
	// Before anything is blamed on a date, check that a clock can be faked at all.
	probe := exec.CommandContext(ctx, s.self, "run", "--quiet", "--track", "--time=2030-01-01T00:00:00Z", "--", s.self, "version")
	if out, err := probe.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("cannot fake the clock here: %s\n  (run faketimectl doctor to see why)", strings.TrimSpace(string(out)))
	}

	fmt.Fprintf(stdout, "%-6s %-15s ", "", "today")
	now := time.Now()
	ok, failing, out, err := s.runAt(ctx, now, nil)
	if err != nil {
		return 0, err
	}
	if ok {
		fmt.Fprintln(stdout, "works")
	} else if some, err := s.leaveOut(ctx, failing, out); err != nil {
		return 0, err
	} else if !some {
		fmt.Fprintln(stdout, "fails")
		s.show(out)
		return 0, errors.New("the command fails at today's date, so the other dates would show nothing. Check that it passes on its own first")
	}

	passes := []scanPass{{at: now}}
	var failures []scanFailure
	unsteady := 0
	for _, d := range dates {
		began := time.Now()
		ok, dirs, out, err := s.runAt(ctx, d.Time, nil)
		if err != nil {
			return failed, err
		}
		confirmed := !ok
		if !ok && !s.quick {
			if confirmed, dirs, err = s.confirm(ctx, d.Time, dirs); err != nil {
				return failed, err
			}
		}
		verdict := "ok"
		switch {
		case ok:
			passes = append(passes, scanPass{at: d.Time})
		case confirmed:
			verdict = "FAIL"
			failed++
			failures = append(failures, scanFailure{d, dirs})
		default:
			verdict = "flaky"
			unsteady++
		}
		fmt.Fprintf(stdout, "%-6s %-15s %s  %s (%.1fs)\n", verdict, d.Name, d.Time.Format("2006-01-02 15:04"), d.Why, time.Since(began).Seconds())
		if !ok {
			s.show(out)
		}
	}

	if failed > 0 && !s.quick {
		if err := s.findStarts(ctx, failures, passes); err != nil {
			return failed, err
		}
	}
	if unsteady > 0 {
		fmt.Fprintf(stdout, "\nThe failures marked flaky are not due to the date: run again, the command worked there, or failed today too.\n")
	}
	if failed == 0 {
		fmt.Fprintf(stdout, "\nNo time bombs found at %d dates.\n", len(dates))
	} else {
		fmt.Fprintf(stdout, "\nFailed at %d of %d dates.\n", failed, len(dates))
	}
	if s.left > 0 {
		fmt.Fprintf(stdout, "Not scanned: %s failing today.\n", packages(s.left))
	}
	return failed, nil
}

// show prints the end of a failing run's output, unless --verbose already did.
func (s *scanner) show(output string) {
	if s.verbose {
		return
	}
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	if n := len(lines) - scanTailLines; n > 0 {
		fmt.Fprintf(stdout, "       | ... %d more lines, shown with --verbose\n", n)
		lines = lines[n:]
	}
	for _, l := range lines {
		fmt.Fprintf(stdout, "       | %s\n", l)
	}
}
