//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The report ends with which test fails, when and why, and the GitHub Action gets the same.
func TestScanEndsWithEachTimeBomb(t *testing.T) {
	t.Setenv("TZ", "UTC")
	github := t.TempDir()
	t.Setenv(scanGitHubEnv, github)
	y := time.Now().UTC().Year()
	dir := goModule(t, map[string]string{
		"bomb": fmt.Sprintf(`if now.Year() >= %d { t.Error("50%% <b>|") }`, y+2),
		"far":  fmt.Sprintf(`if now.Year() >= %d { panic("far away") }`, y+8),
		"once": fmt.Sprintf(`if now.Format(time.DateOnly) == "%d-07-19" { t.Error("one day") }`, y+1),
		"fine": ``,
	})
	second := fmt.Sprintf(`package bomb
import ("testing"; "time")
func TestSecond(t *testing.T) { if time.Now().Year() >= %d { t.Error("a year later") } }
`, y+3)
	if err := os.WriteFile(filepath.Join(dir, "bomb", "second_test.go"), []byte(second), 0o600); err != nil {
		t.Fatal(err)
	}
	report, exit, err := runScan(t, "--within=5y", fmt.Sprintf("--at=%d-07-19", y+1), fmt.Sprintf("--at=%d-01-15", y+10), "--", "go", "-C", dir, "test", "./...")
	if err != nil || exit != 1 {
		t.Errorf("exit %d, %v", exit, err)
	}
	_, report, _ = strings.Cut(report, "\nTime bombs")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(github, name))
		if err != nil {
			t.Error(err)
		}
		return string(b)
	}
	for name, c := range map[string]struct {
		got  string
		want []string // in this order
	}{
		"report": {report, []string{
			fmt.Sprintf("Fails on 19 July %d, in ", y+1), ", works again a day later\n    " + dir + "/once\n      Test\n        x_test.go:", ": one day\n",
			fmt.Sprintf("Fails from 1 January %d, in ", y+2), "    " + dir + "/bomb\n      Test\n        x_test.go:", ": 50% <b>|\n",
			fmt.Sprintf("Fails from 1 January %d, in ", y+8), " (later than --within, so no error)\n    " + dir + "/far\n      Test\n        panic: far away",
			fmt.Sprintf("Fails by 15 January %d, in ", y+10), "not the first in its package", dir + "/bomb\n      TestSecond\n",
		}},
		"annotations": {read("annotations"), []string{
			fmt.Sprintf("near\tTest in %s/once fails on 19 July %d, in ", dir, y+1),
			fmt.Sprintf("near\tTest in %s/bomb fails from 1 January %d, in ", dir, y+2), ": 50%25 <b>|\n",
			fmt.Sprintf("later\tTest in %s/far fails from 1 January %d, in ", dir, y+8),
			fmt.Sprintf("near\tTestSecond in %s/bomb fails by 15 January %d, in ", dir, y+10),
		}},
		"summary": {read("summary.md"), []string{
			"### ❌ 3 time bombs, and 1 later\n",
			"| ❌ | **on 19 July ", "/once</code> | <code>Test</code> |",
			"| ❌ | **from 1 January ", ": 50% &lt;b&gt;&#124;</code> |\n",
			"| ⚠️ | **from 1 January ", "panic: far away",
			"| ❌ fails | 19 July ",
		}},
	} {
		rest := c.got
		for _, want := range c.want {
			_, after, ok := strings.Cut(rest, want)
			if !ok {
				t.Errorf("the %s lacks %q, or has it in the wrong place:\n%s", name, want, c.got)
				break
			}
			rest = after
		}
		if strings.Contains(c.got, "/fine") {
			t.Errorf("the %s names a package that works:\n%s", name, c.got)
		}
	}
}

// Without go test, the tests are not known, so the page shows what the command printed.
func TestScanSummaryOfAnotherCommand(t *testing.T) {
	github := t.TempDir()
	t.Setenv(scanGitHubEnv, github)
	y := time.Now().Year()
	report, exit, err := runScan(t, fmt.Sprintf("--at=%d-05-01", y+2), "--", "sh", "-c", fmt.Sprintf(`test "$(date +%%Y)" -lt %d || { echo "a < b"; exit 1; }`, y+1))
	if err != nil || exit != 1 {
		t.Errorf("exit %d, %v\n%s", exit, err, report)
	}
	b, err := os.ReadFile(filepath.Join(github, "summary.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"### ❌ 1 time bomb\n", "| | Fails |\n", fmt.Sprintf("| ❌ | **from 1 January %d**, in ", y+1), "<pre>\na &lt; b\n</pre>"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("the summary lacks %q:\n%s", want, b)
		}
	}
}

func TestAway(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		t    time.Time
		want string
	}{
		{now.Add(-time.Hour), "in the past"},
		{now.AddDate(0, 0, 1), "in 1 day"},
		{now.AddDate(0, 0, 45), "in 45 days"},
		{now.AddDate(0, 3, 5), "in 3 months"},
		{now.AddDate(2, 1, 0), "in 2 years"},
	} {
		if got := away(now, c.t); got != c.want {
			t.Errorf("away(%s) = %q, want %q", c.t.Format(time.DateOnly), got, c.want)
		}
	}
}

func TestFailedIn(t *testing.T) {
	got := failedIn(map[string]string{"/a": `=== RUN   TestOne
--- FAIL: TestOne (0.00s)
    --- FAIL: TestOne/sub (0.00s)
        a_test.go:3: first
        a_test.go:4: second
--- FAIL: TestTwo (0.00s)
panic: boom
    b_test.go:9: not from the test
FAIL
`, "/b": "--- FAIL: TestOther (0.00s)\n"}, []string{"/a"})
	want := []scanFailed{{"/a", "TestOne", "a_test.go:3: first"}, {"/a", "TestTwo", "panic: boom"}}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestFailedInFindsTheMessage(t *testing.T) {
	const testify = "    a_test.go:4: \n" +
		"        \tError Trace:\t/x/a_test.go:4\n" +
		"        \tError:      \tNot equal: \n" +
		"        \t            \texpected: 1\n" +
		"        \t            \tactual  : 2\n" +
		"        \t            \t\n" +
		"        \t            \tDiff:\n" +
		"        \tTest:       \tTestOne\n"
	const failed = "--- FAIL: TestOne (0.00s)\n"
	for name, c := range map[string]struct{ output, want string }{
		"testify":                   {failed + testify, "a_test.go:4: Not equal: expected: 1 actual  : 2"},
		"starts with an empty line": {failed + "    a_test.go:4: \n        got 1\n        want 2\n", "a_test.go:4: got 1"},
		"empty":                     {failed + "    a_test.go:4: \n", "a_test.go:4:"},
		"empty, then another":       {failed + "    a_test.go:4: \n    a_test.go:5: why\n", "a_test.go:5: why"},
		"-v":                        {"=== RUN   TestOne\n" + testify + failed + "=== RUN   TestTwo\n    a_test.go:9: no\n", "a_test.go:4: Not equal: expected: 1 actual  : 2"},
		"-v with a subtest": {"=== RUN   TestOne\n=== RUN   TestOne/good\n    a_test.go:4: fine\n=== RUN   TestOne/bad\nprinted\n    a_test.go:5: why\n" +
			failed + "    --- PASS: TestOne/good (0.00s)\n    --- FAIL: TestOne/bad (0.00s)\n", "a_test.go:5: why"},
		"-v in parallel": {"=== RUN   TestOne\n=== PAUSE TestOne\n=== RUN   TestTwo\n=== PAUSE TestTwo\n=== CONT  TestTwo\n    a_test.go:9: no\n" +
			"=== NAME  TestOne\n    a_test.go:4: why\n=== NAME  TestTwo\n    a_test.go:9: no\n" + failed, "a_test.go:4: why"},
		"-v with a panic": {"=== RUN   TestOne\n" + failed + "panic: boom\n", "panic: boom"},
		// What gotestsum runs.
		"-json": {"\x16=== RUN   TestOne\n\x16=== RUN   TestOne/good\n    a_test.go:4: fine\n\x16--- PASS: TestOne/good (0.00s)\n" +
			"\x16=== NAME  TestOne\n\x16=== RUN   TestOne/bad\n\x0f    a_test.go:5: why\x0e\n\x16--- FAIL: TestOne/bad (0.00s)\n" +
			"\x16=== NAME  TestOne\n\x16" + failed + "\x16=== NAME  \n", "a_test.go:5: why"},
		"-json with a panic in parallel": {"\x16=== RUN   TestOne\n\x16=== PAUSE TestOne\n\x16=== CONT  TestOne\n\x16" + failed + "\x16=== NAME  \npanic: boom [recovered]\n", "panic: boom [recovered]"},
		"the output of another go test":  {failed + "    a_test.go:4: it printed:\n        --- FAIL: TestInner (0.00s)\n            b_test.go:1: inner\n", "a_test.go:4: it printed:"},
	} {
		got := failedIn(map[string]string{"/a": c.output}, []string{"/a"})
		if want := []scanFailed{{"/a", "TestOne", c.want}}; !slices.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

// bombsIn runs a scan with --json and returns each time bomb as "directory test day".
func bombsIn(t *testing.T, args ...string) []string {
	t.Helper()
	oldErr := stderr
	var log bytes.Buffer
	stderr = &log
	defer func() { stderr = oldErr }()
	report, _, err := runScan(t, append([]string{"--json"}, args...)...)
	var r scanJSON
	if err == nil {
		err = json.Unmarshal([]byte(report), &r)
	}
	if err != nil {
		t.Fatalf("%v\n%s", err, report)
	}
	t.Logf("%s", log.String())
	var got []string
	for _, b := range r.TimeBombs {
		got = append(got, filepath.Base(b.Package)+" "+b.Test+" "+b.Fails.Format(time.DateOnly))
	}
	return got
}

// A package that is known to fail from some day is not looked at again when a later date
// has another one to look for.
func TestScanReportsEachTimeBombOnce(t *testing.T) {
	t.Setenv("TZ", "UTC")
	from := func(day int) string {
		return fmt.Sprintf(`if !time.Now().Before(time.Date(2030, 1, %d, 0, 0, 0, 0, time.UTC)) { t.Fatal("boom") }`, day)
	}
	dir := goModule(t, map[string]string{
		"a": from(2) + "\n}\n\nfunc TestLate(t *testing.T) {\n" + from(14),
		"b": from(6),
		"c": from(10),
	})
	got := bombsIn(t, "--at=2030-01-01", "--at=2030-01-04", "--at=2030-01-12", "--at=2030-01-15", "--", "go", "-C", dir, "test", "./...")
	want := []string{"a Test 2030-01-02", "b Test 2030-01-06", "c Test 2030-01-10", "a TestLate 2030-01-15"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestScanNamesTheTestsIfTheDayIsNotFound(t *testing.T) {
	t.Setenv("TZ", "UTC")
	t.Setenv("RUNS", filepath.Join(t.TempDir(), "runs"))
	dir := goModule(t, map[string]string{
		"past": `if now.Year() < 2021 { t.Fatal("past") }`,
		// Fails at the date and once more, to confirm it, and then no longer.
		"unsteady": `if now.Year() < 2030 { return }
	f, _ := os.OpenFile(os.Getenv("RUNS"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("x")
	f.Close()
	if b, _ := os.ReadFile(os.Getenv("RUNS")); len(b) <= 2 { t.Fatal("unsteady") }`,
	})
	got := bombsIn(t, "--at=2020-01-01", "--at=2029-12-30", "--at=2030-01-02", "--", "go", "-C", dir, "test", "./...")
	want := []string{"past Test 2020-01-01", "unsteady Test 2030-01-02"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
