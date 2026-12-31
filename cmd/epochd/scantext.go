//go:build linux

package main

import (
	"encoding/json"
	"regexp"
	"strings"
)

// What go test prints, made readable for the rest of the scan.

// goTestEvent is a line that go test -json prints.
type goTestEvent struct {
	Action     string
	Test       string
	Package    string
	ImportPath string // in place of Package, for the output of a build
	Output     string
}

// goTestActions are those of a goTestEvent, and whether it is the last of its package,
// if it is not of a test in it.
var goTestActions = map[string]bool{
	"start": false, "run": false, "pause": false, "cont": false, "bench": false, "output": false, "attr": false, "artifacts": false,
	"pass": true, "fail": true, "skip": true, "build-output": false, "build-fail": true,
}

// plainText turns the output of go test -json into that of go test. Lines that are not
// from go test -json stay as they are.
func plainText(output string) string {
	if !strings.Contains(output, `"Action":"`) {
		return output
	}
	var b strings.Builder
	// Packages that run at the same time print in turns, and not always whole lines.
	texts := map[string]*strings.Builder{}
	var order []string
	flush := func(pkg string) {
		if t := texts[pkg]; t != nil {
			b.WriteString(t.String())
			t.Reset()
		}
	}
	for line := range strings.SplitAfterSeq(output, "\n") {
		var e goTestEvent
		last, known := false, false
		if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &e) == nil {
			last, known = goTestActions[e.Action]
		}
		pkg := e.Package + e.ImportPath
		if !known || pkg == "" {
			b.WriteString(line)
			continue
		}
		if texts[pkg] == nil {
			texts[pkg] = &strings.Builder{}
			order = append(order, pkg)
		}
		texts[pkg].WriteString(e.Output)
		if last && e.Test == "" {
			flush(pkg)
		}
	}
	for _, pkg := range order {
		flush(pkg)
	}
	return b.String()
}

// packageLine matches the line of a package that passed, and emptyPackage that of one in
// which no test ran.
var (
	packageLine  = regexp.MustCompile(`(?m)^ok  \t\S+\t.*$`)
	emptyPackage = regexp.MustCompile(`\[no tests to run\]$`)
)

// gotestsumEmpty matches the last line of gotestsum if it ran no test.
var gotestsumEmpty = regexp.MustCompile(`(?m)^DONE (?:\d+ runs, )?0 tests in `)

// ranNoTest reports whether output, of a go test that passed, says that no test ran.
func ranNoTest(output string) bool {
	if gotestsumEmpty.MatchString(output) {
		return true
	}
	lines := packageLine.FindAllString(output, -1)
	for _, l := range lines {
		if !emptyPackage.MatchString(l) {
			return false
		}
	}
	return len(lines) > 0
}
