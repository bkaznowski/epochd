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
//	record    exists if the output is wanted, and holds "marks" if with marks; see withMarks
//	failed-N  the directory of a package that failed; N is a process id
//	passed-N  the same for one that passed
//	output-N  what the binary printed, if record exists
type scanNote struct {
	state  string // empty if this is not part of a scan
	pid    string
	skip   bool     // the scan is not interested in this package
	tests  string   // the tests to leave out
	output *os.File // where the binary's output goes, if it is recorded
	marks  bool     // with marks
	asked  string   // what the user has set the binary's -test.v to, if with marks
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
	if record, ok := lines("record"); ok {
		n.marks = record[0] == "marks"
		if n.output, err = os.Create(n.file("output")); err != nil {
			return nil, err
		}
	}
	return n, os.WriteFile(n.file("failed"), []byte(dir), 0o600)
}

func (n *scanNote) file(kind string) string { return filepath.Join(n.state, kind+"-"+n.pid) }

// args changes the command line of a test binary for the scan.
func (n *scanNote) args(args []string) []string {
	isTest := slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "-test.") })
	n.marks = n.marks && isTest && canMark(args[0])
	if n.marks {
		args, n.asked = withMarks(args)
	}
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
		if _, err := n.output.Seek(0, io.SeekStart); err != nil {
			fmt.Fprintln(stderr, "epochd: cannot show the output:", err)
		} else if n.marks && n.asked != "test2json" {
			b, _ := io.ReadAll(n.output)
			io.WriteString(os.Stdout, readableOutput(string(b), n.asked == "true")) //nolint:errcheck
		} else {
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
	if s.record != "" {
		if err := os.WriteFile(filepath.Join(s.state, "record"), []byte(s.record), 0o600); err != nil {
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

// runAt runs the command at t, only for the packages in dirs if there are any.
func (s *scanner) runAt(ctx context.Context, t time.Time, dirs []string) (r scanRun, err error) {
	if err := s.setOnly(dirs); err != nil {
		return r, err
	}
	began := time.Now()
	r.ok, r.output, err = s.try(ctx, s.commandAt(ctx, t))
	r.took, r.only = time.Since(began), dirs
	if err != nil {
		return r, err
	}
	r.passed = s.noted("passed")
	if !r.ok {
		failed := s.noted("failed")
		if len(failed) == 0 {
			// If go already failed today, say because a package does not build, its exit
			// status tells nothing. What counts is that every test expected to pass did.
			want := dirs
			if len(want) == 0 {
				want = s.passing
			}
			for _, d := range want {
				if !slices.Contains(r.passed, d) {
					failed = append(failed, d)
				}
			}
			r.ok = len(want) > 0 && len(failed) == 0
		}
		if len(failed) == 0 && !r.ok {
			r.failed = []scanFailed{{}}
		}
		outputs := s.outputs()
		r.outputs = map[string]testOutput{}
		for d, o := range outputs {
			r.outputs[d] = readOutput(o)
		}
		for _, d := range failed {
			tests := failedIn(outputs, []string{d})
			if len(tests) == 0 {
				tests = []scanFailed{{dir: d, why: crashIn(outputs[d])}}
			}
			r.failed = append(r.failed, tests...)
		}
	}
	for _, b := range s.bombs {
		if r.works(b) {
			s.worked = append(s.worked, scanPass{t, []scanFailed{b}})
		}
	}
	return r, nil
}

// recordAt is runAt with the names of the tests that fail, and of those that work.
func (s *scanner) recordAt(ctx context.Context, t time.Time, dirs []string) (scanRun, error) {
	s.record = "marks"
	defer func() { s.record = "" }()
	return s.runAt(ctx, t, dirs)
}

// unbuilt matches the lines in which go test reports a package it could not test.
var unbuilt = regexp.MustCompile(`(?m)^FAIL\t(\S+) \[(?:build|setup) failed\]$`)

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
		r, err := s.recordAt(ctx, time.Now(), failed)
		if err != nil {
			return false, err
		}
		outputs := s.outputs()
		var again []string
		progress := false
		for _, d := range failed {
			switch {
			case !slices.Contains(r.passed, d):
				again = append(again, d)
				for _, t := range failedIn(outputs, []string{d}) {
					if !slices.Contains(s.tests[d], t.name) {
						s.tests[d] = append(s.tests[d], t.name)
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

// outputs returns what the test binaries of the last run printed, by package directory. That
// is more than one for a package if gotestsum runs failed tests again.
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
			out[string(dir)] += string(b)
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

const (
	// sureFailures is how often a test has to fail at a date, if it could also be another
	// one that is to blame.
	sureFailures = 3
	// maxConfirmRuns bounds how often confirm runs the command at that date.
	maxConfirmRuns = 5
)

// confirm returns the failures at t that are due to the date. r is a run there in which
// something failed. The date is to blame for a test that keeps failing there and works today.
//
// Each test is judged on its own, as one that fails by chance can be in the same package as
// one that fails because of the date. searching says that the command is not known to fail at
// t for certain, and that tests in s.flaky are not worth a look.
func (s *scanner) confirm(ctx context.Context, t time.Time, r scanRun, searching bool) (bad []scanFailed, err error) {
	var suspects, works []scanFailed
	failures := map[scanFailed]int{} // without the reason
	for run := 1; ; run++ {
		for _, f := range r.failed {
			if searching && hasTest(s.flaky, f) {
				continue
			}
			if !hasTest(suspects, f) {
				suspects = append(suspects, f)
			}
			failures[scanFailed{dir: f.dir, name: f.name}]++
		}
		for _, f := range suspects {
			if r.works(f) && !hasTest(works, f) {
				works = append(works, f)
			}
		}
		bad = withoutTests(suspects, works)
		inDir := map[string]int{}
		for _, f := range bad {
			inDir[f.dir]++
		}
		var unsure []scanFailed
		for _, f := range bad {
			// The package has failed there before. If only one test can be the cause, that
			// makes two failures.
			alone := !searching && inDir[f.dir] == 1 && !r.cutShort(f.dir)
			if !alone && failures[scanFailed{dir: f.dir, name: f.name}] < sureFailures {
				unsure = append(unsure, f)
			}
		}
		if len(unsure) == 0 || run == maxConfirmRuns {
			break
		}
		if r, err = s.recordAt(ctx, t, dirsOf(unsure)); err != nil {
			return nil, err
		}
	}
	s.addFlaky(works)
	if len(bad) == 0 {
		return nil, nil
	}
	if r, err = s.recordAt(ctx, time.Now(), dirsOf(bad)); err != nil {
		return nil, err
	}
	// One that did not get its turn worked when the scan began.
	s.addFlaky(r.failed)
	bad = withoutTests(bad, r.failed)
	s.flaky = withoutTests(s.flaky, bad)
	s.bombs = append(s.bombs, withoutTests(bad, s.bombs)...)
	return bad, nil
}

// addFlaky notes tests that failed, but not because of the date. One that is known to fail
// because of it can do so by chance as well, and stays a time bomb.
func (s *scanner) addFlaky(tests []scanFailed) {
	s.flaky = append(s.flaky, withoutTests(tests, slices.Concat(s.flaky, s.bombs))...)
}

// scanFailure is a date the command fails at, and the tests to blame.
type scanFailure struct {
	date  scanDate
	fails time.Time // that date, or the day after if the command was still running then
	tests []scanFailed
}

// failsAt returns when a run that started at t and took so long failed, to the day. Its
// clock may have started later, but that it fails by the end of the run is always true.
func failsAt(t time.Time, took time.Duration) time.Time {
	if end := t.Add(took); end.Format(time.DateOnly) != t.Format(time.DateOnly) {
		return end
	}
	return t
}

// without returns f without the packages in dirs.
func (f scanFailure) without(dirs []string) scanFailure {
	f.tests = slices.DeleteFunc(slices.Clone(f.tests), func(t scanFailed) bool { return slices.Contains(dirs, t.dir) })
	return f
}

// scanPass is a time at which tests work: all of the command, or only those given. One
// without a name stands for its whole package.
type scanPass struct {
	at    time.Time
	tests []scanFailed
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
	worksAgain   bool         // a day later
	tests        []scanFailed // that fail on the first day
}

var errUnsteady = errors.New("the command does not give the same result twice at the same date")

// maxJudgeRuns bounds how often badAt runs the command to see how each test does.
const maxJudgeRuns = 3

// badAt returns the time bombs that fail at t, in the packages of tests, and the run that
// shows it. A failure that is not known yet is confirmed first, as it may be chance.
func (s *scanner) badAt(ctx context.Context, t time.Time, tests []scanFailed) (bad []scanFailed, r scanRun, err error) {
	for range maxJudgeRuns {
		if r, err = s.recordAt(ctx, t, dirsOf(tests)); err != nil || r.ok {
			return nil, r, err
		}
		bad = slices.DeleteFunc(slices.Clone(r.failed), func(f scanFailed) bool { return !hasTest(s.bombs, f) })
		if len(bad) == 0 && len(withoutTests(r.failed, s.flaky)) > 0 {
			if bad, err = s.confirm(ctx, t, r, true); err != nil {
				return nil, r, err
			}
		}
		// Those that failed by chance may have kept the others from running.
		if len(bad) > 0 || !slices.ContainsFunc(tests, func(t scanFailed) bool { return !r.works(t) || r.cutShort(t.dir) }) {
			return bad, r, nil
		}
	}
	return nil, r, errUnsteady
}

// findStart looks for the day on which one of the tests starts to fail, between works, when
// all work, and fails, when all fail.
//
// A test found to work and to fail at the same date has misled the search, so it starts
// again without that one.
func (s *scanner) findStart(ctx context.Context, works, fails time.Time, tests []scanFailed) (scanStart, error) {
	for {
		tests = withoutTests(tests, s.flaky)
		if len(tests) == 0 {
			return scanStart{}, errUnsteady
		}
		found, wrong, err := s.tryFindStart(ctx, works, fails, tests)
		if err != nil || len(wrong) == 0 {
			return found, err
		}
		s.bombs = withoutTests(s.bombs, wrong)
		s.addFlaky(wrong)
	}
}

// tryFindStart does so by halving the days in between. wrong are the tests that misled it.
//
// If a test changes its mind several times in between, this finds one of the changes.
func (s *scanner) tryFindStart(ctx context.Context, works, fails time.Time, tests []scanFailed) (found scanStart, wrong []scanFailed, err error) {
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
	failing := tests // on day(bad)
	for good-bad > 1 {
		mid := bad + (good-bad)/2
		f, _, err := s.badAt(ctx, day(mid), tests)
		if err != nil {
			return found, nil, err
		}
		if len(f) == 0 {
			good = mid
		} else {
			bad, failing = mid, f
		}
	}
	found = scanStart{works: at(good), fails: at(bad)}

	// One wrong answer on the way leads to a wrong day, so check the result.
	if wrong, _, err = s.badAt(ctx, found.works, tests); err != nil || len(wrong) > 0 {
		return found, wrong, err
	}
	again, r, err := s.badAt(ctx, found.fails, tests)
	if err != nil {
		return found, nil, err
	}
	both := func(a, b []scanFailed) []scanFailed { return withoutTests(a, withoutTests(a, b)) }
	if found.tests = both(again, failing); len(found.tests) == 0 {
		if len(again) == 0 {
			return found, failing, nil
		}
		// They are other tests than before. That is a contradiction if those of before work
		// now, but not if it is chance which one ends the binary first.
		if worked := slices.DeleteFunc(slices.Clone(failing), func(t scanFailed) bool { return !r.works(t) }); len(worked) > 0 {
			return found, worked, nil
		}
		found.tests = again
	}
	// Those that are not in found.tests start later.

	// A run just before midnight may have failed because of the next day.
	if !failsAt(found.fails, r.took).Equal(found.fails) {
		y, m, d := found.fails.Date()
		noon := time.Date(y, m, d, 12, 0, 0, 0, found.fails.Location())
		var before []scanFailed
		if noon.After(found.works) {
			if before, _, err = s.badAt(ctx, noon, tests); err != nil {
				return found, nil, err
			}
		} else {
			noon = found.works
		}
		if len(before) == 0 {
			next := time.Date(y, m, d+1, 12, 0, 0, 0, found.fails.Location())
			after, _, err := s.badAt(ctx, next, tests)
			if err != nil {
				return found, nil, err
			}
			if same := both(after, found.tests); len(same) > 0 {
				found.works, found.fails, found.tests = noon, next, same
			}
		}
	}

	next, _, err := s.badAt(ctx, found.fails.AddDate(0, 0, 1), found.tests)
	if errors.Is(err, errUnsteady) {
		return found, nil, nil // the day is right all the same
	}
	found.worksAgain = len(next) == 0
	return found, nil, err
}

// finding returns what is common to all kinds of findings.
func finding(fails time.Time, tests []scanFailed) scanFinding {
	f := scanFinding{fails: fails, dirs: dirsOf(tests)}
	if len(f.dirs) > 0 {
		f.tests = tests
	}
	return f
}

// findStarts finds out when each failure starts, and prints it.
func (s *scanner) findStarts(ctx context.Context, failures []scanFailure) error {
	slices.SortStableFunc(failures, func(a, b scanFailure) int { return a.date.Time.Compare(b.date.Time) })
	failures = slices.Clone(failures) // it grows below, which must not change the caller's
	fmt.Fprintf(s.out, "\nLooking for the day it starts to fail:\n")
	var found []scanStart
	// Grows as packages turn out to start failing later than others.
	for i := 0; i < len(failures); i++ {
		f := failures[i]
		fmt.Fprintf(s.out, "  %-15s ", f.date.Name) // first, as the rest takes a while
		f, since := unexplained(f, found, s.passes)
		if len(since) > 0 && len(dirsOf(f.tests)) == 0 {
			fmt.Fprintf(s.out, "still fails since %s\n", strings.Join(since, " and "))
			continue
		}
		works := lastPass(s.passes, f)
		if works.IsZero() {
			fmt.Fprintf(s.out, "it is in the past, so there is no earlier day to compare with\n")
			past := finding(f.fails, f.tests)
			past.note = "with no earlier day to compare with"
			s.findings = append(s.findings, past)
			continue
		}
		start, err := s.findStart(ctx, works, f.date.Time, f.tests)
		if errors.Is(err, errUnsteady) {
			fmt.Fprintf(s.out, "not found: %v\n", err)
			unsteady := finding(f.fails, f.tests)
			unsteady.note = "or earlier: the result changes from run to run"
			s.findings = append(s.findings, unsteady)
			continue
		}
		if err != nil {
			fmt.Fprintln(s.out)
			return err
		}
		found = append(found, start)
		dirs := dirsOf(start.tests)
		var whole []scanFailed
		for _, d := range dirs {
			whole = append(whole, scanFailed{dir: d})
		}
		s.passes = append(s.passes, scanPass{start.works, whole})
		const layout = "2006-01-02 15:04"
		more := ""
		if start.worksAgain {
			s.passes = append(s.passes, scanPass{start.fails.AddDate(0, 0, 1), whole})
			more = ", and works again a day later"
		}
		if s.late(start.fails) {
			more += " (later than --within)"
		}
		first := finding(start.fails, start.tests)
		first.works, first.once, first.late = start.works, start.worksAgain, s.late(start.fails)
		s.findings = append(s.findings, first)
		fmt.Fprintf(s.out, "works at %s, fails at %s%s\n", start.works.Format(layout), start.fails.Format(layout), more)
		for _, d := range dirs {
			fmt.Fprintf(s.out, "  %-15s   in %s\n", "", relative(d))
		}
		if later := f.without(dirs); len(dirsOf(later.tests)) > 0 {
			failures = slices.Insert(failures, i+1, later)
		}
	}
	return nil
}

// lastPass returns the last time before f at which its packages work, or zero.
func lastPass(passes []scanPass, f scanFailure) (works time.Time) {
	for _, p := range passes {
		if covers(dirsOf(p.tests), dirsOf(f.tests)) && p.at.Before(f.date.Time) && p.at.After(works) {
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
	each := []string{""}
	if dirs := dirsOf(f.tests); len(dirs) > 0 {
		each = dirs
	}
	rest = f
	for _, dir := range each {
		in := []scanFailed{{dir: dir}}
		works := lastPass(passes, scanFailure{date: f.date, tests: in})
		k := slices.IndexFunc(found, func(e scanStart) bool {
			return !e.worksAgain && !e.fails.Before(works) && !e.fails.After(f.date.Time) && covers(dirsOf(e.tests), dirsOf(in))
		})
		if k < 0 {
			continue
		}
		rest = rest.without([]string{dir})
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
