package main

import (
	"strings"
	"testing"

	"github.com/bkaznowski/epochd/pkg/api"
)

func TestCmdShowsNamesSelectorsAndCreationTimes(t *testing.T) {
	fc, url := startFake(t)
	fc.stored = &api.TimeshiftResponse{
		ID: "abc1234", Name: "year-end", Namespace: "shop", LabelSelector: "app=billing",
		Time: "2030-12-31T00:00:00Z", CreatedAt: "2026-12-30T09:00:00Z", AppliedTo: []string{"web-abc/app"},
	}
	for _, cmd := range [][]string{{"list"}, {"get", "abc1234"}} {
		out := mustRun(t, append(cmd, "--url="+url))
		for _, want := range []string{"abc1234", "year-end", "app=billing", "2026-12-30T09:00:00Z"} {
			if !strings.Contains(out, want) {
				t.Errorf("%v does not show %q:\n%s", cmd, want, out)
			}
		}
	}

	// An older controller sends none of these. The columns must stay aligned.
	fc.stored = &api.TimeshiftResponse{ID: "abc1234", Namespace: "shop", Time: "2030-12-31T00:00:00Z"}
	lines := strings.Split(strings.TrimSpace(mustRun(t, []string{"list", "--url=" + url})), "\n")
	want := []string{"abc1234", "-", "shop", "-", "2030-12-31T00:00:00Z", "advancing", "-", "-", "-"}
	if got := strings.Fields(lines[1]); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("list row = %q, want %q", got, want)
	}

	fc.status = &api.TimeshiftStatusResponse{ID: "abc1234", Name: "year-end", Namespace: "shop"}
	if out := mustRun(t, []string{"status", "--url=" + url, "abc1234"}); !strings.Contains(out, "name: year-end") {
		t.Errorf("status does not show the name:\n%s", out)
	}
}

func TestCmdCreateWithAName(t *testing.T) {
	fc, url := startFake(t)
	args := []string{"create", "--url=" + url, "--name=year-end", "--namespace=shop", "--selector=app=billing", "--time=2030-12-31T00:00:00Z"}
	out, errOut := capture(func() {
		if err := run(args); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "year-end") || errOut != "" {
		t.Errorf("stdout %q, stderr %q", out, errOut)
	}

	fc.ignoreNames = true
	_, errOut = capture(func() {
		if err := run(args); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(errOut, "too old for names") {
		t.Errorf("an old controller dropped the name and nothing said so: %q", errOut)
	}
}

// The docs put flags after the ID, as in "epochd advance new-year --by=24h".
func TestCmdTakesFlagsAfterTheID(t *testing.T) {
	fc, url := startFake(t)
	fc.stored = &api.TimeshiftResponse{ID: "abc1234", Namespace: "shop", Time: "2030-01-01T00:00:00Z"}
	fc.status = &api.TimeshiftStatusResponse{ID: "abc1234", Namespace: "shop"}
	for _, args := range [][]string{
		{"get", "abc1234"},
		{"status", "abc1234"},
		{"update", "abc1234", "--time=2031-01-01T00:00:00Z"},
		{"advance", "abc1234", "--by=24h"},
		{"advance", "--by=24h", "abc1234"},
		{"delete", "abc1234"},
	} {
		if out := mustRun(t, append(args, "--url="+url)); !strings.Contains(out, "abc1234") {
			t.Errorf("%v printed %q", args, out)
		}
	}
	mustFail(t, []string{"delete", "--url=" + url, "abc1234", "def5678"}, `unexpected argument "def5678"`)
}
