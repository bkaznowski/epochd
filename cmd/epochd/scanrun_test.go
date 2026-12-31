//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A test that fails by chance must neither hide a time bomb in its package, nor change the
// day that is found for it, nor be taken for one itself.
func TestScanFindsATimeBombNextToAFlakyTest(t *testing.T) {
	t.Setenv("TZ", "UTC")
	for name, flaky := range map[string]string{
		"fails in the check at today's date":   `if run == 2 && now.Year() < 2030 { t.Fatal("chance") }`,
		"fails once at every date":             `if run == 1 && now.Year() >= 2030 { t.Fatal("chance") }`,
		"ends the binary once at every date":   `if run == 1 && now.Year() >= 2030 { panic("chance") }`,
		"fails until it is taken for a bomb":   `if now.Year() >= 2030 && (run == 1 || day == "2030-02-14" && run <= 4) { t.Fatal("chance") }`,
		"fails where the search ends, by then": `if day == "2030-02-10" && run <= 2 { t.Fatal("chance") }`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("RUNS", t.TempDir())
			dir := goModule(t, map[string]string{"a": ``})
			writeFiles(t, dir, map[string]string{"a/a_test.go": `package a

import ("os"; "path/filepath"; "testing"; "time")

// Runs before the time bomb.
func TestChance(t *testing.T) {
	now := time.Now()
	day := now.Format("2006-01-02")
	f, _ := os.OpenFile(filepath.Join(os.Getenv("RUNS"), day), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("x")
	b, _ := os.ReadFile(f.Name())
	f.Close()
	run := len(b)
	_ = run
	` + flaky + `
}

func TestBomb(t *testing.T) {
	if !time.Now().Before(time.Date(2030, 2, 10, 0, 0, 0, 0, time.UTC)) { t.Fatal("bomb") }
}
`})
			got := bombsIn(t, "--at=2030-02-05", "--at=2030-02-14", "--", "go", "-C", dir, "test", "./...")
			if want := []string{"a TestBomb 2030-02-10"}; !slices.Equal(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

// If several tests in parallel end the binary, it is chance which one does so first.
func TestScanFindsTheDayIfAnotherTestFailsEachTime(t *testing.T) {
	t.Setenv("TZ", "UTC")
	t.Setenv("RUNS", t.TempDir())
	dir := goModule(t, map[string]string{"a": ``})
	writeFiles(t, dir, map[string]string{"a/a_test.go": `package a

import ("os"; "path/filepath"; "testing"; "time")

var runs = func() int {
	f, _ := os.OpenFile(filepath.Join(os.Getenv("RUNS"), time.Now().Format("2006-01-02")), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("x")
	b, _ := os.ReadFile(f.Name())
	return len(b)
}()

func test(t *testing.T, turn int) {
	t.Parallel()
	if time.Now().Before(time.Date(2030, 2, 10, 0, 0, 0, 0, time.UTC)) { return }
	if runs%2 != turn { select {} }
	panic("bomb")
}

func TestA(t *testing.T) { test(t, 0) }
func TestB(t *testing.T) { test(t, 1) }
`})
	got := bombsIn(t, "--at=2030-02-05", "--at=2030-02-14", "--", "go", "-C", dir, "test", "-parallel=2", "./...")
	if len(got) != 2 || !strings.HasSuffix(got[0], " 2030-02-10") {
		t.Errorf("got %q, want two tests, one from 2030-02-10", got)
	}
}

// A run that starts just before midnight and fails after it has found nothing about the
// day it started on.
func TestScanFindsTheDayIfTheRunGoesOnPastMidnight(t *testing.T) {
	t.Setenv("TZ", "UTC")
	// Only on the fake date: the real time can be past 23:00 too.
	wait := `while [ "$(date +%F-%H)" = 2030-12-31-23 ]; do sleep 0.1; done; `
	for name, c := range map[string]struct{ command, args, want string }{
		"new year":              {`[ "$(date +%Y)" -lt 2031 ]`, "", "2031-01-01"},
		"the day it started on": {`[ "$(date +%s)" -lt "$(date -d 2030-12-31 +%s)" ]`, "", "2030-12-31"},
		"--quick":               {`[ "$(date +%Y)" -lt 2031 ]`, "--quick", "2031-01-01"},
	} {
		t.Run(name, func(t *testing.T) {
			args := []string{"--at=2030-12-31T23:59:59Z", "--", "sh", "-c", wait + c.command}
			if c.args != "" {
				args = append([]string{c.args}, args...)
			} else {
				args = append([]string{"--at=2030-12-28", "--at=2031-01-01"}, args...) // and the later one is no other time bomb
			}
			got := bombsIn(t, args...)
			if len(got) != 1 || !strings.HasSuffix(got[0], " "+c.want) {
				t.Errorf("got %q, want one from %s", got, c.want)
			}
		})
	}
}

// What a test prints without a newline is in front of the line that says it failed.
func TestScanNamesATestThatPrintsWithoutANewline(t *testing.T) {
	t.Setenv("TZ", "UTC")
	dir := goModule(t, map[string]string{"a": `os.Stdout.WriteString("done"); if now.Year() >= 2030 { t.Error("boom") }`})
	writeFiles(t, dir, map[string]string{"a/a_test.go": `package a

import ("os"; "testing"; "time")

func TestBroken(t *testing.T) { os.Stdout.WriteString("done"); t.Error("always") }

func TestOther(t *testing.T) { if time.Now().Year() >= 2030 { t.Error("boom") } }
`})
	at := []string{"--at=2030-01-02", "--", "go", "-C", dir, "test", "-skip=TestBroken", "./..."}
	for _, args := range [][]string{at, append([]string{"--quick"}, at...)} {
		got := bombsIn(t, args...)
		slices.Sort(got)
		day := "2030-01-01"
		if args[0] == "--quick" {
			day = "2030-01-02"
		}
		if want := []string{"a Test " + day, "a TestOther " + day}; !slices.Equal(got, want) {
			t.Errorf("%v: got %q, want %q", args, got, want)
		}
	}
	// One that fails today is left out alone, not with its package.
	got := bombsIn(t, "--at=2030-01-02", "--", "go", "-C", dir, "test", "./...")
	if len(got) != 2 {
		t.Errorf("got %q, want two tests", got)
	}
}

// The report says what ended a package if no test is known to have failed.
func TestScanSaysWhyAPackageFailed(t *testing.T) {
	t.Setenv("TZ", "UTC")
	dir := goModule(t, map[string]string{"panics": `if now.Year() >= 2030 { go panic("in the back"); select {} }`})
	report, exit, err := runScan(t, "--at=2029-12-30", "--at=2030-01-02", "--", "go", "-C", dir, "test", "./...")
	if want := "/panics\n        panic: in the back (while Test was running)\n"; err != nil || exit != 1 || !strings.Contains(report, want) {
		t.Errorf("exit %d, %v, or the report lacks %q:\n%s", exit, err, want, report)
	}
}

func TestCrashIn(t *testing.T) {
	const timeout = "panic: test timed out after 1s\n\trunning tests:\n\t\tTestA (1s)\n\ngoroutine 9 [running]:\n"
	for output, want := range map[string]string{
		timeout: "panic: test timed out after 1s",
		"\x16=== RUN   TestA\npanic: printed\n\x16--- PASS: TestA (0.00s)\n\x16=== RUN   TestB\n\x16=== RUN   TestB/sub\n" + timeout: "panic: test timed out after 1s (while TestB was running)",
		"\x16=== RUN   TestA\n\x16=== PAUSE TestA\n\x16=== RUN   TestB\nfatal error: no\n":                                           "fatal error: no",
		"\x16=== RUN   TestA\npanic: printed\n\x16--- PASS: TestA (0.00s)\n\x16PASS\n":                                               "",
	} {
		if got := crashIn(output); got != want {
			t.Errorf("crashIn(%q) = %q, want %q", output, got, want)
		}
	}
}

// Whether a time bomb is after the limit does not depend on another one in its package,
// and the page of the job counts them like the other reports.
func TestScanJudgesTheLimitForEachTest(t *testing.T) {
	t.Setenv("TZ", "UTC")
	github := t.TempDir()
	t.Setenv(scanGitHubEnv, github)
	y := time.Now().UTC().Year()
	dir := goModule(t, map[string]string{"a": fmt.Sprintf(`if now.Format(time.DateOnly) == "%d-07-19" || now.Year() >= %d { t.Error("one day") }`, y+1, y+7)})
	writeFiles(t, dir, map[string]string{"a/a_test.go": fmt.Sprintf(`package a

import ("testing"; "time")

func TestFirst(t *testing.T) { if time.Now().Year() >= %d { t.Error("first") } }
func TestToo(t *testing.T) { if time.Now().Year() >= %d { t.Error("first") } }
func TestHidden(t *testing.T) { if time.Now().Year() >= %d { t.Error("hidden") } }
`, y+6, y+6, y+8)})
	j, _, _ := scanFormats(t, "--within=2y", fmt.Sprintf("--at=%d-07-19", y+1), fmt.Sprintf("--at=%d-07-19", y+10), "--", "go", "-C", dir, "test", "./...")
	got := map[string]bool{}
	for _, b := range j.TimeBombs {
		got[b.Test] = b.Later
	}
	if len(got) != 4 || got["Test"] || !got["TestFirst"] || !got["TestToo"] || !got["TestHidden"] {
		t.Errorf("after the limit: %v", got)
	}
	b, err := os.ReadFile(filepath.Join(github, "summary.md"))
	if err != nil || !strings.Contains(string(b), "### ❌ 1 time bomb, and 3 later\n") {
		t.Errorf("%v\n%s", err, b)
	}
}

func TestFailedInWithMarks(t *testing.T) {
	const output = "\x16=== RUN   TestInner\n--- FAIL: TestPrinted (0.00s)\nprinted\x16--- FAIL: TestInner (0.00s)\n" +
		"\x16=== NAME  \n\x16=== RUN   TestGood\ndone\x16--- PASS: TestGood (0.00s)\n\x16FAIL\n"
	got := failedIn(map[string]string{"/a": output}, []string{"/a"})
	if len(got) != 1 || got[0].name != "TestInner" {
		t.Errorf("got %q, want TestInner", got)
	}
	o := readOutput(output)
	if !o.marked || !o.ended || !o.passed["TestGood"] || len(o.passed) != 1 {
		t.Errorf("got %+v", o)
	}
	// As without the marks.
	if got, want := readableOutput(output, false), "--- FAIL: TestPrinted (0.00s)\nprinted\n--- FAIL: TestInner (0.00s)\ndone\nFAIL\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestWithMarks(t *testing.T) {
	for _, c := range []struct {
		args, want []string
		asked      string
	}{
		{[]string{"a.test", "-test.run=x"}, []string{"a.test", "-test.v=test2json", "-test.run=x"}, ""},
		{[]string{"a.test", "-test.v=true", "x"}, []string{"a.test", "-test.v=test2json", "x"}, "true"},
		{[]string{"a.test", "-test.v=test2json"}, []string{"a.test", "-test.v=test2json"}, "test2json"},
	} {
		if got, asked := withMarks(c.args); !slices.Equal(got, c.want) || asked != c.asked {
			t.Errorf("withMarks(%q) = %q, %q", c.args, got, asked)
		}
	}
}

// Without marks, as from a test binary of an old Go, or if it ended before its first test.
func TestScanRunWithoutMarks(t *testing.T) {
	one, two := scanFailed{dir: "/a", name: "TestOne"}, scanFailed{dir: "/a", name: "TestTwo"}
	r := scanRun{failed: []scanFailed{one}, outputs: map[string]testOutput{"/a": {}}}
	if r.works(one) || !r.works(two) {
		t.Error("a test that is not among those that failed must count as one that works")
	}
	r.outputs["/a"] = testOutput{marked: true}
	if r.works(two) || !r.cutShort("/a") {
		t.Error("a test that did not get its turn counts as one that works")
	}
	r.outputs["/a"] = testOutput{}
	r.failed = []scanFailed{{dir: "/a"}}
	if r.works(two) {
		t.Error("nothing is known of a test in a package that failed for another reason")
	}
}
