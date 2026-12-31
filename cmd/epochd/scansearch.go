//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// scanStateEnv tells the run commands that a scan makes go start where to note which
// test binaries fail. See scanNote.
const scanStateEnv = "EPOCHD_SCAN_STATE"

// scanGoFlagsEnv tells them the user's own GOFLAGS, if set. In place of that they get the
// scan's, which make go start them.
const scanGoFlagsEnv = "EPOCHD_SCAN_GOFLAGS"

// scanNote is how one run of a test binary, in a scan of go test, talks to the scan. It
// goes through files in the directory that scanStateEnv names:
//
//	only      the package directories to test; the others are skipped
//	skip      those to skip, if there is no only
//	tests     tests to leave out: a directory, a tab, and their names with | in between
//	record    exists if the output is wanted
//	failed-N  the directory of a package that failed; N is a process id
//	passed-N  the same for one that passed
//	output-N  what the binary printed, if record exists
type scanNote struct {
	state  string // empty if this is not part of a scan
	pid    string
	skip   bool     // the scan is not interested in this package
	tests  string   // the tests to leave out
	output *os.File // where the binary's output goes, if it is recorded
}

// newScanNote is called by run before it starts its command, in the package's directory.
//
// It notes that the package failed. That is changed by done, so it also stands if the
// binary, or run itself, is killed.
func newScanNote() (*scanNote, error) {
	n := &scanNote{state: os.Getenv(scanStateEnv), pid: strconv.Itoa(os.Getpid())}
	if n.state == "" {
		return n, nil
	}
	os.Unsetenv(scanStateEnv) //nolint:errcheck // the command may run epochd too
	// It may run go as well. With the scan's GOFLAGS, that go would start one more run, which
	// cannot fake a clock in here, as the programs in here are traced already.
	if own, ok := os.LookupEnv(scanGoFlagsEnv); ok {
		os.Setenv("GOFLAGS", own)   //nolint:errcheck // it was set before
		os.Unsetenv(scanGoFlagsEnv) //nolint:errcheck
	} else {
		os.Unsetenv("GOFLAGS") //nolint:errcheck
	}
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	lines := func(name string) ([]string, bool) {
		b, err := os.ReadFile(filepath.Join(n.state, name))
		return strings.Split(string(b), "\n"), err == nil
	}
	if only, ok := lines("only"); ok {
		n.skip = !slices.Contains(only, dir)
	} else if skip, ok := lines("skip"); ok {
		n.skip = slices.Contains(skip, dir)
	}
	if n.skip {
		return n, nil
	}
	tests, _ := lines("tests")
	for _, l := range tests {
		if d, names, ok := strings.Cut(l, "\t"); ok && d == dir {
			n.tests = names
		}
	}
	if _, ok := lines("record"); ok {
		if n.output, err = os.Create(n.file("output")); err != nil {
			return nil, err
		}
	}
	return n, os.WriteFile(n.file("failed"), []byte(dir), 0o600)
}

func (n *scanNote) file(kind string) string { return filepath.Join(n.state, kind+"-"+n.pid) }

// args adds the tests to leave out to the command line of a test binary.
func (n *scanNote) args(args []string) []string {
	isTest := slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "-test.") })
	if n.tests == "" || !isTest {
		return args
	}
	const flag = "-test.skip="
	pattern := "^(" + n.tests + ")$"
	args = slices.Clone(args)
	for i, a := range args {
		if own, ok := strings.CutPrefix(a, flag); ok {
			args[i] = flag + own + "|" + pattern
			return args
		}
	}
	return slices.Insert(args, 1, flag+pattern)
}

// done is called when the command has ended.
func (n *scanNote) done(passed bool) {
	if n.state == "" {
		return
	}
	if n.output != nil {
		if _, err := n.output.Seek(0, io.SeekStart); err == nil {
			io.Copy(os.Stdout, n.output) //nolint:errcheck
		}
		n.output.Close() //nolint:errcheck
	}
	if passed {
		os.Rename(n.file("failed"), n.file("passed")) //nolint:errcheck
	}
}

// setOnly prepares the next run. It makes it skip the tests of every package not in dirs; nil runs all
// but those in s.skip. The tests in s.tests are always left out.
func (s *scanner) setOnly(dirs []string) error {
	old, _ := filepath.Glob(filepath.Join(s.state, "*"))
	for _, f := range old {
		if err := os.Remove(f); err != nil {
			return err
		}
	}
	if len(s.tests) > 0 {
		var b strings.Builder
		for dir, tests := range s.tests {
			fmt.Fprintf(&b, "%s\t%s\n", dir, strings.Join(tests, "|"))
		}
		if err := os.WriteFile(filepath.Join(s.state, "tests"), []byte(b.String()), 0o600); err != nil {
			return err
		}
	}
	if s.record {
		if err := os.WriteFile(filepath.Join(s.state, "record"), nil, 0o600); err != nil {
			return err
		}
	}
	name := "only"
	if len(dirs) == 0 {
		if name, dirs = "skip", s.skip; len(dirs) == 0 {
			return nil
		}
	}
	return os.WriteFile(filepath.Join(s.state, name), []byte(strings.Join(dirs, "\n")), 0o600)
}

// noted returns the package directories whose tests "failed" or "passed" in the last run.
func (s *scanner) noted(result string) []string {
	notes, _ := filepath.Glob(filepath.Join(s.state, result+"-*"))
	var dirs []string
	for _, n := range notes {
		if b, err := os.ReadFile(n); err == nil {
			dirs = append(dirs, string(b))
		}
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

// runAt runs the command at t, only for the packages in dirs if there are any, and
// returns the packages that failed. Those are unknown, and nil, if the command is not
// the go tool or failed for another reason than a test.
func (s *scanner) runAt(ctx context.Context, t time.Time, dirs []string) (ok bool, failed []string, output string, err error) {
	if err := s.setOnly(dirs); err != nil {
		return false, nil, "", err
	}
	ok, output, err = s.try(ctx, s.commandAt(ctx, t))
	if !ok {
		failed = s.noted("failed")
		// If go already failed today, say because a package does not build, its exit
		// status tells nothing. What counts is that every test expected to pass did.
		if want := s.passing; len(failed) == 0 && len(want) > 0 {
			if len(dirs) > 0 {
				want = dirs
			}
			passed := s.noted("passed")
			ok = !slices.ContainsFunc(want, func(d string) bool { return !slices.Contains(passed, d) })
		}
	}
	return ok, failed, output, err
}

// unbuilt matches the lines in which go test reports a package it could not test.
var unbuilt = regexp.MustCompile(`(?m)^FAIL\t(\S+) \[(?:build|setup) failed\]$`)

// failedTest matches the line for a failed test, though not for a subtest. The first
// character is how the testing package marks its own lines for go test -json.
var failedTest = regexp.MustCompile(`(?m)^\x16?--- FAIL: ([^\s/]+) \(`)

// maxLeaveOutRounds bounds how often leaveOut runs a package to find what fails in it.
const maxLeaveOutRounds = 5

// leaveOut deals with a command that failed today, printing output. If it is go test,
// the tests that failed are left out of the scan, or the whole package if that does not
// help. It reports whether anything is left to scan.
func (s *scanner) leaveOut(ctx context.Context, failed []string, output string) (bool, error) {
	passing := s.noted("passed")
	someFailed := len(failed) > 0
	s.tests = map[string][]string{}
	// Run what failed again until it passes, each time without the tests that failed the
	// time before. One that failed by chance the first time is kept that way. It takes
	// more than one round if a test ends the whole binary.
	for round := 0; round < maxLeaveOutRounds && len(failed) > 0 && !s.quick; round++ {
		s.record = true
		_, _, _, err := s.runAt(ctx, time.Now(), failed)
		s.record = false
		if err != nil {
			return false, err
		}
		passed := s.noted("passed")
		outputs := s.outputs()
		var again []string
		progress := false
		for _, d := range failed {
			switch {
			case !slices.Contains(passed, d):
				again = append(again, d)
				for _, m := range failedTest.FindAllStringSubmatch(outputs[d], -1) {
					if !slices.Contains(s.tests[d], m[1]) {
						s.tests[d] = append(s.tests[d], m[1])
						progress = true
					}
				}
			case len(s.tests[d]) > 0 && strings.Contains(outputs[d], "testing: warning: no tests to run"):
				s.skip = append(s.skip, d) // nothing else is in it
			default:
				passing = append(passing, d)
			}
		}
		failed = again
		if !progress {
			break
		}
	}
	s.skip = append(s.skip, failed...)
	for _, d := range s.skip {
		delete(s.tests, d)
	}
	if len(passing) == 0 {
		return false, nil
	}
	s.passing = passing

	var names []string
	tests := 0
	for _, d := range slices.Sorted(maps.Keys(s.tests)) {
		names = append(names, relative(d)+": "+shortList(s.tests[d]))
		tests += len(s.tests[d])
		for _, t := range s.tests[d] {
			s.leftOut = append(s.leftOut, scanLeftOut{relative(d), t, "fails today"})
		}
	}
	whole := len(s.skip)
	for _, d := range s.skip {
		names = append(names, relative(d)+" (the whole package)")
		s.leftOut = append(s.leftOut, scanLeftOut{relative(d), "", "fails today"})
	}
	for _, m := range unbuilt.FindAllStringSubmatch(output, -1) {
		names = append(names, m[1]+" (does not build)")
		s.leftOut = append(s.leftOut, scanLeftOut{m[1], "", "does not build"})
		whole++
	}
	if len(names) == 0 && someFailed {
		fmt.Fprintln(s.out, "works, but not every time")
		return true, nil
	}
	if len(names) == 0 {
		// Every test that ran passed, and nothing that go printed says what did not run.
		fmt.Fprintln(s.out, "fails, though every test that ran passed. Only those are scanned.")
		s.show(output)
		s.left = "part of the command"
		s.leftOut = append(s.leftOut, scanLeftOut{"", "", "the command fails today, though every test that ran passed"})
		return true, nil
	}
	var left []string
	if tests > 0 {
		left = append(left, count(tests, "test"))
	}
	if whole > 0 {
		left = append(left, count(whole, "package"))
	}
	s.left = strings.Join(left, " and ")
	fmt.Fprintf(s.out, "fails in part. Left out of the scan:\n")
	for _, n := range names {
		fmt.Fprintf(s.out, "%-24s%s\n", "", n)
	}
	return true, nil
}

// outputs returns what the test binaries of the last run printed, by package directory.
func (s *scanner) outputs() map[string]string {
	out := map[string]string{}
	files, _ := filepath.Glob(filepath.Join(s.state, "output-*"))
	for _, f := range files {
		id := strings.TrimPrefix(filepath.Base(f), "output-")
		dir, err := os.ReadFile(filepath.Join(s.state, "failed-"+id))
		if err != nil {
			if dir, err = os.ReadFile(filepath.Join(s.state, "passed-"+id)); err != nil {
				continue
			}
		}
		if b, err := os.ReadFile(f); err == nil {
			out[string(dir)] = string(b)
		}
	}
	return out
}

// shortList joins names, and leaves some out if there are many.
func shortList(names []string) string {
	const most = 6
	if len(names) <= most {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:most-1], ", "), len(names)-most+1)
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}

// confirm runs a command that failed at t again, at t and at today's date. The date is
// only to blame if it fails there and works here. It returns the packages this holds
// for, nil if they are unknown.
func (s *scanner) confirm(ctx context.Context, t time.Time, dirs []string) (confirmed bool, bad []string, tests []scanFailed, err error) {
	s.record = true // for the names of the tests
	ok, bad, _, err := s.runAt(ctx, t, dirs)
	s.record = false
	if err != nil || ok {
		return false, nil, nil, err
	}
	tests = failedIn(s.outputs(), bad)
	ok, today, _, err := s.runAt(ctx, time.Now(), bad)
	if err != nil {
		return false, nil, nil, err
	}
	if ok {
		return true, bad, tests, nil
	}
	if len(today) == 0 {
		return false, nil, nil, nil
	}
	bad = slices.DeleteFunc(bad, func(d string) bool { return slices.Contains(today, d) })
	tests = slices.DeleteFunc(tests, func(t scanFailed) bool { return slices.Contains(today, t.dir) })
	return len(bad) > 0, bad, tests, nil
}

// scanFailure is a date the command fails at, and the packages to blame, if known.
type scanFailure struct {
	date  scanDate
	dirs  []string
	tests []scanFailed // if known
}

// without returns f without the packages in dirs, and their tests.
func (f scanFailure) without(dirs []string) scanFailure {
	f.dirs = slices.DeleteFunc(slices.Clone(f.dirs), func(d string) bool { return slices.Contains(dirs, d) })
	f.tests = slices.DeleteFunc(slices.Clone(f.tests), func(t scanFailed) bool { return slices.Contains(dirs, t.dir) })
	return f
}

// scanPass is a time the command works at: all of it, or only the packages in dirs.
type scanPass struct {
	at   time.Time
	dirs []string
}

// covers reports whether the packages in all include those in dirs. None means unknown,
// so it stands for everything.
func covers(all, dirs []string) bool {
	if len(all) == 0 {
		return true
	}
	return len(dirs) > 0 && !slices.ContainsFunc(dirs, func(d string) bool { return !slices.Contains(all, d) })
}

// scanStart is when a failure starts: the last time found to work, and the first to fail.
type scanStart struct {
	works, fails time.Time
	worksAgain   bool // a day later
	dirs         []string
	tests        []scanFailed // that fail on the first day, if known
}

var errUnsteady = errors.New("the command does not give the same result twice at the same date")

// findStart looks for the day on which the command starts to fail, between works and
// fails, by halving the days in between.
//
// If it changes its mind several times in between, this finds one of the changes.
func (s *scanner) findStart(ctx context.Context, works, fails time.Time, dirs []string) (scanStart, error) {
	day := func(k int) time.Time { return fails.AddDate(0, 0, -k) }
	// It fails on day(bad), and works on day(good), or at works if that is good == n.
	bad, n := 0, 1
	for day(n).After(works) {
		n++
	}
	good := n
	at := func(k int) time.Time {
		if k == n {
			return works
		}
		return day(k)
	}
	for good-bad > 1 {
		mid := bad + (good-bad)/2
		ok, _, _, err := s.runAt(ctx, day(mid), dirs)
		if err != nil {
			return scanStart{}, err
		}
		if ok {
			good = mid
		} else {
			bad = mid
		}
	}
	found := scanStart{works: at(good), fails: at(bad), dirs: dirs}

	// One wrong answer on the way leads to a wrong day, so check the result.
	for _, c := range []struct {
		at   time.Time
		want bool
	}{{found.works, true}, {found.fails, false}} {
		s.record = !c.want // for the names of the tests
		ok, failed, _, err := s.runAt(ctx, c.at, dirs)
		s.record = false
		if err != nil {
			return scanStart{}, err
		}
		if ok != c.want {
			return scanStart{}, errUnsteady
		}
		if !ok && len(failed) > 0 {
			found.dirs = failed // the others start later
			found.tests = failedIn(s.outputs(), failed)
		}
	}
	var err error
	found.worksAgain, _, _, err = s.runAt(ctx, found.fails.AddDate(0, 0, 1), found.dirs)
	return found, err
}

// findStarts finds out when each failure starts, and prints it. It returns how many
// start by s.limit. One whose start is not found counts, as it may be soon.
func (s *scanner) findStarts(ctx context.Context, failures []scanFailure, passes []scanPass) (near int, err error) {
	slices.SortStableFunc(failures, func(a, b scanFailure) int { return a.date.Time.Compare(b.date.Time) })
	failures = slices.Clone(failures) // it grows below, which must not change the caller's
	fmt.Fprintf(s.out, "\nLooking for the day it starts to fail:\n")
	var found []scanStart
	// Grows as packages turn out to start failing later than others.
	for i := 0; i < len(failures); i++ {
		f := failures[i]
		fmt.Fprintf(s.out, "  %-15s ", f.date.Name) // first, as the rest takes a while
		f, since := unexplained(f, found, passes)
		if len(since) > 0 && len(f.dirs) == 0 {
			fmt.Fprintf(s.out, "still fails since %s\n", strings.Join(since, " and "))
			continue
		}
		works := lastPass(passes, f)
		if works.IsZero() {
			fmt.Fprintf(s.out, "it is in the past, so there is no earlier day to compare with\n")
			near++
			s.findings = append(s.findings, scanFinding{fails: f.date.Time, dirs: f.dirs, tests: f.tests, note: "with no earlier day to compare with"})
			continue
		}
		start, err := s.findStart(ctx, works, f.date.Time, f.dirs)
		if errors.Is(err, errUnsteady) {
			fmt.Fprintf(s.out, "not found: %v\n", err)
			near++
			s.findings = append(s.findings, scanFinding{fails: f.date.Time, dirs: f.dirs, tests: f.tests, note: "or earlier: the result changes from run to run"})
			continue
		}
		if err != nil {
			fmt.Fprintln(s.out)
			return near, err
		}
		found = append(found, start)
		passes = append(passes, scanPass{start.works, start.dirs})
		const layout = "2006-01-02 15:04"
		more := ""
		if start.worksAgain {
			passes = append(passes, scanPass{start.fails.AddDate(0, 0, 1), start.dirs})
			more = ", and works again a day later"
		}
		if s.late(start.fails) {
			more += " (later than --within)"
		} else {
			near++
		}
		s.findings = append(s.findings, scanFinding{
			fails: start.fails, works: start.works, once: start.worksAgain, late: s.late(start.fails), dirs: start.dirs, tests: start.tests,
		})
		fmt.Fprintf(s.out, "works at %s, fails at %s%s\n", start.works.Format(layout), start.fails.Format(layout), more)
		for _, d := range start.dirs {
			fmt.Fprintf(s.out, "  %-15s   in %s\n", "", relative(d))
		}
		if later := f.without(start.dirs); len(later.dirs) > 0 {
			failures = slices.Insert(failures, i+1, later)
		}
	}
	return near, nil
}

// lastPass returns the last time before f at which its packages work, or zero.
func lastPass(passes []scanPass, f scanFailure) (works time.Time) {
	for _, p := range passes {
		if covers(p.dirs, f.dirs) && p.at.Before(f.date.Time) && p.at.After(works) {
			works = p.at
		}
	}
	return works
}

// unexplained returns f without the packages that have failed since one of the starts in
// found, and the days of those starts. If that leaves no packages, there is nothing to look
// for.
func unexplained(f scanFailure, found []scanStart, passes []scanPass) (rest scanFailure, since []string) {
	// One at a time, as they may have started to fail on different days. If they are not
	// known, this goes round once, for all that the command runs.
	each := [][]string{nil}
	if len(f.dirs) > 0 {
		each = slices.Collect(slices.Chunk(f.dirs, 1))
	}
	rest = f
	for _, dirs := range each {
		works := lastPass(passes, scanFailure{date: f.date, dirs: dirs})
		k := slices.IndexFunc(found, func(e scanStart) bool {
			return !e.worksAgain && !e.fails.Before(works) && !e.fails.After(f.date.Time) && covers(e.dirs, dirs)
		})
		if k < 0 {
			continue
		}
		rest = rest.without(dirs)
		if day := found[k].fails.Format("2 January 2006"); !slices.Contains(since, day) {
			since = append(since, day)
		}
	}
	return rest, since
}

// late reports whether t is too far away to fail the scan.
func (s *scanner) late(t time.Time) bool { return !s.limit.IsZero() && t.After(s.limit) }

// relative shortens a directory below the current one.
func relative(dir string) string {
	if wd, err := os.Getwd(); err == nil {
		if r, err := filepath.Rel(wd, dir); err == nil && r != ".." && !strings.HasPrefix(r, "../") {
			if r == "." {
				return r
			}
			return "./" + r
		}
	}
	return dir
}
