//go:build linux

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runScan runs scan with a real faketimectl binary, and returns its report, the
// status it exited with and its error.
func runScan(t *testing.T, args ...string) (report string, exit int, err error) {
	t.Helper()
	requireTool(t, "go")
	bin := filepath.Join(t.TempDir(), "faketimectl")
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
		{"--only=nope", "--", "true"},
		{"--at=soon", "--", "true"},
		{},
	} {
		if err := run(append([]string{"scan"}, args...)); err == nil {
			t.Errorf("scan %v: want an error", args)
		}
	}
}
