//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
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
const scanStateEnv = "FAKETIMECTL_SCAN_STATE"

// scanNote is called by run before it starts its command. In a scan of go test, that is
// one package's test binary, running in the package's directory. It reports whether to
// skip the command because the scan is only interested in other packages.
//
// The note says that the package failed. It is changed by passed, so it also stands if
// the binary, or run itself, is killed.
func scanNote() (skip bool, passed func()) {
	passed = func() {}
	state := os.Getenv(scanStateEnv)
	if state == "" {
		return false, passed
	}
	os.Unsetenv(scanStateEnv) //nolint:errcheck // the command may run faketimectl too
	dir, err := os.Getwd()
	if err != nil {
		return false, passed
	}
	listed := func(name string) (exists, contains bool) {
		b, err := os.ReadFile(filepath.Join(state, name))
		return err == nil, slices.Contains(strings.Split(string(b), "\n"), dir)
	}
	if exists, contains := listed("only"); exists && !contains {
		return true, passed
	}
	if _, contains := listed("skip"); contains {
		return true, passed
	}
	pid := strconv.Itoa(os.Getpid())
	note := filepath.Join(state, "failed-"+pid)
	if os.WriteFile(note, []byte(dir), 0o600) != nil {
		return false, passed
	}
	return false, func() { os.Rename(note, filepath.Join(state, "passed-"+pid)) } //nolint:errcheck
}

// setOnly makes the next runs skip the tests of every package not in dirs; nil runs all
// but those in s.skip.
func (s *scanner) setOnly(dirs []string) error {
	old, _ := filepath.Glob(filepath.Join(s.state, "*"))
	for _, f := range old {
		if err := os.Remove(f); err != nil {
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

// leaveOut deals with a command that failed today, printing output. If it is go test,
// the packages that failed are left out of the scan. It reports whether any are left.
func (s *scanner) leaveOut(ctx context.Context, failed []string, output string) (bool, error) {
	passing := s.noted("passed")
	if len(failed) > 0 && !s.quick {
		// A failure by chance is no reason to leave a package out.
		if _, _, _, err := s.runAt(ctx, time.Now(), failed); err != nil {
			return false, err
		}
		passing = append(passing, s.noted("passed")...)
		failed = slices.DeleteFunc(failed, func(d string) bool { return slices.Contains(passing, d) })
	}
	if len(passing) == 0 {
		return false, nil
	}
	s.passing, s.skip = passing, failed

	var names []string
	for _, d := range failed {
		names = append(names, relative(d))
	}
	for _, m := range unbuilt.FindAllStringSubmatch(output, -1) {
		names = append(names, m[1]+" (does not build)")
	}
	s.left = len(names)
	if len(names) == 0 {
		fmt.Fprintln(stdout, "works, but not every time")
		return true, nil
	}
	fmt.Fprintf(stdout, "fails in %s, left out of the scan:\n", packages(len(names)))
	for _, n := range names {
		fmt.Fprintf(stdout, "%-24s%s\n", "", n)
	}
	return true, nil
}

func packages(n int) string {
	if n == 1 {
		return "1 package"
	}
	return strconv.Itoa(n) + " packages"
}

// confirm runs a command that failed at t again, at t and at today's date. The date is
// only to blame if it fails there and works here. It returns the packages this holds
// for, nil if they are unknown.
func (s *scanner) confirm(ctx context.Context, t time.Time, dirs []string) (confirmed bool, bad []string, err error) {
	ok, bad, _, err := s.runAt(ctx, t, dirs)
	if err != nil || ok {
		return false, nil, err
	}
	ok, today, _, err := s.runAt(ctx, time.Now(), bad)
	if err != nil {
		return false, nil, err
	}
	if ok {
		return true, bad, nil
	}
	if len(today) == 0 {
		return false, nil, nil
	}
	bad = slices.DeleteFunc(bad, func(d string) bool { return slices.Contains(today, d) })
	return len(bad) > 0, bad, nil
}

// scanFailure is a date the command fails at, and the packages to blame, if known.
type scanFailure struct {
	date scanDate
	dirs []string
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
		ok, failed, _, err := s.runAt(ctx, c.at, dirs)
		if err != nil {
			return scanStart{}, err
		}
		if ok != c.want {
			return scanStart{}, errUnsteady
		}
		if !ok && len(failed) > 0 {
			found.dirs = failed // the others start later
		}
	}
	var err error
	found.worksAgain, _, _, err = s.runAt(ctx, found.fails.AddDate(0, 0, 1), found.dirs)
	return found, err
}

// findStarts finds out when each failure starts, and prints it.
func (s *scanner) findStarts(ctx context.Context, failures []scanFailure, passes []scanPass) error {
	slices.SortStableFunc(failures, func(a, b scanFailure) int { return a.date.Time.Compare(b.date.Time) })
	fmt.Fprintf(stdout, "\nLooking for the day it starts to fail:\n")
	var found []scanStart
	// Grows as packages turn out to start failing later than others.
	for i := 0; i < len(failures); i++ {
		f := failures[i]
		fmt.Fprintf(stdout, "  %-15s ", f.date.Name) // first, as the rest takes a while
		var works time.Time
		for _, p := range passes {
			if covers(p.dirs, f.dirs) && p.at.Before(f.date.Time) && p.at.After(works) {
				works = p.at
			}
		}
		if works.IsZero() {
			fmt.Fprintf(stdout, "it is in the past, so there is no earlier day to compare with\n")
			continue
		}
		if k := slices.IndexFunc(found, func(e scanStart) bool {
			return !e.worksAgain && !e.fails.Before(works) && !e.fails.After(f.date.Time) && covers(e.dirs, f.dirs)
		}); k >= 0 {
			fmt.Fprintf(stdout, "still fails since %s\n", found[k].fails.Format("2 January 2006"))
			continue
		}
		start, err := s.findStart(ctx, works, f.date.Time, f.dirs)
		if errors.Is(err, errUnsteady) {
			fmt.Fprintf(stdout, "not found: %v\n", err)
			continue
		}
		if err != nil {
			fmt.Fprintln(stdout)
			return err
		}
		found = append(found, start)
		passes = append(passes, scanPass{start.works, start.dirs})
		const layout = "2006-01-02 15:04"
		more := ""
		if start.worksAgain {
			passes = append(passes, scanPass{start.fails.AddDate(0, 0, 1), start.dirs})
			more = ", and works again a day later"
		}
		fmt.Fprintf(stdout, "works at %s, fails at %s%s\n", start.works.Format(layout), start.fails.Format(layout), more)
		for _, d := range start.dirs {
			fmt.Fprintf(stdout, "  %-15s   in %s\n", "", relative(d))
		}
		later := slices.DeleteFunc(slices.Clone(f.dirs), func(d string) bool { return slices.Contains(start.dirs, d) })
		if len(later) > 0 {
			failures = slices.Insert(failures, i+1, scanFailure{f.date, later})
		}
	}
	return nil
}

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
