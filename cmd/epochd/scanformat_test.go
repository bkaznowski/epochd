//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scanFormats scans with both formats, and returns what they say and the exit status.
func scanFormats(t *testing.T, args ...string) (scanJSON, junitSuites, int) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "scan.xml")
	var report bytes.Buffer
	old := stderr
	stderr = &report
	defer func() { stderr = old }()
	out, exit, err := runScan(t, append([]string{"--json", "--junitxml=" + file}, args...)...)
	if err != nil {
		t.Fatalf("%v\n%s", err, &report)
	}
	if !strings.Contains(report.String(), " dates.") {
		t.Errorf("the usual report is not on standard error:\n%s", &report)
	}
	var j scanJSON
	if err := json.Unmarshal([]byte(out), &j); err != nil {
		t.Fatalf("standard output is not only JSON: %v\n%s", err, out)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var x junitSuites
	if err := xml.Unmarshal(b, &x); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if j.Failed != (exit != 0) {
		t.Errorf("failed is %v, but the exit status is %d", j.Failed, exit)
	}
	failures := 0
	for _, s := range x.Suites {
		n, bad, skipped := len(s.Cases), 0, 0
		for _, c := range s.Cases {
			if c.Failure != nil {
				bad++
			}
			if c.Skipped != nil {
				skipped++
			}
		}
		if s.Tests != n || s.Failures != bad || s.Skipped != skipped {
			t.Errorf("suite %s says %d tests, %d failures, %d skipped, but has %d, %d and %d", s.Name, s.Tests, s.Failures, s.Skipped, n, bad, skipped)
		}
		failures += bad
	}
	if (failures > 0) != (exit != 0) {
		t.Errorf("the XML has %d failures, but the exit status is %d", failures, exit)
	}
	return j, x, exit
}

func TestScanFormats(t *testing.T) {
	t.Setenv("TZ", "UTC")
	y := time.Now().UTC().Year()
	dir := goModule(t, map[string]string{
		"bomb":   fmt.Sprintf(`if now.Year() >= %d { t.Error("a <b> & \"c\"") }`, y+2),
		"far":    fmt.Sprintf(`if now.Year() >= %d { t.Error("far away") }`, y+8),
		"broken": `t.Error("always")`,
	})
	j, x, exit := scanFormats(t, "--within=5y", fmt.Sprintf("--at=%d-01-15", y+1), fmt.Sprintf("--at=%d-01-15", y+10), "--", "go", "-C", dir, "test", "./...")
	if exit != 1 {
		t.Errorf("exit status %d, want 1", exit)
	}
	if len(j.TimeBombs) != 2 || len(j.Dates) != 2 || len(j.LeftOut) != 1 || j.Limit == nil {
		t.Fatalf("got %+v", j)
	}
	near, far := j.TimeBombs[0], j.TimeBombs[1]
	if near.Package != dir+"/bomb" || near.Test != "Test" || !strings.HasSuffix(near.Message, `: a <b> & "c"`) || near.Later || near.LastWorks == nil ||
		near.Fails.Format(time.DateOnly) != fmt.Sprintf("%d-01-01", y+2) {
		t.Errorf("the first time bomb is %+v", near)
	}
	if far.Package != dir+"/far" || !far.Later {
		t.Errorf("the second time bomb is %+v", far)
	}
	if j.Dates[0].Result != "ok" || j.Dates[1].Result != "fail" {
		t.Errorf("the dates are %+v", j.Dates)
	}
	if l := j.LeftOut[0]; l.Package != dir+"/broken" || l.Reason != "fails today" {
		t.Errorf("left out: %+v", l)
	}

	bombs := x.Suites[0].Cases
	if len(bombs) != 3 {
		t.Fatalf("got %+v", bombs)
	}
	if c := bombs[0]; c.Class != dir+"/bomb" || c.Name != "Test" || c.Failure == nil ||
		!strings.HasPrefix(c.Failure.Message, fmt.Sprintf("Fails from 1 January %d, in ", y+2)) || !strings.HasSuffix(c.Failure.Text, `: a <b> & "c"`) {
		t.Errorf("the first test case is %+v", c)
	}
	if c := bombs[1]; c.Skipped == nil || !strings.HasSuffix(c.Skipped.Message, "(later than --within)") {
		t.Errorf("a later time bomb is not skipped: %+v", c)
	}
	if c := bombs[2]; c.Class != dir+"/broken" || c.Skipped == nil || c.Skipped.Message != "Not scanned: fails today" {
		t.Errorf("a test that is not scanned is %+v", c)
	}
}

func TestScanFormatsOfAnotherCommand(t *testing.T) {
	y := time.Now().Year()
	command := []string{"--", "sh", "-c", fmt.Sprintf(`test "$(date +%%Y)" -lt %d || { echo "a < b"; exit 1; }`, y+4)}
	j, x, exit := scanFormats(t, append([]string{"--quick", fmt.Sprintf("--at=%d-05-01", y+5)}, command...)...)
	if exit != 1 || len(j.TimeBombs) != 1 || j.TimeBombs[0].Package != "" || j.TimeBombs[0].LastWorks != nil || j.TimeBombs[0].Note == "" || j.Output != "a < b" {
		t.Errorf("exit %d, %+v", exit, j)
	}
	if c := x.Suites[0].Cases[0]; c.Class != "command" || !strings.HasPrefix(c.Name, "sh -c test") || c.Failure == nil || c.Failure.Text != "a < b" {
		t.Errorf("the test case is %+v", c)
	}

	// Nothing found: lists are empty, not null, and there is a test that passed.
	j, x, exit = scanFormats(t, append([]string{fmt.Sprintf("--at=%d-05-01", y+1)}, command...)...)
	if exit != 0 || j.TimeBombs == nil || j.LeftOut == nil || len(j.TimeBombs) != 0 || len(x.Suites[1].Cases) != 1 || x.Suites[1].Cases[0].Skipped != nil {
		t.Errorf("exit %d, %+v, %+v", exit, j, x)
	}
}

// A result file that cannot be written is an error before the long scan, not after it.
func TestScanChecksTheFileFirst(t *testing.T) {
	out, _, err := runScan(t, "--junitxml="+filepath.Join(t.TempDir(), "none", "x.xml"), "--", "true")
	if err == nil || out != "" {
		t.Errorf("got error %v and the report %q", err, out)
	}
	if _, _, err := runScan(t, "--list", "--json"); err == nil {
		t.Error("--list with --json is no error")
	}
}

func TestScanJSONDatePrecision(t *testing.T) {
	d, err := parseScanDate("2030-01-01T00:00:00.75Z", time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	builtins, err := pickDates(scanDates(d.Time), "in-1-year")
	if err != nil {
		t.Fatal(err)
	}
	s := scanner{checked: []scanChecked{{date: d}, {date: builtins[0]}}}
	var buf bytes.Buffer
	if err := s.writeJSON(&buf, false); err != nil {
		t.Fatal(err)
	}
	var report scanJSON
	if err := json.Unmarshal(buf.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Dates) != 2 || !report.Dates[0].Time.Equal(d.Time) || report.Dates[1].Time.Nanosecond() != 0 {
		t.Errorf("expected fractional --at and whole-second built-in date, got %v", report.Dates)
	}
}
