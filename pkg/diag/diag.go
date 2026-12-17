// Package diag checks whether this machine, user and sandbox can run epochd's fake
// clock, and says what to change when it cannot. It is what `faketimectl doctor`
// prints, what faketime.Diagnose returns, and what to paste into a bug report.
//
// The checks read what the kernel exposes (ptrace_scope, capabilities, seccomp, the
// security modules, whether the temporary directory may hold an executable library)
// and then, unless told not to, run one real probe per mode: a short-lived program
// is started with its clock faked a couple of days ahead, and what it prints is
// compared with what was asked for. A probe is the only check that cannot be wrong
// about a seccomp profile or a security module that the reading checks cannot see
// through.
//
// A Report is plain data and prints well as text or JSON. This file is portable;
// the checks themselves are Linux only, and on any other platform Run reports that.
package diag

import (
	"fmt"
	"strings"
	"time"
)

// Status is how a Check turned out.
type Status string

const (
	// OK means the check passed.
	OK Status = "ok"
	// Warn means something that may cause trouble, but does not by itself stop the
	// clock from being faked.
	Warn Status = "warn"
	// Fail means something that will stop a mode from working here.
	Fail Status = "fail"
	// Info is a fact worth having in a bug report; it is neither good nor bad.
	Info Status = "info"
	// Skip means the check did not run, and Detail says why.
	Skip Status = "skip"
)

// Check is one finding.
type Check struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	// Detail is what was found, in a sentence.
	Detail string `json:"detail"`
	// Hint says what to change, for a Warn or Fail. It is empty otherwise.
	Hint string `json:"hint,omitempty"`
}

// Report is the outcome of Run.
type Report struct {
	// Checks are in the order they ran.
	Checks []Check `json:"checks"`
}

// Options controls Run.
type Options struct {
	// NoProbe skips the live probes, which start a short program under each mode.
	// Without them nothing is started and nothing needs ptrace, but the report
	// cannot tell whether the modes work, only what might stop them.
	NoProbe bool
	// TmpDir is where the preload library would be extracted: the directory given to
	// faketime.WithPreloadDir. Empty means os.TempDir().
	TmpDir string
	// Timeout bounds each probe. Zero means ten seconds.
	Timeout time.Duration
}

func (o Options) timeout() time.Duration {
	if o.Timeout > 0 {
		return o.Timeout
	}
	return 10 * time.Second
}

// Failed reports whether any check failed.
func (r Report) Failed() bool { return r.count(Fail) > 0 }

// Warnings is the number of checks that warn.
func (r Report) Warnings() int { return r.count(Warn) }

func (r Report) count(s Status) int {
	n := 0
	for _, c := range r.Checks {
		if c.Status == s {
			n++
		}
	}
	return n
}

// Find returns the check called name, and whether there is one.
func (r Report) Find(name string) (Check, bool) {
	for _, c := range r.Checks {
		if c.Name == name {
			return c, true
		}
	}
	return Check{}, false
}

// String formats the report for a terminal or a bug report: one line per check, with
// the hint indented under it, and a summary line at the end.
func (r Report) String() string {
	var b strings.Builder
	width := 0
	for _, c := range r.Checks {
		width = max(width, len(c.Name))
	}
	for _, c := range r.Checks {
		fmt.Fprintf(&b, "[%-4s] %-*s  %s\n", strings.ToUpper(string(c.Status)), width, c.Name, c.Detail)
		if c.Hint != "" && (c.Status == Warn || c.Status == Fail) {
			fmt.Fprintf(&b, "       %-*s  -> %s\n", width, "", c.Hint)
		}
	}
	switch {
	case r.Failed():
		fmt.Fprintf(&b, "\n%d check(s) failed, %d warning(s).\n", r.count(Fail), r.Warnings())
	case r.Warnings() > 0:
		fmt.Fprintf(&b, "\nNo check failed; %d warning(s).\n", r.Warnings())
	default:
		b.WriteString("\nNo check failed.\n")
	}
	return b.String()
}

func (r *Report) add(name string, s Status, detail, hint string) {
	r.Checks = append(r.Checks, Check{Name: name, Status: s, Detail: detail, Hint: hint})
}
