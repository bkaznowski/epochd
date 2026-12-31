//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// scanTailLines is how long an output may be to be shown as it is without --verbose.
const scanTailLines = 30

// scanWaitDelay is how long a run may take to end after it is told to stop, or, once the
// command has ended, for what it left behind to close its output; tests shorten it.
var scanWaitDelay = 10 * time.Second

// scanSelf is the epochd binary a scan starts for each run; tests replace it.
var scanSelf = os.Executable

func cmdScan(args []string) error {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	only := fs.String("only", "", "comma-separated `names` of built-in dates to use (see --list)")
	list := fs.Bool("list", false, "print the dates and exit")
	verbose := fs.Bool("verbose", false, "show the command's output as it runs")
	quick := fs.Bool("quick", false, "run once per date: do not check failures again, or look for the day they start")
	within := fs.String("within", "", "only exit with an error for failures that start within this `time` from now, such as 2y, 18m or 90d (years, months, days)")
	asJSON := fs.Bool("json", false, "print the result as JSON when the scan ends; the usual report goes to standard error")
	junit := fs.String("junitxml", "", "also write the result to this `file`, in the JUnit XML format that CI systems read")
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
	var limit time.Time
	if *within != "" {
		if *quick {
			return errors.New("scan: --within needs the day a failure starts, which --quick does not look for")
		}
		if limit, err = parseWithin(*within, now); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
	}
	if *list {
		if *asJSON || *junit != "" {
			return errors.New("scan: --list runs nothing, so it cannot be combined with --json or --junitxml")
		}
		for _, d := range dates {
			fmt.Fprintf(stdout, "%-15s %s  %s\n", d.Name, d.Time.Format("2006-01-02 15:04"), d.Why)
		}
		return nil
	}

	command := fs.Args()
	if len(command) == 0 {
		return fmt.Errorf("scan: a command is required\nusage: epochd scan [--only=NAMES] [--at=DATE]... [--within=TIME] [--quick] [--verbose] [--json] [--junitxml=FILE] [--] COMMAND [ARGS]")
	}
	self, err := scanSelf()
	if err != nil {
		return fmt.Errorf("scan: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	github := os.Getenv(scanGitHubEnv)
	os.Unsetenv(scanGitHubEnv) //nolint:errcheck // not for the command

	s := &scanner{self: self, command: command, verbose: *verbose, quick: *quick, limit: limit, now: now, out: stdout}
	if *asJSON {
		s.out = stderr
	}
	var junitFile *os.File
	if *junit != "" {
		// Now, as a scan takes long. If it fails, the result of an earlier one is gone too.
		if junitFile, err = os.Create(*junit); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
		defer junitFile.Close() //nolint:errcheck // closed below if it matters
	}
	if err := s.prepare(); err != nil {
		return fmt.Errorf("scan: %w", err)
	}
	defer s.cleanup()

	failed, err := s.scan(ctx, dates)
	if err != nil {
		return fmt.Errorf("scan: %w", err)
	}
	if github != "" {
		if err := s.writeGitHub(github); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
	}
	if junitFile != nil {
		if err := errors.Join(s.writeJUnit(junitFile), junitFile.Close()); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
	}
	if *asJSON {
		if err := s.writeJSON(stdout, failed > 0); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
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
	limit   time.Time // failures that start later do not fail the scan; zero for no limit
	out     io.Writer // for the report

	goTool  bool   // the command is the go tool, so only what it runs is faked
	goFlags string // the user's GOFLAGS, if goTool
	dir     string // holds the two below
	cache   string // a throwaway GOCACHE for whatever runs on the fake clock
	state   string // where go's test binaries are noted; see scanNote

	// Set if go test fails today, to scan the rest. See leaveOut.
	passing []string            // the package directories to scan
	skip    []string            // those left out as a whole
	tests   map[string][]string // the tests to leave out of the others
	left    string              // how much is left out, in words
	leftOut []scanLeftOut       // what is left out
	record  string              // if set, keep the output of the test binaries of the next run; see scanNote

	// What is known so far. See scansearch.go.
	passes []scanPass
	bombs  []scanFailed // the tests that fail because of the date
	flaky  []scanFailed // those that fail by chance
	worked []scanPass   // when each of bombs was seen to work

	// What to tell at the end. See scanresult.go.
	now      time.Time
	checked  []scanChecked
	findings []scanFinding
	printed  string // by a command that failed at a date, if its tests are not known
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
		var err error
		if s.goFlags, err = goFlags(s.command[0]); err != nil {
			return err
		}
		for _, a := range append(strings.Fields(s.goFlags), s.command...) {
			a = strings.Trim(a, `"'`)
			if a == "-args" || a == "--args" {
				break // the rest is for the test binary
			}
			if name, _, _ := strings.Cut(a, "="); name == "-exec" || name == "--exec" {
				return errors.New("scan uses go's -exec flag itself, so it cannot be combined with another one")
			}
		}
		for _, path := range []string{s.self, os.TempDir()} {
			if strings.ContainsAny(path, `"'`) {
				return fmt.Errorf("the paths of epochd and of the temporary directory must not contain quotes: %s", path)
			}
		}
		s.goTool = true
	case "gradle", "gradlew":
		if err := checkGradle(s.command); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp("", "epochd-scan-")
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

// isGoTest reports whether the command is go test, or gotestsum, which runs that.
func (s *scanner) isGoTest() bool {
	return s.goTool && (filepath.Base(s.command[0]) != "go" || slices.Contains(s.command, "test"))
}

// goFlags returns the GOFLAGS that command, go or gotestsum, uses. It asks go, as they may
// be set with go env -w, and those are ignored once a scan sets the variable.
func goFlags(command string) (string, error) {
	if filepath.Base(command) != "go" {
		command = "go"
	}
	out, err := exec.Command(command, "env", "GOFLAGS").Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(exit.Stderr))
		}
		return "", fmt.Errorf("cannot read GOFLAGS: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// checkGradle refuses a gradle command that would pass at any date: by default, gradle
// runs the tests from a daemon that is already there, on real time, and does not run
// those again that passed before.
func checkGradle(command []string) error {
	daemon, again := true, false
	for _, a := range command[1:] {
		switch task := a[strings.LastIndex(a, ":")+1:]; {
		case a == "--no-daemon":
			daemon = false
		case a == "--rerun", a == "--rerun-tasks", strings.HasPrefix(task, "cleanTest"), task == "clean":
			again = true
		}
	}
	if daemon || !again {
		return errors.New("gradle runs tests in a background process on real time, and reuses earlier passes, so a scan would find nothing. " +
			"Turn both off, for example: gradle --no-daemon test --rerun")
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
	stamp := t.Format(time.RFC3339Nano)
	// Say that the cache was cleaned at t. Otherwise the first go to run there cleans it,
	// and deletes what others running at the same time have just written.
	os.WriteFile(filepath.Join(s.cache, "trim.txt"), strconv.AppendInt(nil, t.Unix(), 10), 0o600) //nolint:errcheck // at worst it is cleaned
	// Say that every test result there has expired, as go clean -testcache does. Otherwise a
	// go test in a script passes at each date because it passed at the one before. This way
	// works whatever flags the script sets.
	os.WriteFile(filepath.Join(s.cache, "testexpire.txt"), fmt.Appendln(nil, math.MaxInt64), 0o600) //nolint:errcheck // cachedTest notices
	var cmd *exec.Cmd
	if s.goTool {
		cmd = exec.CommandContext(ctx, s.command[0], s.command[1:]...)
		flags := strings.TrimSpace(s.goFlags + fmt.Sprintf(` -count=1 '-exec=env "GOCACHE=%s" "%s" run --quiet --track --time=%s --'`, s.cache, s.self, stamp))
		cmd.Env = append(os.Environ(), "GOFLAGS="+flags, scanStateEnv+"="+s.state)
		if own, ok := os.LookupEnv("GOFLAGS"); ok {
			cmd.Env = append(cmd.Env, scanGoFlagsEnv+"="+own)
		}
	} else {
		args := append([]string{"run", "--quiet", "--track", "--time=" + stamp, "--"}, s.command...)
		cmd = exec.CommandContext(ctx, s.self, args...)
		cmd.Env = append(os.Environ(), "GOCACHE="+s.cache)
	}
	cmd.Cancel = func() error { return stopTree(cmd.Process, s.self) }
	cmd.WaitDelay = scanWaitDelay
	return cmd
}

// cachedTest matches the line of a package that go test did not run, as it passed before.
var cachedTest = regexp.MustCompile(`(?m)^ok  \t\S+\t\(cached\)`)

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
	if errors.Is(runErr, exec.ErrWaitDelay) {
		runErr = nil // it succeeded, but left something running that holds its output
	}
	var exit *exec.ExitError
	if runErr != nil && !errors.As(runErr, &exit) {
		return false, "", runErr
	}
	output = plainText(buf.String())
	if cachedTest.MatchString(output) {
		return false, "", errors.New("go test reused an earlier pass, so a scan would find nothing. " +
			"This happens if the command sets its own GOCACHE. Add -count=1 to its go test")
	}
	return runErr == nil, output, nil
}

// scan runs the command at the current date, to be sure that it works there, and
// then at each of dates. A failure is checked again, to be sure that the date is the
// cause, and then the day it starts is looked for. It returns how many findings there
// are, without those that start after s.limit.
func (s *scanner) scan(ctx context.Context, dates []scanDate) (bad int, err error) {
	// Before anything is blamed on a date, check that a clock can be faked at all.
	probe := exec.CommandContext(ctx, s.self, "run", "--quiet", "--track", "--time=2030-01-01T00:00:00Z", "--", s.self, "version")
	if out, err := probe.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("cannot fake the clock here: %s\n  (run epochd doctor to see why)", strings.TrimSpace(string(out)))
	}

	fmt.Fprintf(s.out, "%-6s %-15s ", "", "today")
	now := time.Now()
	r, err := s.runAt(ctx, now, nil)
	if err != nil {
		return 0, err
	}
	ok, out, failing := r.ok, r.output, dirsOf(r.failed)
	if s.isGoTest() && (ok && len(r.passed) == 0 || len(failing) == 0 && ranNoTest(out)) {
		fmt.Fprintln(s.out, "runs no tests")
		s.show(out)
		return 0, errors.New("the command runs no tests, so a scan would find nothing. Check its packages, its -run and its -tags")
	}
	if ok {
		fmt.Fprintln(s.out, "works")
	} else if some, err := s.leaveOut(ctx, failing, out); err != nil {
		return 0, err
	} else if !some {
		fmt.Fprintln(s.out, "fails")
		s.show(out)
		return 0, errors.New("the command fails at today's date, so the other dates would show nothing. Check that it passes on its own first")
	}

	s.passes = []scanPass{{at: now}}
	var failures []scanFailure
	failed, unsteady := 0, 0
	for _, d := range dates {
		began := time.Now()
		if s.quick {
			s.record = "plain" // it is shown, so without marks. If not quick, confirm needs a record.
		}
		r, err := s.runAt(ctx, d.Time, nil)
		s.record = ""
		if err != nil {
			return 0, err
		}
		ok, out, tests := r.ok, r.output, r.failed
		if !ok && !s.quick {
			again, err := s.recordAt(ctx, d.Time, dirsOf(tests))
			if err != nil {
				return 0, err
			}
			if tests, err = s.confirm(ctx, d.Time, again, false); err != nil {
				return 0, err
			}
		}
		verdict := "ok"
		switch {
		case ok:
			s.passes = append(s.passes, scanPass{at: d.Time})
		case len(tests) > 0:
			verdict = "FAIL"
			failed++
			if s.printed == "" && !slices.ContainsFunc(tests, func(t scanFailed) bool { return t.name != "" }) {
				s.printed = out
			}
			failures = append(failures, scanFailure{d, failsAt(d.Time, r.took), tests})
		default:
			verdict = "flaky"
			unsteady++
		}
		s.checked = append(s.checked, scanChecked{d, verdict, time.Since(began)})
		fmt.Fprintf(s.out, "%-6s %-15s %s  %s (%.1fs)\n", verdict, d.Name, d.Time.Format("2006-01-02 15:04"), d.Why, time.Since(began).Seconds())
		if !ok {
			s.show(out)
		}
	}

	if failed > 0 && !s.quick {
		if err := s.findStarts(ctx, failures); err != nil {
			return 0, err
		}
		s.addHidden(failures)
	} else {
		for _, f := range failures {
			quick := finding(f.fails, f.tests)
			quick.note = "--quick does not look for the first day"
			s.findings = append(s.findings, quick)
		}
	}
	s.sortFindings()
	for _, f := range s.findings {
		if !f.late {
			bad++
		}
	}
	if unsteady > 0 {
		fmt.Fprintf(s.out, "\nThe failures marked flaky are not due to the date: run again, the command worked there, or failed today too.\n")
	}
	switch {
	case failed == 0:
		fmt.Fprintf(s.out, "\nNo time bombs found at %d dates.\n", len(dates))
	case bad == 0:
		fmt.Fprintf(s.out, "\nFailed at %d of %d dates, but not before %s, so this is no error.\n", failed, len(dates), s.limit.Format("2 January 2006"))
	default:
		fmt.Fprintf(s.out, "\nFailed at %d of %d dates.\n", failed, len(dates))
	}
	if s.left != "" {
		fmt.Fprintf(s.out, "Not scanned: %s failing today.\n", s.left)
	}
	s.printFindings()
	return bad, nil
}

// show prints what matters of a failing run's output, unless --verbose already printed
// it all.
func (s *scanner) show(output string) {
	if s.verbose {
		return
	}
	for _, l := range digest(strings.Split(strings.TrimRight(output, "\n"), "\n")) {
		fmt.Fprintf(s.out, "       | %s\n", l)
	}
}

// failureLine matches the lines of go test's output that a failure starts with.
var failureLine = regexp.MustCompile(`^\s*\x16?(?:--- FAIL: |panic: |fatal error: |FAIL\t)|^\S.*--- FAIL: \S+ \(\d+\.\d\ds\)$`)

// testNameLine matches the one with a failed test's name, though not a subtest's.
var testNameLine = regexp.MustCompile(`^(?:\x16?|\S.*)--- FAIL: (\S+)`)

// digest shortens a long output. Of go test's, it keeps each failure and the lines
// after it, wherever they are; of any other, the end.
func digest(lines []string) []string {
	if len(lines) <= scanTailLines {
		return lines
	}
	const (
		perFailure = 12 // lines
		most       = 80 // in all
	)
	var out, unshown []string
	kept, next := 0, 0 // next is the first line not dealt with
	gap := func(to int) {
		if n := to - next; n > 0 {
			out = append(out, fmt.Sprintf("... %d more lines, shown with --verbose", n))
		}
	}
	for i := 0; i < len(lines); i++ {
		if !failureLine.MatchString(lines[i]) {
			continue
		}
		if kept >= most {
			if m := testNameLine.FindStringSubmatch(lines[i]); m != nil {
				unshown = append(unshown, m[1])
			}
			continue
		}
		end := i + 1
		for end < len(lines) && end < i+perFailure && !failureLine.MatchString(lines[end]) {
			end++
		}
		gap(i)
		out = append(out, lines[i:end]...)
		kept += end - i
		next = end
		i = end - 1
	}
	if kept == 0 {
		next = 0
		gap(len(lines) - scanTailLines)
		return append(out, lines[len(lines)-scanTailLines:]...)
	}
	gap(len(lines))
	if len(unshown) > 0 {
		out = append(out, "also failed: "+strings.Join(unshown, ", "))
	}
	return out
}
