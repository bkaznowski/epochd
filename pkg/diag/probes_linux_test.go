//go:build linux && (amd64 || arm64)

package diag

import (
	"os"
	"testing"
)

func TestRunWithoutProbesStartsNothing(t *testing.T) {
	r := Run(Options{NoProbe: true})
	for _, name := range []string{"platform", "kernel", "privileges", "ptrace_scope", "seccomp", "preload directory", "file descriptors"} {
		if _, ok := r.Find(name); !ok {
			t.Errorf("no %q check in:\n%s", name, r)
		}
	}
	for _, name := range []string{"probe: vdso mode", "probe: preload mode"} {
		if c, ok := r.Find(name); !ok || c.Status != Skip {
			t.Errorf("%s = %+v, want it skipped when probes are off", name, c)
		}
	}
}

// The probes start a real program with the clock faked, so the report must find both
// modes working here, which is also what every other test in this repository needs.
func TestRunProbesBothModes(t *testing.T) {
	r := Run(Options{})
	if c, _ := r.Find("probe: vdso mode"); c.Status != OK {
		t.Errorf("vdso probe: %+v\n%s", c, r)
	}
	// date may be a static multi-call binary the preload library cannot reach.
	if c, _ := r.Find("probe: preload mode"); c.Status != OK && c.Status != Skip {
		t.Errorf("preload probe: %+v\n%s", c, r)
	}
}

func TestPreloadDirectoryChecks(t *testing.T) {
	var r Report
	checkPreloadDir(&r, t.TempDir())
	if c, _ := r.Find("preload directory"); c.Status != OK {
		t.Errorf("a temporary directory should be fine: %+v", c)
	}
	r = Report{}
	checkPreloadDir(&r, "/proc/does/not/exist")
	if c, _ := r.Find("preload directory"); c.Status != Fail || c.Hint == "" {
		t.Errorf("an unusable directory should fail with a hint: %+v", c)
	}
}

func TestReadTrimDropsTheNULThatProcFilesEnd(t *testing.T) {
	path := t.TempDir() + "/attr"
	if err := os.WriteFile(path, []byte("unconfined\x00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readTrim(path); got != "unconfined" {
		t.Errorf("readTrim = %q, want %q", got, "unconfined")
	}
}
