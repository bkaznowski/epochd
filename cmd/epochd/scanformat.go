//go:build linux

package main

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
	"time"
)

// The result of a scan for other programs: --json and --junitxml.

// scanJSON is what --json prints. Its fields are described in docs/cli.html.
type scanJSON struct {
	Command   []string       `json:"command"`
	Started   time.Time      `json:"started"`
	Limit     *time.Time     `json:"limit,omitempty"`
	Failed    bool           `json:"failed"`
	TimeBombs []scanJSONBomb `json:"time_bombs"`
	Dates     []scanJSONDate `json:"dates"`
	LeftOut   []scanJSONLeft `json:"not_scanned"`
	Output    string         `json:"output,omitempty"`
}

type scanJSONBomb struct {
	Package    string     `json:"package,omitempty"`
	Test       string     `json:"test,omitempty"`
	Message    string     `json:"message,omitempty"`
	Fails      time.Time  `json:"fails"`
	LastWorks  *time.Time `json:"last_works,omitempty"`
	WorksAgain bool       `json:"works_again_next_day"`
	Later      bool       `json:"after_limit"`
	Note       string     `json:"note,omitempty"`
}

type scanJSONDate struct {
	Name   string    `json:"name"`
	Time   time.Time `json:"time"`
	Why    string    `json:"why"`
	Result string    `json:"result"`
}

type scanJSONLeft struct {
	Package string `json:"package"`
	Test    string `json:"test,omitempty"`
	Reason  string `json:"reason"`
}

// eachTest calls fn for every test of every finding. The test is empty if it is not known,
// and so is the package.
func (s *scanner) eachTest(fn func(f scanFinding, place string, t scanFailed)) {
	for _, f := range s.findings {
		if len(f.dirs) == 0 {
			fn(f, "", scanFailed{})
		}
		for i, d := range f.dirs {
			tests := f.testsIn(i)
			if len(tests) == 0 {
				tests = []scanFailed{{}}
			}
			for _, t := range tests {
				fn(f, relative(d), t)
			}
		}
	}
}

func (s *scanner) writeJSON(w io.Writer, failed bool) error {
	r := scanJSON{
		Command: s.command, Started: s.now.Truncate(time.Second), Failed: failed,
		TimeBombs: []scanJSONBomb{}, Dates: []scanJSONDate{}, LeftOut: []scanJSONLeft{}, // not null
		Output: s.printedDigest(),
	}
	if !s.limit.IsZero() {
		limit := s.limit.Truncate(time.Second)
		r.Limit = &limit
	}
	s.eachTest(func(f scanFinding, place string, t scanFailed) {
		b := scanJSONBomb{
			Package: place, Test: t.name, Message: t.why,
			Fails: f.fails.Truncate(time.Second), WorksAgain: f.once, Later: f.late, Note: f.note,
		}
		if !f.works.IsZero() {
			works := f.works.Truncate(time.Second)
			b.LastWorks = &works
		}
		r.TimeBombs = append(r.TimeBombs, b)
	})
	for _, c := range s.checked {
		r.Dates = append(r.Dates, scanJSONDate{c.date.Name, c.date.Time.Truncate(time.Second), c.date.Why, strings.ToLower(c.verdict)})
	}
	for _, l := range s.leftOut {
		r.LeftOut = append(r.LeftOut, scanJSONLeft{l.place, l.test, l.reason})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(r)
}

type junitSuites struct {
	XMLName xml.Name     `xml:"testsuites"`
	Suites  []junitSuite `xml:"testsuite"`
}

type junitSuite struct {
	Name     string      `xml:"name,attr"`
	Tests    int         `xml:"tests,attr"`
	Failures int         `xml:"failures,attr"`
	Errors   int         `xml:"errors,attr"`
	Skipped  int         `xml:"skipped,attr"`
	Time     string      `xml:"time,attr"`
	Stamp    string      `xml:"timestamp,attr"`
	Cases    []junitCase `xml:"testcase"`
}

type junitCase struct {
	Class   string        `xml:"classname,attr"`
	Name    string        `xml:"name,attr"`
	Time    string        `xml:"time,attr"`
	Failure *junitProblem `xml:"failure"`
	Skipped *junitProblem `xml:"skipped"`
}

type junitProblem struct {
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

// writeJUnit writes two suites. One has the time bombs, as failures, or as skipped if they
// start after the limit. The other has the dates, so that a scan that finds nothing has
// tests that passed. A date is never a failure itself: that would count each bomb twice.
func (s *scanner) writeJUnit(w io.Writer) error {
	seconds := func(d time.Duration) string { return fmt.Sprintf("%.3f", d.Seconds()) }
	stamp := s.now.UTC().Format("2006-01-02T15:04:05")
	bombs := junitSuite{Name: "Time bombs", Time: seconds(0), Stamp: stamp}
	add := func(place, test string, failure, skipped *junitProblem) {
		if place == "" {
			place = "command"
			test = shorten(strings.Join(s.command, " "), 200)
		} else if test == "" {
			test = "the whole package"
		}
		bombs.Tests++
		if failure != nil {
			bombs.Failures++
		} else {
			bombs.Skipped++
		}
		bombs.Cases = append(bombs.Cases, junitCase{place, test, seconds(0), failure, skipped})
	}
	s.eachTest(func(f scanFinding, place string, t scanFailed) {
		msg := "Fails " + f.when() + ", " + away(s.now, f.fails)
		if f.once {
			msg += ", works again a day later"
		}
		if f.note != "" {
			msg += ", " + f.note
		}
		p := &junitProblem{Message: msg, Text: t.why}
		if place == "" {
			p.Text = s.printedDigest()
		}
		if f.late {
			p.Message += " (later than --within)"
			add(place, t.name, nil, p)
		} else {
			add(place, t.name, p, nil)
		}
	})
	for _, l := range s.leftOut {
		add(l.place, l.test, nil, &junitProblem{Message: "Not scanned: " + l.reason})
	}

	dates := junitSuite{Name: "Dates", Tests: len(s.checked), Stamp: stamp}
	var took time.Duration
	for _, c := range s.checked {
		took += c.took
		k := junitCase{Class: "dates", Name: c.date.Name + " " + c.date.Time.Format("2006-01-02 15:04"), Time: seconds(c.took)}
		switch c.verdict {
		case "FAIL":
			k.Skipped = &junitProblem{Message: "Fails at this date, see the time bombs"}
		case "flaky":
			k.Skipped = &junitProblem{Message: "Flaky: the failure is not due to the date"}
		}
		if k.Skipped != nil {
			dates.Skipped++
		}
		dates.Cases = append(dates.Cases, k)
	}
	dates.Time = seconds(took)

	if _, err := io.WriteString(w, xml.Header); err != nil {
		return err
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(junitSuites{Suites: []junitSuite{bombs, dates}}); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n")
	return err
}

// printedDigest is what a command printed when it failed, if its tests are not known.
func (s *scanner) printedDigest() string {
	if s.printed == "" {
		return ""
	}
	return shorten(strings.Join(digest(strings.Split(strings.TrimRight(s.printed, "\n"), "\n")), "\n"), 20_000)
}
