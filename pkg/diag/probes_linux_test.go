//go:build linux && (amd64 || arm64)

package diag

import (
	"github.com/bkaznowski/epochd/internal/preload"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

// Preload mode creates the directory it is given, so one that does not exist is no failure.
func TestPreloadDirectoryThatDoesNotExistYet(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "not", "yet")
	var r Report
	checkPreloadDir(&r, missing)
	if c, _ := r.Find("preload directory"); c.Status != OK || !strings.Contains(c.Detail, missing) {
		t.Errorf("a directory that can be created should be fine: %+v", c)
	}
	if left, _ := os.ReadDir(base); len(left) != 0 {
		t.Errorf("the check left %v behind", left)
	}

	// Nothing can be created there: below a file, and at the end of a broken link.
	file, link := filepath.Join(base, "file"), filepath.Join(base, "link")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere/at/all", link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(file, "x"), link, filepath.Join(base, "a b")} {
		r = Report{}
		checkPreloadDir(&r, dir)
		if c, _ := r.Find("preload directory"); c.Status != Fail || c.Hint == "" {
			t.Errorf("%s should fail with a hint: %+v", dir, c)
		}
	}

	// $TMPDIR is not created.
	t.Setenv("TMPDIR", missing)
	r = Report{}
	checkPreloadDir(&r, "")
	if c, _ := r.Find("preload directory"); c.Status != Fail {
		t.Errorf("a TMPDIR that does not exist should fail: %+v", c)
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

// A program on a preload clock hands that clock to what it starts. The probe of the vDSO mode
// must not, or it reads that clock and reports that the mode does not work.
func TestVDSOProbeOnAPreloadClock(t *testing.T) {
	pre, err := preload.New(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	defer pre.Close() //nolint:errcheck
	cmd := exec.Command("true")
	if err := pre.StartUnchecked(cmd); err != nil {
		t.Fatal(err)
	}
	cmd.Wait() //nolint:errcheck // it was only for its environment
	for _, kv := range cmd.Env {
		if name, value, _ := strings.Cut(kv, "="); name == "LD_PRELOAD" || strings.HasPrefix(name, "EPOCHD_") {
			t.Setenv(name, value)
		}
	}
	if os.Getenv("LD_PRELOAD") == "" {
		t.Fatal("this test did not get the preload clock")
	}
	r := Run(Options{})
	if c, _ := r.Find("probe: vdso mode"); c.Status != OK {
		t.Errorf("vdso probe: %+v", c)
	}
}
