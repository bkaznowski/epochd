//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A pipe after the command must not hide the exit status of the scan.
func TestScanActionFailsWithAPipeInTheCommand(t *testing.T) {
	requireTool(t, "bash")
	dir := t.TempDir()
	// Stands in for an epochd that finds a time bomb, or does not.
	epochd := filepath.Join(dir, "epochd")
	script := "#!/bin/sh\n[ \"$1\" = scan ] || exit 0\n" +
		"case \"$*\" in *bomb*) echo 'Failed at 1 of 1 dates.'; exit 1;; esac\necho 'No time bombs found at 1 dates.'\n"
	if err := os.WriteFile(epochd, []byte(script), 0o700); err != nil { //nolint:gosec // it is run
		t.Fatal(err)
	}
	for command, want := range map[string]struct {
		ok   bool
		line string
	}{
		"bomb":       {false, "::error title=Time bomb::"},
		"bomb | cat": {false, "::error title=Time bomb::"},
		"fine | cat": {true, "No time bombs found"},
	} {
		cmd := exec.Command("bash", "../../scripts/scan-action.sh")
		cmd.Env = append(os.Environ(), "SCAN_EPOCHD="+epochd, "SCAN_COMMAND="+command, "RUNNER_TEMP="+dir, "GITHUB_STEP_SUMMARY=", "GITHUB_OUTPUT=")
		out, err := cmd.CombinedOutput()
		if (err == nil) != want.ok || !strings.Contains(string(out), want.line) {
			t.Errorf("%s: %v\n%s", command, err, out)
		}
	}
}

// Only the first of several commands would be scanned, so the action refuses them.
func TestScanActionRefusesSeveralCommands(t *testing.T) {
	requireTool(t, "bash")
	dir := t.TempDir()
	epochd := filepath.Join(dir, "epochd")
	script := "#!/bin/sh\n[ \"$1\" = scan ] || exit 0\necho 'No time bombs found at 1 dates.'\n"
	if err := os.WriteFile(epochd, []byte(script), 0o700); err != nil { //nolint:gosec // it is run
		t.Fatal(err)
	}
	for command, ok := range map[string]bool{
		"npm ci && npm test":               false,
		"npm ci||npm test":                 false,
		"npm ci; npm test":                 false,
		"npm ci & npm test":                false,
		`echo "it's" && echo "it's"`:       false,
		`echo \' && echo \'`:               false,
		"go test ./...":                    true,
		"go test ./...;\n":                 true,
		"sh -c 'npm ci && npm test; true'": true,
		`sh -c "echo \"a\" && true"`:       true,
		`find . -name x -exec true \;`:     true,
		"go test ./... 2>&1 | cat":         true,
		"go test ./... &>/dev/stdout":      true,
		"go test $(echo a; echo b)":        true,
		"go test ./... # a; b":             true,
	} {
		cmd := exec.Command("bash", "../../scripts/scan-action.sh")
		cmd.Env = append(os.Environ(), "SCAN_EPOCHD="+epochd, "SCAN_COMMAND="+command, "RUNNER_TEMP="+dir, "GITHUB_STEP_SUMMARY=", "GITHUB_OUTPUT=")
		out, err := cmd.CombinedOutput()
		if (err == nil) != ok || !ok && !strings.Contains(string(out), "::error::the command input must be one command") {
			t.Errorf("%s: %v\n%s", command, err, out)
		}
	}
}
