//go:build linux

package main

import (
	"cmp"
	"fmt"
	"html"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// scanGitHubEnv names a directory for the GitHub Action's files: summary.md for the page
// of the job, and annotations, with one time bomb per line: "near" or "later", a tab, and
// a message. It is not a flag so that the action also works with a version without it.
const scanGitHubEnv = "EPOCHD_SCAN_GITHUB"

// scanFinding is a time bomb, as told to the user at the end of a scan.
type scanFinding struct {
	fails time.Time    // the first day it fails, or if unknown, a time it fails at
	works time.Time    // the last time it works; zero if the first day is unknown
	note  string       // why the first day is unknown
	once  bool         // it works again a day later
	late  bool         // it starts after the limit
	dirs  []string     // the packages, if known
	tests []scanFailed // the tests; one without a name if its package failed for another reason
}

// scanFailed is a test that failed. It has no name if only the package is known, and no
// package either if the command is not the go tool.
type scanFailed struct {
	dir, name string
	why       string // the first line it logged, or its panic
}

// scanChecked is the outcome at one date.
type scanChecked struct {
	date    scanDate
	verdict string // ok, FAIL or flaky
	took    time.Duration
}

// scanLeftOut is a test that is not scanned, or a package if it has no name.
type scanLeftOut struct{ place, test, reason string }

// logLine matches a line that a test logged, such as "    a_test.go:12: message".
var logLine = regexp.MustCompile(`^\s+(\S+\.go:\d+: )(.*)$`)

// runningTest matches the line with which go test -v says which test the next lines are from.
var runningTest = regexp.MustCompile(`^=== (?:RUN|NAME|CONT|PAUSE) +(\S*)$`)

// anyFailed matches the line for a failed test or subtest.
var anyFailed = regexp.MustCompile(`^(\s*)--- FAIL: (\S+) \(`)

// failedInLine matches the end of one that comes after what a test printed without a newline.
var failedInLine = regexp.MustCompile(`^\S.*(--- FAIL: \S+ \(\d+\.\d\ds\))$`)

// errorMarks removes the characters with which the testing package marks its own lines, and
// errors, for go test -json.
var errorMarks = strings.NewReplacer("\x16", "", "\x0e", "", "\x0f", "")

// failedIn returns the tests that failed, given what the test binaries printed.
//
// What a test logged comes after the line that says it failed, together with that of its
// subtests. With -v, it comes before, as the test runs.
func failedIn(outputs map[string]string, dirs []string) []scanFailed {
	var tests []scanFailed
	for _, d := range dirs {
		first := len(tests)
		running := map[string][]string{} // what each test or subtest logged before it ended
		failed := map[string][]string{}  // what is known of each failed test, with its subtests
		name, ended := "", false         // the test that the next lines are from
		marked := strings.Contains(outputs[d], mark)
		for _, l := range strings.Split(markedLines(outputs[d]), "\n") {
			own := !marked || strings.HasPrefix(l, mark) // the testing package's, or it looks so
			l = errorMarks.Replace(l)
			if m := failedInLine.FindStringSubmatch(l); m != nil && !marked {
				l = m[1]
			}
			if m := runningTest.FindStringSubmatch(l); m != nil && own {
				if m[1] == "" && ended {
					continue // the panic that ended the test may come yet
				}
				name, ended = m[1], false
				continue
			}
			if m := anyFailed.FindStringSubmatch(l); m != nil && own {
				test, _, sub := strings.Cut(m[2], "/")
				// Otherwise the test has logged the output of another go test.
				if m[1] == "" || sub && ended && test == name {
					failed[test] = append(failed[test], running[m[2]]...)
					delete(running, m[2])
					if !sub && !hasTest(tests, scanFailed{dir: d, name: test}) { // with -count, it can fail twice
						tests = append(tests, scanFailed{dir: d, name: test})
					}
					name, ended = test, true
					continue
				}
			}
			switch {
			case name == "":
			case !ended:
				running[name] = append(running[name], l)
			case l != "" && l[0] != ' ' && l[0] != '\t' && !strings.HasPrefix(l, "panic: "):
				name = "" // the binary's own output
			default:
				failed[name] = append(failed[name], l)
			}
		}
		for i := first; i < len(tests); i++ {
			tests[i].why = shorten(firstMessage(failed[tests[i].name]), 200)
		}
	}
	return tests
}

// firstMessage returns the first line that a test logged, or its panic.
func firstMessage(lines []string) string {
	place := ""
	for i, l := range lines {
		if strings.HasPrefix(l, "panic: ") {
			return l
		}
		m := logLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		text := m[2]
		if strings.TrimSpace(text) == "" {
			text = textBelow(lines[i+1:])
		}
		if text != "" {
			return m[1] + text
		}
		if place == "" {
			place = strings.TrimSpace(m[1])
		}
	}
	return place
}

// textBelow returns what to show of a message that starts with an empty line. Those of
// testify do. They have several fields, of which Error says what is wrong.
func textBelow(lines []string) string {
	first := ""
	for i, l := range lines {
		if logLine.MatchString(l) || anyFailed.MatchString(l) || strings.HasPrefix(l, "panic: ") {
			break
		}
		text := strings.TrimSpace(l)
		if e, ok := strings.CutPrefix(text, "Error:"); ok {
			// The field goes on in lines that have spaces in place of its name.
			parts := []string{strings.TrimSpace(e)}
			for _, l := range lines[i+1:] {
				name, more, ok := strings.Cut(strings.TrimLeft(l, " "), "\t")
				if ok && name == "" {
					name, more, ok = strings.Cut(more, "\t")
				}
				more = strings.TrimSpace(more)
				if !ok || strings.TrimSpace(name) != "" || more == "" {
					break
				}
				parts = append(parts, more)
			}
			return strings.TrimSpace(strings.Join(parts, " "))
		}
		if first == "" && !strings.HasPrefix(text, "Error Trace:") {
			first = text
		}
	}
	return first
}

func shorten(s string, most int) string {
	if r := []rune(s); len(r) > most {
		return string(r[:most]) + "..."
	}
	return s
}

// when says when the time bomb goes off.
func (f scanFinding) when() string {
	const day = "2 January 2006"
	switch {
	case f.works.IsZero():
		return "by " + f.fails.Format(day)
	case f.once:
		return "on " + f.fails.Format(day)
	}
	return "from " + f.fails.Format(day)
}

// away says how far t is from now.
func away(now, t time.Time) string {
	if !t.After(now) {
		return "in the past"
	}
	months := 0
	for !now.AddDate(0, months+1, 0).After(t) {
		months++
	}
	switch {
	case months >= 24:
		return "in " + count(months/12, "year")
	case months >= 2:
		return "in " + count(months, "month")
	}
	return "in " + count(int(t.Sub(now).Hours()/24), "day")
}

// places returns the packages to blame, or the command if they are unknown.
func (s *scanner) places(f scanFinding) []string {
	if len(f.dirs) == 0 {
		return []string{shorten(strings.Join(s.command, " "), 100)}
	}
	var out []string
	for _, d := range f.dirs {
		out = append(out, relative(d))
	}
	return out
}

// testsIn returns the tests of f in the i-th of its places. If none is known, that is
// empty, or has one without a name that says why the package failed.
func (f scanFinding) testsIn(i int) []scanFailed {
	var out, whole []scanFailed
	for _, t := range f.tests {
		switch {
		case t.dir != f.dirs[i]:
		case t.name != "":
			out = append(out, t)
		case t.why != "":
			whole = append(whole, t)
		}
	}
	if len(out) == 0 {
		return whole
	}
	return out
}

// printFindings ends the report with each time bomb.
func (s *scanner) printFindings() {
	const most = 10 // tests per package
	if len(s.findings) == 0 {
		return
	}
	fmt.Fprintf(s.out, "\nTime bombs, by the day they start to fail:\n")
	for _, f := range s.findings {
		more := ""
		if f.once {
			more += ", works again a day later"
		}
		if f.note != "" {
			more += ", " + f.note
		}
		if f.late {
			more += " (later than --within, so no error)"
		}
		fmt.Fprintf(s.out, "\n  Fails %s, %s%s\n", f.when(), away(s.now, f.fails), more)
		for i, p := range s.places(f) {
			fmt.Fprintf(s.out, "    %s\n", p)
			tests := f.testsIn(i)
			for _, t := range tests[:min(len(tests), most)] {
				if t.name != "" {
					fmt.Fprintf(s.out, "      %s\n", t.name)
				}
				if t.why != "" {
					fmt.Fprintf(s.out, "        %s\n", t.why)
				}
			}
			if n := len(tests) - most; n > 0 {
				fmt.Fprintf(s.out, "      and %s more\n", count(n, "test"))
			}
		}
	}
}

// writeGitHub writes the files that scanGitHubEnv describes.
func (s *scanner) writeGitHub(dir string) error {
	var notes strings.Builder
	for _, f := range s.findings {
		kind := "near"
		if f.late {
			kind = "later"
		}
		for i, p := range s.places(f) {
			tests := f.testsIn(i)
			who, verb, why := p, "fails", ""
			if len(tests) > 0 {
				var names []string
				for _, t := range tests {
					names = append(names, t.name)
				}
				if names[0] != "" {
					who = shortList(names) + " in " + p
				}
				if len(tests) > 1 {
					verb = "fail"
				} else if tests[0].why != "" {
					why = ": " + tests[0].why
				}
			}
			msg := fmt.Sprintf("%s %s %s, %s%s", who, verb, f.when(), away(s.now, f.fails), why)
			fmt.Fprintf(&notes, "%s\t%s\n", kind, strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(msg))
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "annotations"), []byte(notes.String()), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "summary.md"), []byte(s.markdown()), 0o600)
}

// code formats text for a table in Markdown.
func code(text string) string {
	return "<code>" + strings.NewReplacer("|", "&#124;", "\r", " ", "\n", " ").Replace(html.EscapeString(text)) + "</code>"
}

// markdown is the report for the page of a GitHub job: first what to do something
// about, then the rest.
func (s *scanner) markdown() string {
	const most = 100 // rows
	var b strings.Builder
	near, late := 0, 0
	s.eachTest(func(f scanFinding, _ string, _ scanFailed) {
		if f.late {
			late++
		} else {
			near++
		}
	})
	const layout = "2 January 2006"
	switch {
	case near > 0 && late > 0:
		fmt.Fprintf(&b, "### ❌ %s, and %d later\n\n", count(near, "time bomb"), late)
	case near > 0:
		fmt.Fprintf(&b, "### ❌ %s\n\n", count(near, "time bomb"))
	case late > 0:
		fmt.Fprintf(&b, "### ⚠️ %s, none before %s\n\n", count(late, "time bomb"), s.limit.Format(layout))
	default:
		fmt.Fprintf(&b, "### ✅ No time bombs found\n\n")
	}
	fmt.Fprintf(&b, "%s ran with the clock set to %s.", code(shorten(strings.Join(s.command, " "), 200)), count(len(s.checked), "date"))
	if len(s.findings) > 0 {
		// Without go test there is only the command, which is named above.
		detailed := slices.ContainsFunc(s.findings, func(f scanFinding) bool { return len(f.dirs) > 0 })
		b.WriteString(" It works today, but fails later:\n\n")
		if detailed {
			b.WriteString("| | Fails | Package | Test | Message |\n|---|---|---|---|---|\n")
		} else {
			b.WriteString("| | Fails |\n|---|---|\n")
		}
		rows, left := 0, 0
		for _, f := range s.findings {
			mark := "❌"
			if f.late {
				mark = "⚠️"
			}
			when := "**" + f.when() + "**, " + away(s.now, f.fails)
			if f.once {
				when += ", and works again a day later"
			}
			if f.note != "" {
				when += "<br>" + html.EscapeString(f.note)
			}
			for i, p := range s.places(f) {
				tests := f.testsIn(i)
				if len(tests) == 0 {
					tests = []scanFailed{{}}
				}
				for _, t := range tests {
					if rows++; rows > most {
						left++
						continue
					}
					name, why := "", ""
					if t.name != "" {
						name = code(t.name)
					}
					if t.why != "" {
						why = code(t.why)
					}
					fmt.Fprintf(&b, "| %s | %s |", mark, when)
					if detailed {
						fmt.Fprintf(&b, " %s | %s | %s |", code(p), name, why)
					}
					b.WriteString("\n")
				}
			}
		}
		b.WriteString("\n")
		if left > 0 {
			fmt.Fprintf(&b, "%d more are in the full report.\n\n", left)
		}
		if late > 0 {
			fmt.Fprintf(&b, "⚠️ starts after %s, the limit set with `within`, so it does not fail the job.\n\n", s.limit.Format(layout))
		}
	} else {
		b.WriteString("\n\n")
	}
	if s.printed != "" {
		fmt.Fprintf(&b, "What it printed when it failed:\n<pre>\n%s\n</pre>\n\n", html.EscapeString(s.printedDigest()))
	}
	if s.left != "" {
		fmt.Fprintf(&b, "**Not scanned:** %s failing today. The full report names them.\n\n", s.left)
	}
	b.WriteString("<details><summary>The dates</summary>\n\n| Result | Date | Why this date |\n|---|---|---|\n")
	marks := map[string]string{"ok": "✅ works", "FAIL": "❌ fails", "flaky": "❔ not due to the date"}
	slices.SortStableFunc(s.checked, func(a, b scanChecked) int { return a.date.Time.Compare(b.date.Time) })
	for _, c := range s.checked {
		fmt.Fprintf(&b, "| %s | %s | %s |\n", marks[c.verdict], c.date.Time.Format(layout+", 15:04"), c.date.Why)
	}
	b.WriteString("\n</details>\n")
	return b.String()
}

// addHidden adds the tests that failed at a date and are in no finding yet. The search looks
// for the first failure of a package, so it does not find the day of those that start later.
func (s *scanner) addHidden(failures []scanFailure) {
	for _, f := range failures {
		hidden := map[scanFailed][]scanFailed{} // by package, and whether late
		for _, t := range withoutTests(f.tests, s.flaky) {
			known := slices.ContainsFunc(s.findings, func(e scanFinding) bool { return hasTest(e.tests, t) })
			first := slices.ContainsFunc(s.findings, func(e scanFinding) bool { return !e.works.IsZero() && slices.Contains(e.dirs, t.dir) })
			if known || t.name == "" || !first {
				continue // if the start was not found, the finding for that says so
			}
			key := scanFailed{dir: t.dir}
			if s.startsLate(t, f.date.Time) {
				key.why = "late"
			}
			hidden[key] = append(hidden[key], t)
		}
		byName := func(a, b scanFailed) int { return cmp.Or(strings.Compare(a.dir, b.dir), strings.Compare(a.why, b.why)) }
		for _, k := range slices.SortedFunc(maps.Keys(hidden), byName) {
			h := finding(f.fails, hidden[k])
			h.late = k.why != ""
			h.note = "but not the first in its package, so the day is not known"
			s.findings = append(s.findings, h)
		}
	}
}

// startsLate reports whether t, which fails at the date by, is known to start only after the
// limit: it was seen to work there, or its whole package started later.
func (s *scanner) startsLate(t scanFailed, by time.Time) bool {
	worked := func(p scanPass) bool { return p.at.Before(by) && s.late(p.at) }
	return slices.ContainsFunc(s.worked, func(p scanPass) bool { return hasTest(p.tests, t) && worked(p) }) ||
		slices.ContainsFunc(s.passes, func(p scanPass) bool { return covers(dirsOf(p.tests), []string{t.dir}) && worked(p) }) ||
		slices.ContainsFunc(s.findings, func(e scanFinding) bool {
			return e.late && !e.once && !e.works.IsZero() && !e.fails.After(by) && slices.Contains(e.dirs, t.dir)
		})
}

// sortFindings puts those first that go off first.
func (s *scanner) sortFindings() {
	slices.SortStableFunc(s.findings, func(a, b scanFinding) int { return a.fails.Compare(b.fails) })
}
