//go:build linux

package main

import (
	"bytes"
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
	"testing"
	"time"
)

// runScan runs scan with a real epochd binary, and returns its report, the
// status it exited with and its error.
func runScan(t *testing.T, args ...string) (report string, exit int, err error) {
	t.Helper()
	requireTool(t, "go")
	bin := filepath.Join(t.TempDir(), "epochd")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	var buf bytes.Buffer
	oldOut, oldExit, oldSelf := stdout, exitFunc, scanSelf
	stdout, exitFunc, scanSelf = &buf, func(c int) { exit = c }, func() (string, error) { return bin, nil }
	defer func() { stdout, exitFunc, scanSelf = oldOut, oldExit, oldSelf }()
	err = run(append([]string{"scan"}, args...))
	return buf.String(), exit, err
}

func TestScanFindsATimeBombInAGoTest(t *testing.T) {
	requireTool(t, "go")
	dir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod": "module bomb\n\ngo 1.26\n",
		"bomb_test.go": `package bomb

import ("testing"; "time")

func TestBomb(t *testing.T) {
	if time.Now().Year() >= 2030 { t.Fatal("boom") }
}
`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The pass at the first date must not be answered from go's test cache at the second.
	report, exit, err := runScan(t, "--at=2029-05-01", "--at=2031-05-01", "--", "go", "-C", dir, "test", "./...")
	if err != nil {
		t.Fatalf("scan: %v\n%s", err, report)
	}
	if exit != 1 {
		t.Errorf("exit status %d, want 1", exit)
	}
	for _, want := range []string{"ok     2029-05-01", "FAIL   2031-05-01", "boom", "Failed at 1 of 2 dates"} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s", want, report)
		}
	}
}

func TestScanFakesProgramsACommandStarts(t *testing.T) {
	report, exit, err := runScan(t, "--at=2029-05-01", "--at=2031-05-01", "--",
		"sh", "-c", `test "$(date +%Y)" -lt 2030`)
	if err != nil || exit != 1 || !strings.Contains(report, "FAIL   2031-05-01") || !strings.Contains(report, "ok     2029-05-01") {
		t.Errorf("exit %d, err %v\n%s", exit, err, report)
	}
}

func TestScanStopsIfTheCommandFailsToday(t *testing.T) {
	report, _, err := runScan(t, "--", "false")
	if err == nil || !strings.Contains(err.Error(), "today") || strings.Contains(report, "leap-day") {
		t.Errorf("err = %v\n%s", err, report)
	}
}

func TestScanRefusesWhatItCannotFake(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	for _, args := range [][]string{
		{"--", "go", "vet", "./..."},
		{"--", "go", "test", "-exec=sudo", "./..."},
		{"--", "go", "test", "--exec", "sudo", "./..."},
		{"--", "gradle", "test"},
		{"--", "./gradlew", "--no-daemon", "test"},
		{"--", "./gradlew", ":app:test", "--rerun"},
		{"--only=nope", "--", "true"},
		{"--at=soon", "--", "true"},
		{},
	} {
		if err := run(append([]string{"scan"}, args...)); err == nil {
			t.Errorf("scan %v: want an error", args)
		}
	}
}

func TestScanTakesGradleThatRunsTheTestsAfresh(t *testing.T) {
	for _, command := range [][]string{
		{"gradle", "--no-daemon", "test", "--rerun"},
		{"./gradlew", "--rerun-tasks", "--no-daemon", "check"},
		{"./gradlew", "--no-daemon", ":app:cleanTest", ":app:test"},
	} {
		if err := checkGradle(command); err != nil {
			t.Errorf("%v: %v", command, err)
		}
	}
}

// A test may run go itself. On a fake clock that deletes whatever looks old from the
// build cache, so it must neither get the real cache nor clean its own.
func TestScanKeepsGoRunByATestOffTheBuildCache(t *testing.T) {
	requireTool(t, "go")
	b, err := exec.Command("go", "env", "GOCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	test := `package runsgo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRunsGo(t *testing.T) {
	b, err := exec.Command("go", "env", "GOCACHE").Output()
	cache := strings.TrimSpace(string(b))
	if err != nil || cache == "" || cache == os.Getenv("REAL_CACHE") {
		t.Fatalf("go uses the cache %q, %v", cache, err)
	}
	b, err = os.ReadFile(filepath.Join(cache, "trim.txt"))
	cleaned, _ := strconv.ParseInt(string(b), 10, 64)
	if ago := time.Since(time.Unix(cleaned, 0)); err != nil || ago < -time.Minute || ago > time.Hour {
		t.Fatalf("the cache was last cleaned %v ago, %v; go would clean it now", ago, err)
	}
}
`
	for name, text := range map[string]string{"go.mod": "module runsgo\n\ngo 1.26\n", "a_test.go": test} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("REAL_CACHE", strings.TrimSpace(string(b)))
	if report, exit, err := runScan(t, "--only=new-year,year-2038", "--", "go", "-C", dir, "test", "."); err != nil || exit != 0 {
		t.Fatalf("exit %d, %v\n%s", exit, err, report)
	}
}

// goModule writes a module with one test per package, and returns its directory.
func goModule(t *testing.T, tests map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"go.mod": "module bombs\n\ngo 1.26\n"}
	for pkg, body := range tests {
		files[pkg+"/x_test.go"] = "package " + pkg + `

import ("os"; "testing"; "time")

var _ = os.Args

func Test(t *testing.T) {
	now := time.Now()
	_ = now
	` + body + "\n}\n"
	}
	for name, text := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestScanFindsTheDayAFailureStarts(t *testing.T) {
	t.Setenv("TZ", "UTC")
	runs := filepath.Join(t.TempDir(), "runs")
	t.Setenv("RUNS", runs)
	dir := goModule(t, map[string]string{
		"early": `if now.After(time.Date(2028, 7, 4, 0, 0, 0, 0, time.UTC)) { t.Fatal("early") }`,
		"late":  `if now.After(time.Date(2028, 9, 6, 0, 0, 0, 0, time.UTC)) { t.Fatal("late") }`,
		"leap":  `if now.Month() == 2 && now.Day() == 29 { t.Fatal("leap") }`,
		"fine": `f, _ := os.OpenFile(os.Getenv("RUNS"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("x")
	f.Close()`,
	})
	report, exit, err := runScan(t, "--at=2028-02-29", "--at=2028-06-01", "--at=2028-10-01", "--at=2028-11-01", "--", "go", "-C", dir, "test", "./...")
	if err != nil || exit != 1 {
		t.Errorf("exit %d, %v", exit, err)
	}
	for _, want := range []string{
		"works at 2028-02-28 12:00, fails at 2028-02-29 12:00, and works again a day later\n                    in " + dir + "/leap\n",
		"works at 2028-07-03 12:00, fails at 2028-07-04 12:00\n                    in " + dir + "/early\n",
		"works at 2028-09-05 12:00, fails at 2028-09-06 12:00\n                    in " + dir + "/late\n",
		"2028-11-01      still fails since",
		"Failed at 3 of 4 dates",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q", want)
		}
	}
	// Once for today and once for each date: it has no part in the search.
	if b, _ := os.ReadFile(runs); len(b) != 5 {
		t.Errorf("the package without a failure ran %d times, want 5", len(b))
	}
	if t.Failed() {
		t.Log(report)
	}
}

func TestScanFindsTheDayForAnyCommand(t *testing.T) {
	t.Setenv("TZ", "UTC")
	report, exit, err := runScan(t, "--at=2031-05-01", "--", "sh", "-c", `test "$(date +%Y%m%d)" -lt 20300215`)
	if err != nil || exit != 1 || !strings.Contains(report, "works at 2030-02-14 12:00, fails at 2030-02-15 12:00\n") {
		t.Errorf("exit %d, %v\n%s", exit, err, report)
	}
}

func TestScanTellsFlakyFailuresFromTimeBombs(t *testing.T) {
	once := filepath.Join(t.TempDir(), "once")
	for name, command := range map[string]string{
		"works there the next time": `test "$(date +%Y)" -lt 2030 || test -e ` + once + ` || { touch ` + once + `; exit 1; }`,
		"fails today too":           `test "$(date +%Y)" -lt 2030 && ! test -e ` + once + `.2 || { touch ` + once + `.2; exit 1; }`,
	} {
		report, exit, err := runScan(t, "--at=2031-05-01", "--", "sh", "-c", command)
		if err != nil || exit != 0 || !strings.Contains(report, "flaky  2031-05-01") || !strings.Contains(report, "No time bombs") {
			t.Errorf("%s: exit %d, %v\n%s", name, exit, err, report)
		}
	}

	// One package that fails by chance does not hide one that fails because of the date.
	t.Setenv("ONCE", once+".3")
	dir := goModule(t, map[string]string{
		"bomb":  `if now.Year() >= 2030 { t.Fatal("bomb") }`,
		"flaky": `if _, err := os.Stat(os.Getenv("ONCE")); err != nil && now.Year() >= 2030 { os.WriteFile(os.Getenv("ONCE"), nil, 0o600); t.Fatal("flaky") }`,
	})
	report, exit, err := runScan(t, "--at=2030-01-09", "--", "go", "-C", dir, "test", "./...")
	if err != nil || exit != 1 || !strings.Contains(report, "in "+dir+"/bomb\n") || strings.Contains(report, "in "+dir+"/flaky\n") {
		t.Errorf("exit %d, %v\n%s", exit, err, report)
	}
}

func TestScanQuickRunsOncePerDate(t *testing.T) {
	runs := filepath.Join(t.TempDir(), "runs")
	report, exit, err := runScan(t, "--quick", "--at=2031-05-01", "--", "sh", "-c", `echo >>`+runs+`; test "$(date +%Y)" -lt 2030`)
	b, _ := os.ReadFile(runs)
	if err != nil || exit != 1 || len(b) != 2 || !strings.Contains(report, "FAIL   2031-05-01") {
		t.Errorf("ran %d times, exit %d, %v\n%s", len(b), exit, err, report)
	}
}

func TestScanLeavesOutPackagesThatFailToday(t *testing.T) {
	t.Setenv("ONCE", filepath.Join(t.TempDir(), "once"))
	dir := goModule(t, map[string]string{
		"fine":   ``,
		"bomb":   `if now.Year() >= 2030 { t.Fatal("bomb") }`,
		"broken": `t.Fatal("always")`,
		"chance": `if _, err := os.Stat(os.Getenv("ONCE")); err != nil { os.WriteFile(os.Getenv("ONCE"), nil, 0o600); t.Fatal("once") }
	if now.Year() >= 2030 { t.Fatal("chance") }`,
		"unbuilt": `undefined()`,
	})
	report, exit, err := runScan(t, "--at=2029-12-30", "--at=2030-01-02", "--", "go", "-C", dir, "test", "./...")
	if err != nil || exit != 1 {
		t.Errorf("exit %d, %v", exit, err)
	}
	for _, want := range []string{
		"today           fails in part. Left out of the scan:\n",
		" " + dir + "/broken (the whole package)\n",
		" bombs/unbuilt (does not build)\n",
		"ok     2029-12-30",
		"FAIL   2030-01-02",
		"in " + dir + "/bomb\n",
		"in " + dir + "/chance\n",
		"Not scanned: 2 packages failing today.",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q", want)
		}
	}
	if strings.Contains(report, "in "+dir+"/broken") || strings.Contains(report, "in "+dir+"/fine") {
		t.Error("the report blames a package that does not depend on the date")
	}
	if t.Failed() {
		t.Log(report)
	}
}

func TestScanStopsIfEveryPackageFailsToday(t *testing.T) {
	for name, body := range map[string]string{"fails": `t.Fatal("always")`, "unbuilt": `undefined()`} {
		dir := goModule(t, map[string]string{"only": body})
		report, _, err := runScan(t, "--at=2030-01-02", "--", "go", "-C", dir, "test", "./...")
		if err == nil || !strings.Contains(err.Error(), "today") || strings.Contains(report, "2030-01-02") {
			t.Errorf("%s: err = %v\n%s", name, err, report)
		}
	}
}

// A package that fails today can still have a time bomb in another test.
func TestScanLeavesOutSingleTests(t *testing.T) {
	dir := goModule(t, map[string]string{"mixed": ``, "ends": ``, "main": ``})
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name, "more_test.go"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const bomb = `
func TestBomb(t *testing.T) { if time.Now().Year() >= 2030 { t.Fatal("bomb") } }
`
	write("mixed", `package mixed
import ("testing"; "time")
func TestBroken(t *testing.T) { t.Run("sub", func(t *testing.T) { t.Fatal("always") }) }
func TestBrokenNot(t *testing.T) {}
`+bomb)
	// Each panic ends the binary, and hides what comes after it.
	write("ends", `package ends
import ("testing"; "time")
func TestPanicA(t *testing.T) { panic("a") }
func TestPanicB(t *testing.T) { panic("b") }
`+bomb)
	// No test is to blame here.
	write("main", `package main
import ("os"; "testing")
func TestMain(m *testing.M) { m.Run(); os.Exit(3) }
`)
	report, exit, err := runScan(t, "--at=2029-12-30", "--at=2030-01-02", "--", "go", "-C", dir, "test", "-skip=TestNothing", "./...")
	if err != nil || exit != 1 {
		t.Errorf("exit %d, %v", exit, err)
	}
	for _, want := range []string{
		" " + dir + "/mixed: TestBroken\n",
		" " + dir + "/ends: TestPanicA, TestPanicB\n",
		" " + dir + "/main (the whole package)\n",
		"ok     2029-12-30",
		"FAIL   2030-01-02",
		"in " + dir + "/mixed\n",
		"in " + dir + "/ends\n",
		"Not scanned: 3 tests and 1 package failing today.",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q", want)
		}
	}
	if t.Failed() {
		t.Log(report)
	}
}

func TestScanWithinIgnoresLaterFailures(t *testing.T) {
	now := time.Now()
	soon, later := now.AddDate(1, 0, 0), now.AddDate(5, 0, 0)
	for _, c := range []struct {
		name   string
		starts time.Time
		exit   int
		want   string
	}{
		{"soon", soon, 1, "Failed at 1 of 1 dates.\n"},
		{"later", later, 0, "Failed at 1 of 1 dates, but not before "},
	} {
		t.Run(c.name, func(t *testing.T) {
			report, exit, err := runScan(t, "--within=2y", "--at="+now.AddDate(6, 0, 0).Format(time.DateOnly), "--",
				"sh", "-c", fmt.Sprintf("test $(date +%%s) -lt %d", c.starts.Unix()))
			if err != nil || exit != c.exit || !strings.Contains(report, c.want) {
				t.Errorf("exit %d, want %d, %v; want %q in\n%s", exit, c.exit, err, c.want, report)
			}
			if got := strings.Contains(report, "(later than --within)"); got != (c.exit == 0) {
				t.Errorf("marked as later: %v\n%s", got, report)
			}
		})
	}
	for _, args := range [][]string{{"--within=2"}, {"--within=y"}, {"--within=-1y"}, {"--within=2h"}, {"--within=2y", "--quick"}} {
		if _, _, err := runScan(t, append(args, "--", "true")...); err == nil || !strings.Contains(err.Error(), "--within") {
			t.Errorf("%v: err = %v", args, err)
		}
	}
}

func TestDigestKeepsEveryFailure(t *testing.T) {
	short := []string{"a", "b"}
	if got := digest(short); !slices.Equal(got, short) {
		t.Errorf("a short output became %q", got)
	}

	var noise []string
	for i := range 100 {
		noise = append(noise, fmt.Sprintf("noise %d", i))
	}
	if got := digest(noise); len(got) != scanTailLines+1 || got[len(got)-1] != "noise 99" {
		t.Errorf("an output without failures became %q", got)
	}

	lines := slices.Concat([]string{"--- FAIL: TestEarly (0.00s)", "    a_test.go:1: the reason"}, noise,
		[]string{"--- FAIL: TestLate (0.00s)", "    --- FAIL: TestLate/sub (0.00s)", "        b_test.go:2: another", "FAIL\tx\t0.1s"}, noise)
	got := strings.Join(digest(lines), "\n")
	for _, want := range []string{"TestEarly", "the reason", "TestLate/sub", "another", "FAIL\tx", "more lines"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing from\n%s", want, got)
		}
	}
	if strings.Contains(got, "noise 50") {
		t.Errorf("not shortened:\n%s", got)
	}

	var many []string
	for i := range 200 {
		many = append(many, fmt.Sprintf("--- FAIL: TestMany%d (0.00s)", i), "    why")
	}
	out := digest(many)
	if got := strings.Join(out, "\n"); len(out) > 100 || !strings.Contains(got, "TestMany199") {
		t.Errorf("%d lines, or the last test is missing:\n%s", len(out), got)
	}
}

// taggedModule writes a module that only has a time bomb with -tags=special.
func taggedModule(t *testing.T) string {
	t.Helper()
	dir := goModule(t, map[string]string{"bomb": ``})
	test := "//go:build special\n\npackage bomb\n\nimport (\"testing\"; \"time\")\n\n" +
		"func TestTagged(t *testing.T) { if time.Now().Year() >= 2030 { t.Fatal(\"boom\") } }\n"
	if err := os.WriteFile(filepath.Join(dir, "bomb", "tagged_test.go"), []byte(test), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A script or make runs go itself, so go's test cache must have nothing for it: that knows
// nothing of the date.
func TestScanOfAScriptDoesNotUseTheTestCache(t *testing.T) {
	bomb := goModule(t, map[string]string{"bomb": `if now.Year() >= 2030 { t.Fatal("boom") }`})
	tagged := taggedModule(t)
	goenv := filepath.Join(t.TempDir(), "goenv")
	if err := os.WriteFile(goenv, []byte("GOFLAGS=-tags=special\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, dir, goenv, script string }{
		{"GOFLAGS in the script", bomb, "off", "GOFLAGS=-trimpath go test ./..."},
		{"go env -w", tagged, goenv, "go test ./..."},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("GOFLAGS", "")
			t.Setenv("GOENV", c.goenv)
			report, exit, err := runScan(t, "--quick", "--at=2029-05-01", "--at=2031-05-01", "--", "sh", "-c", "cd '"+c.dir+"' && "+c.script)
			if err != nil || exit != 1 || !strings.Contains(report, "ok     2029-05-01") || !strings.Contains(report, "FAIL   2031-05-01") {
				t.Errorf("exit %d, %v\n%s", exit, err, report)
			}
		})
	}
}

// A script that sets its own GOCACHE is out of reach, so a pass would mean nothing.
func TestScanRefusesCachedTestResults(t *testing.T) {
	dir := goModule(t, map[string]string{"bomb": `if now.Year() >= 2030 { t.Fatal("boom") }`})
	script := fmt.Sprintf("cd '%s' && GOCACHE='%s' go test ./...", dir, t.TempDir())
	report, _, err := runScan(t, "--quick", "--at=2031-05-01", "--", "sh", "-c", script)
	if err == nil || !strings.Contains(err.Error(), "-count=1") {
		t.Errorf("%v\n%s", err, report)
	}
}

func TestScanKeepsGoFlagsSetWithGoEnv(t *testing.T) {
	requireTool(t, "go")
	goenv := filepath.Join(t.TempDir(), "goenv")
	set := func(flags string) {
		if err := os.WriteFile(goenv, []byte("GOFLAGS="+flags+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOENV", goenv)
	dir := taggedModule(t)
	set("-exec=sudo")
	if _, _, err := runScan(t, "--quick", "--at=2031-05-01", "--", "go", "-C", dir, "test", "./..."); err == nil || !strings.Contains(err.Error(), "-exec") {
		t.Errorf("with -exec: err = %v", err)
	}
	set("-tags=special")
	report, exit, err := runScan(t, "--quick", "--at=2031-05-01", "--", "go", "-C", dir, "test", "./...")
	if err != nil || exit != 1 || !strings.Contains(report, "TestTagged") {
		t.Errorf("exit %d, %v\n%s", exit, err, report)
	}
}

// waitForPID waits for a program to write its process id to a file. The process is
// killed when the test ends.
func waitForPID(t *testing.T, file string) int {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(file)
		if s, ok := strings.CutSuffix(string(b), "\n"); ok {
			pid, err := strconv.Atoi(s)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) }) //nolint:errcheck // normally gone
			return pid
		}
	}
	t.Fatalf("nothing wrote %s", file)
	return 0
}

func TestScanGoesOnIfTheCommandLeavesAProcessBehind(t *testing.T) {
	old := scanWaitDelay
	scanWaitDelay = 100 * time.Millisecond
	defer func() { scanWaitDelay = old }()
	pids := filepath.Join(t.TempDir(), "pids")
	report, exit, err := runScan(t, "--quick", "--at=2031-05-01", "--", "sh", "-c", "sleep 600 & echo $! >>'"+pids+"'")
	b, _ := os.ReadFile(pids)
	for _, p := range strings.Fields(string(b)) {
		if pid, err := strconv.Atoi(p); err == nil {
			syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck
		}
	}
	if err != nil || exit != 0 || !strings.Contains(report, "ok     2031-05-01") {
		t.Errorf("exit %d, %v\n%s", exit, err, report)
	}
}

// Only the scan is sent the signal, as timeout and service managers do.
func TestScanStopsWhatTheCommandStarted(t *testing.T) {
	requireTool(t, "go")
	bin := filepath.Join(t.TempDir(), "epochd")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	const wait = `f := os.Getenv("PID_FILE")
	os.WriteFile(f+".new", []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
	os.Rename(f+".new", f)
	time.Sleep(10 * time.Minute)`
	dir := goModule(t, map[string]string{"slow": ``})
	test := "package slow\n\nimport (\"os\"; \"strconv\"; \"testing\"; \"time\")\n\nfunc TestSlow(t *testing.T) {\n" + wait + "\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "slow", "slow_test.go"), []byte(test), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, command := range map[string][]string{
		"go test":  {"go", "-C", dir, "test", "./..."},
		"a script": {"sh", "-c", "sleep 600 & echo $! >\"$PID_FILE\"; wait; true"},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "pid")
			var out bytes.Buffer
			scan := exec.Command(bin, append([]string{"scan", "--"}, command...)...)
			scan.Env = append(os.Environ(), "PID_FILE="+file)
			scan.Stdout, scan.Stderr = &out, &out
			if err := scan.Start(); err != nil {
				t.Fatal(err)
			}
			pid := waitForPID(t, file)
			scan.Process.Signal(syscall.SIGTERM) //nolint:errcheck // seen below
			if err := scan.Wait(); err == nil || !strings.Contains(out.String(), "interrupted") {
				t.Errorf("err = %v\n%s", err, out.String())
			}
			running := func() bool {
				_, state := parentAndState(pid)
				return state != 0 && state != 'Z'
			}
			for deadline := time.Now().Add(time.Minute); running(); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("process %d is still running", pid)
				}
			}
		})
	}
}

// epochd run passes a signal on to its command. One that is asked twice may not clean up,
// so a scan must not ask it as well. Here this test stands in for epochd run, and passes
// nothing on.
func TestScanLeavesTheCommandOfARunToIt(t *testing.T) {
	requireTool(t, "sleep")
	if file := os.Getenv("STAND_IN_FOR_RUN"); file != "" {
		signal.Notify(make(chan os.Signal, 1), syscall.SIGTERM)
		child := exec.Command("sleep", "600")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(strconv.Itoa(child.Process.Pid)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, os.Stdin) //nolint:errcheck // until the scan has asked
		child.Process.Kill()          //nolint:errcheck
		t.Logf("the command ended with %v", child.Wait())
		return
	}
	file := filepath.Join(t.TempDir(), "pid")
	run := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	run.Env = append(os.Environ(), "STAND_IN_FOR_RUN="+file)
	var out bytes.Buffer
	run.Stdout, run.Stderr = &out, &out
	stdin, err := run.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	waitForPID(t, file)
	if err := stopTree(run.Process, os.Args[0]); err != nil {
		t.Error(err)
	}
	stdin.Close() //nolint:errcheck
	if err := run.Wait(); err != nil || !strings.Contains(out.String(), "ended with signal: killed") {
		t.Errorf("%v\n%s", err, out.String())
	}
}

// writeFiles writes files, by their name below dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A go that a test runs must not start epochd again, which cannot fake a clock inside of
// a program that is traced already.
func TestScanLetsATestRunGoPrograms(t *testing.T) {
	dir := goModule(t, map[string]string{"nested": ``})
	writeFiles(t, dir, map[string]string{
		"tool/main.go": "package main\n\nimport (\"fmt\"; \"time\")\n\nfunc main() { fmt.Print(time.Now().Year() >= 2030) }\n",
		"nested/run_test.go": `package nested

import ("fmt"; "os/exec"; "testing"; "time")

func TestRunsATool(t *testing.T) {
	out, err := exec.Command("go", "run", "../tool").CombinedOutput()
	want := fmt.Sprint(time.Now().Year() >= 2030)
	if err != nil || string(out) != want { t.Fatalf("%v: got %s, want %s", err, out, want) }
}
`})
	t.Setenv("GOFLAGS", "")
	os.Unsetenv("GOFLAGS") //nolint:errcheck // t.Setenv above restores it
	report, exit, err := runScan(t, "--quick", "--at=2031-05-01", "--", "go", "-C", dir, "test", "./nested")
	if err != nil || exit != 0 || !strings.Contains(report, "ok     2031-05-01") {
		t.Errorf("exit %d, %v\n%s", exit, err, report)
	}
}

func TestScanGivesATestTheUsersGoFlags(t *testing.T) {
	t.Setenv(scanStateEnv, t.TempDir())
	t.Setenv("GOFLAGS", "'-exec=epochd run'")
	t.Setenv(scanGoFlagsEnv, "-tags=special")
	if _, err := newScanNote(); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("GOFLAGS"); got != "-tags=special" || os.Getenv(scanGoFlagsEnv) != "" {
		t.Errorf("GOFLAGS is %q", got)
	}
}

// With -json, go test says in JSON which package does not build.
func TestScanNamesUnbuiltPackagesWithJSON(t *testing.T) {
	dir := goModule(t, map[string]string{"fine": ``, "unbuilt": `undefined()`})
	report, exit, err := runScan(t, "--quick", "--at=2030-01-02", "--", "go", "-C", dir, "test", "-json", "./...")
	if err != nil || exit != 0 || !strings.Contains(report, " bombs/unbuilt (does not build)\n") || !strings.Contains(report, "Not scanned: 1 package failing today.") {
		t.Errorf("exit %d, %v\n%s", exit, err, report)
	}
}

// The scan may not call it chance if go test fails and nothing says why.
func TestScanSaysIfPartOfTheCommandDoesNotRun(t *testing.T) {
	var out bytes.Buffer
	s := &scanner{state: t.TempDir(), quick: true, out: &out}
	writeFiles(t, s.state, map[string]string{"passed-1": "/a"})
	some, err := s.leaveOut(t.Context(), nil, "something else went wrong\n")
	if err != nil || !some || strings.Contains(out.String(), "works") || !strings.Contains(out.String(), "something else went wrong") || len(s.leftOut) != 1 || s.left == "" {
		t.Errorf("%v, %v, left out %q\n%s", some, err, s.leftOut, &out)
	}
}

func TestScanRefusesCachedTestResultsWithJSON(t *testing.T) {
	const line = `{"Action":"output","Package":"a","Output":"ok  \ta\t(cached)\n"}`
	s := &scanner{}
	if _, _, err := s.try(t.Context(), exec.Command("echo", line)); err == nil || !strings.Contains(err.Error(), "-count=1") {
		t.Errorf("err = %v", err)
	}
}

func TestScanStopsIfNoTestRuns(t *testing.T) {
	dir := goModule(t, map[string]string{"a": ``, "b": ``})
	writeFiles(t, dir, map[string]string{"none/a.go": "package none\n"})
	for _, args := range [][]string{
		{"-run=Tpyo", "./..."},
		{"-run=Tpyo", "-cover", "./..."},
		{"-run=Tpyo", "-json", "./a"},
		{"./none"},
	} {
		report, _, err := runScan(t, append([]string{"--at=2030-01-02", "--", "go", "-C", dir, "test"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "runs no tests") || strings.Contains(report, "2030-01-02") {
			t.Errorf("%v: err = %v\n%s", args, err, report)
		}
	}
	// One package with a test is enough.
	report, exit, err := runScan(t, "--quick", "--at=2030-01-02", "--", "go", "-C", dir, "test", "./a", "./none")
	if err != nil || exit != 0 {
		t.Errorf("exit %d, %v\n%s", exit, err, report)
	}
}

func TestRanNoTest(t *testing.T) {
	for output, want := range map[string]bool{
		"ok  \ta\t0.1s [no tests to run]\n": true,
		"ok  \ta\t0.1s\tcoverage: 0.0% of statements [no tests to run]\n?   \tb\t[no test files]\n": true,
		"ok  \ta\t0.1s [no tests to run]\nok  \tb\t0.1s\n":                                          false,
		"PASS\n": false,
		"∅  ok (4ms)\n\nDONE 0 tests in 0.004s\n":  true,
		"✓  ok (4ms)\n\nDONE 10 tests in 0.004s\n": false,
	} {
		if got := ranNoTest(output); got != want {
			t.Errorf("ranNoTest(%q) = %v", output, got)
		}
	}
}

// Packages that run at the same time print in turns.
func TestPlainText(t *testing.T) {
	const in = `# not JSON
{"Action":"start","Package":"a"}
{"Action":"output","Package":"a","Test":"TestA","Output":"one, "}
{"Action":"output","Package":"b","Output":"FAIL\tb [build failed]\n"}
{"ImportPath":"c","Action":"build-output","Output":"c.go:1: wrong\n"}
{"Action":"output","Package":"a","Test":"TestA","Output":"two\n"}
{"Action":"pass","Package":"a","Test":"TestA"}
{"Action":"fail","Package":"b"}
{"Action":"mine","Package":"a"}
{"Action":"output","Output":"not from go"}
`
	const want = `# not JSON
FAIL	b [build failed]
{"Action":"mine","Package":"a"}
{"Action":"output","Output":"not from go"}
one, two
c.go:1: wrong
`
	if got := plainText(in); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if got := plainText(want); got != want {
		t.Errorf("changed what is plain already:\n%s", got)
	}
}

// Only a flag of go itself is in the way of a scan, not one of the test binary.
func TestScanTakesFlagsThatLookLikeExec(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	for _, command := range [][]string{
		{"go", "test", "./...", "-args", "-exec=x"},
		{"go", "test", "./...", "-executor=x"},
	} {
		s := &scanner{self: "epochd", command: command}
		if err := s.prepare(); err != nil {
			t.Errorf("%v: %v", command, err)
		}
		s.cleanup()
	}
}

func TestScanCommandKeepsFraction(t *testing.T) {
	const stamp = "2030-01-01T00:00:00.999000001Z"
	d, err := parseScanDate(stamp, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	for _, goTool := range []bool{false, true} {
		s := scanner{self: "epochd", cache: t.TempDir(), goTool: goTool, command: []string{"go", "test"}}
		cmd := s.commandAt(t.Context(), d.Time)
		if !slices.Contains(cmd.Args, "--time="+stamp) && !slices.ContainsFunc(cmd.Env, func(v string) bool {
			return strings.HasPrefix(v, "GOFLAGS=") && strings.Contains(v, "--time="+stamp+" ")
		}) {
			t.Errorf("goTool=%t: missing --time=%s", goTool, stamp)
		}
	}
}
