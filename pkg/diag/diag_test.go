package diag

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReportStringShowsHintsOnlyForProblems(t *testing.T) {
	var r Report
	r.add("fine", OK, "all good", "a hint that should not show")
	r.add("note", Info, "just a fact", "nor this one")
	r.add("odd", Warn, "something is off", "do this")
	r.add("broken", Fail, "it is broken", "and do that")
	got := r.String()
	for _, want := range []string{"[OK  ] fine", "[INFO] note", "[WARN] odd", "[FAIL] broken", "-> do this", "-> and do that", "1 check(s) failed, 1 warning(s)."} {
		if !strings.Contains(got, want) {
			t.Errorf("report is missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"should not show", "nor this one"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("report shows the hint of a check that passed (%q):\n%s", unwanted, got)
		}
	}
}

func TestReportSummary(t *testing.T) {
	var r Report
	r.add("a", OK, "", "")
	if r.Failed() || r.Warnings() != 0 || !strings.HasSuffix(r.String(), "No check failed.\n") {
		t.Errorf("a clean report should say so:\n%s", r.String())
	}
	r.add("b", Warn, "w", "h")
	if r.Failed() || r.Warnings() != 1 || !strings.Contains(r.String(), "No check failed; 1 warning(s).") {
		t.Errorf("warnings do not fail a report:\n%s", r.String())
	}
	r.add("c", Fail, "f", "h")
	if !r.Failed() {
		t.Error("a failed check should fail the report")
	}
	if c, ok := r.Find("c"); !ok || c.Status != Fail {
		t.Errorf("Find(c) = %+v, %v", c, ok)
	}
	if _, ok := r.Find("missing"); ok {
		t.Error("Find found a check that is not there")
	}
}

func TestReportMarshalsToJSON(t *testing.T) {
	var r Report
	r.add("x", Warn, "detail", "hint")
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"checks":[{"name":"x","status":"warn","detail":"detail","hint":"hint"}]}`
	if string(b) != want {
		t.Errorf("json = %s, want %s", b, want)
	}
}

func TestVersionNeverEmpty(t *testing.T) {
	if Version() == "" {
		t.Error("Version should say something, even if it is \"unknown\"")
	}
}
