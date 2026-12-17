//go:build linux

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bkaznowski/epochd/pkg/diag"
)

func TestDoctorPrintsAReport(t *testing.T) {
	out := captureStdout(t)
	if err := run([]string{"doctor", "--no-probe"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "platform") || !strings.Contains(out.String(), "No check failed") {
		t.Errorf("unexpected report:\n%s", out)
	}
}

func TestDoctorJSON(t *testing.T) {
	out := captureStdout(t)
	if err := run([]string{"doctor", "--no-probe", "--json"}); err != nil {
		t.Fatal(err)
	}
	var rep diag.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if _, ok := rep.Find("platform"); !ok {
		t.Errorf("no platform check in %+v", rep)
	}
}

func TestDoctorExitsNonZeroWhenACheckFails(t *testing.T) {
	captureStdout(t)
	var code int
	old := exitFunc
	exitFunc = func(c int) { code = c }
	t.Cleanup(func() { exitFunc = old })
	// A preload directory that cannot be used fails the report on any machine.
	if err := run([]string{"doctor", "--no-probe", "--preload-dir=/proc/does/not/exist"}); err != nil {
		t.Fatal(err)
	}
	if code != 1 {
		t.Errorf("exit status = %d, want 1", code)
	}
}

func TestDoctorRejectsStrayArguments(t *testing.T) {
	captureStdout(t)
	if err := run([]string{"doctor", "now"}); err == nil {
		t.Error("an unexpected argument should be an error")
	}
}
