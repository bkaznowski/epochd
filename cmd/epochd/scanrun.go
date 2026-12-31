//go:build linux

package main

import (
	"debug/buildinfo"
	"go/version"
	"regexp"
	"slices"
	"strings"
	"time"
)

// scanRun is the outcome of one run of the command.
type scanRun struct {
	ok     bool
	output string
	took   time.Duration
	only   []string // the packages it was for; none means all

	// What failed. A failure that belongs to no known test has only its package, and that
	// of a command that is not the go tool has neither. So this is empty only if ok.
	failed  []scanFailed
	passed  []string              // the packages that passed
	outputs map[string]testOutput // by package, if it was recorded
}

// testOutput is what is known from the output of a test binary, other than its failures.
type testOutput struct {
	marked bool            // it says of each test how it went, not only if it failed
	passed map[string]bool // the tests that passed, or were skipped; only if marked
	ended  bool            // it ended by itself, so every test ran; only if marked
}

// is reports whether both stand for the same test.
func (t scanFailed) is(o scanFailed) bool { return t.dir == o.dir && t.name == o.name }

func hasTest(tests []scanFailed, t scanFailed) bool { return slices.ContainsFunc(tests, t.is) }

// withoutTests returns the tests that are not in drop.
func withoutTests(tests, drop []scanFailed) []scanFailed {
	return slices.DeleteFunc(slices.Clone(tests), func(t scanFailed) bool { return hasTest(drop, t) })
}

// dirsOf returns the packages of tests, or nil if they are unknown.
func dirsOf(tests []scanFailed) []string {
	var dirs []string
	for _, t := range tests {
		if t.dir == "" {
			return nil
		}
		dirs = append(dirs, t.dir)
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

// works reports whether t was seen to work in the run. If not, it can also be that it did
// not get its turn, because another test ended the binary.
func (r scanRun) works(t scanFailed) bool {
	switch {
	case len(r.only) > 0 && !slices.Contains(r.only, t.dir):
		return false
	case r.ok:
		return true
	case t.dir == "" || hasTest(r.failed, t):
		return false
	case slices.Contains(r.passed, t.dir):
		return true
	case t.name == "":
		return false // another failure may have hidden it
	}
	if o := r.outputs[t.dir]; o.marked {
		return o.passed[t.name]
	}
	// Without marks, all that did not fail worked, unless something else went wrong.
	return slices.Contains(dirsOf(r.failed), t.dir) && !hasTest(r.failed, scanFailed{dir: t.dir})
}

// cutShort reports whether some tests of the package may not have got their turn.
func (r scanRun) cutShort(dir string) bool {
	o := r.outputs[dir]
	return o.marked && !o.ended && !slices.Contains(r.passed, dir)
}

// The testing package puts this before each of its own lines if it is started with
// -test.v=test2json. Without it, they are not to be told from what a test prints, and not
// to be found if a test prints something without a newline before them.
const mark = "\x16"

// markInLine matches a marked line that starts in the middle of another.
var markInLine = regexp.MustCompile(`([^\n])` + mark + `(=== |--- |PASS\n|FAIL\n)`)

// markedLines puts every marked line on a line of its own.
func markedLines(output string) string { return markInLine.ReplaceAllString(output, "$1\n"+mark+"$2") }

var (
	passedTest = regexp.MustCompile(`(?m)^` + mark + `--- (?:PASS|SKIP): ([^\s/]+) \(`)
	lastMark   = regexp.MustCompile(`(?m)^` + mark + `(?:PASS|FAIL)$`)
)

func readOutput(output string) testOutput {
	o := testOutput{marked: strings.Contains(output, mark), passed: map[string]bool{}}
	output = markedLines(output)
	for _, m := range passedTest.FindAllStringSubmatch(output, -1) {
		o.passed[m[1]] = true
	}
	o.ended = lastMark.MatchString(output)
	return o
}

// crashIn returns why a binary ended, for one that failed without a failed test: a panic
// outside of a test's own goroutine, or a test that took too long.
func crashIn(output string) string {
	output = markedLines(output)
	why := ""
	for l := range strings.Lines(output[strings.LastIndex(output, mark)+1:]) {
		if strings.HasPrefix(l, "panic: ") || strings.HasPrefix(l, "fatal error: ") {
			why = strings.TrimSpace(l)
			break
		}
	}
	if why == "" {
		return ""
	}
	// Name the test that was running, if there was only one. It need not be to blame, as
	// an earlier one may have left something behind.
	var running []string
	for _, m := range startOrEnd.FindAllStringSubmatch(output, -1) {
		if m[1] != "" {
			running = append(running, m[1])
		} else if i := slices.Index(running, m[2]); i >= 0 {
			running = slices.Delete(running, i, i+1)
		}
	}
	if len(running) == 1 {
		why += " (while " + running[0] + " was running)"
	}
	return shorten(why, 200)
}

// startOrEnd matches the lines with which a test, but not a subtest, starts and ends.
var startOrEnd = regexp.MustCompile(`(?m)^` + mark + `(?:=== RUN +([^\s/]+)$|--- (?:PASS|SKIP|FAIL): ([^\s/]+) \()`)

// readableOutput undoes what withMarks changes in the output of a test binary. verbose
// says that the user has asked for -v, so the lines for tests that work stay.
func readableOutput(output string, verbose bool) string {
	var b strings.Builder
	for l := range strings.Lines(markedLines(output)) {
		own := strings.HasPrefix(l, mark)
		l = errorMarks.Replace(l)
		if own && !verbose && (strings.HasPrefix(l, "=== ") || strings.HasPrefix(l, "--- PASS: ") || strings.HasPrefix(l, "--- SKIP: ")) {
			continue
		}
		b.WriteString(l)
	}
	return b.String()
}

// withMarks makes a test binary mark its lines, given its command line. asked is what the
// user has set -test.v to, if anything.
func withMarks(args []string) (marked []string, asked string) {
	const flag = "-test.v"
	for i, a := range args {
		if a != flag && !strings.HasPrefix(a, flag+"=") {
			continue
		}
		_, asked, _ = strings.Cut(a, "=")
		if asked == "test2json" {
			return args, asked
		}
		if asked == "" {
			asked = "true"
		}
		args = slices.Clone(args)
		args[i] = flag + "=test2json"
		return args, asked
	}
	return slices.Insert(slices.Clone(args), 1, flag+"=test2json"), ""
}

// canMark reports whether the test binary knows -test.v=test2json, which came with Go 1.20.
func canMark(binary string) bool {
	info, err := buildinfo.ReadFile(binary)
	if err != nil {
		return false
	}
	// That of a development version of Go is not valid, so new.
	return !version.IsValid(info.GoVersion) || version.Compare(info.GoVersion, "go1.20") >= 0
}
