//go:build e2e

// Package e2e_test contains end-to-end tests that run against a real
// Kubernetes cluster with epochd deployed. Run via 'make e2e', which sets up
// a kind cluster, deploys epochd, and passes EPOCHD_URL to this suite.
//
// The tests are excluded from 'go test ./...' by the e2e build tag.
package e2e_test

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/sdk"
)

// clockprinterImage returns the container image used for e2e test pods.
// It prints time.Now().Format(time.RFC3339) once per second without forking,
// so the injected process's log output directly reflects fake time.
func clockprinterImage() string {
	if img := os.Getenv("CLOCKPRINTER_IMAGE"); img != "" {
		return img
	}
	return "epochd-clockprinter:dev"
}

// TestTimeshiftDate deploys a clockprinter pod, shifts its clock one year
// forward via epochd, reads recent log output from the injected process, and
// asserts the year in that output matches the shifted time.
//
// sdk.WithTime calls WaitForActive internally, which confirms all containers
// are injected before the callback runs — no sleep is needed after create.
// The 2-second sleep that remains is purely to let the clockprinter print at
// least one new line with fake time (it prints once per second).
func TestTimeshiftDate(t *testing.T) {
	controllerURL := os.Getenv("EPOCHD_URL")
	if controllerURL == "" {
		t.Skip("EPOCHD_URL not set — run via 'make e2e'")
	}

	ctx := context.Background()
	client := sdk.NewClient(controllerURL).WithToken(os.Getenv("EPOCHD_TOKEN"))

	const (
		ns  = "epochd-e2e"
		pod = "clocktest"
	)

	exec.Command("kubectl", "create", "namespace", ns).Run() //nolint:errcheck
	t.Cleanup(func() {
		runCmd(t, "kubectl", "delete", "namespace", ns, "--ignore-not-found=true")
	})

	runCmd(t, "kubectl", "run", pod,
		"-n", ns,
		"--image="+clockprinterImage(),
		"--image-pull-policy=Never",
		"--restart=Never",
		"--labels=app=clocktest",
	)
	runCmd(t, "kubectl", "wait",
		"-n", ns,
		"pod/"+pod,
		"--for=condition=Ready",
		"--timeout=60s",
	)

	target := time.Now().UTC().AddDate(1, 0, 0).Truncate(time.Second)
	wantYear := fmt.Sprintf("%d", target.Year())

	err := sdk.WithTime(ctx, client, ns, "app=clocktest", target, 10*time.Minute,
		func(ctx context.Context, ts *sdk.Timeshift) error {
			// WaitForActive (called by WithTime) confirmed the vDSO patch is live.
			// Sleep long enough for the clockprinter to emit at least one new line.
			time.Sleep(2 * time.Second)

			logs := strings.TrimSpace(outputCmd(t,
				"kubectl", "logs", "-n", ns, pod, "--tail=5",
			))
			got := lastYear(logs)
			if got != wantYear {
				return fmt.Errorf("year in logs = %q, want %q (target %v)\nlogs:\n%s",
					got, wantYear, target, logs)
			}
			t.Logf("clock injection verified: year = %s", got)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("WithTime: %v", err)
	}
}

// TestTimeshiftUpdate verifies that UpdateTimeshift changes the time the
// container observes mid-test.
func TestTimeshiftUpdate(t *testing.T) {
	controllerURL := os.Getenv("EPOCHD_URL")
	if controllerURL == "" {
		t.Skip("EPOCHD_URL not set — run via 'make e2e'")
	}

	ctx := context.Background()
	client := sdk.NewClient(controllerURL).WithToken(os.Getenv("EPOCHD_TOKEN"))

	const (
		ns  = "epochd-e2e"
		pod = "updatetest"
	)

	exec.Command("kubectl", "create", "namespace", ns).Run() //nolint:errcheck
	t.Cleanup(func() {
		runCmd(t, "kubectl", "delete", "pod", pod, "-n", ns, "--ignore-not-found=true")
	})

	runCmd(t, "kubectl", "run", pod,
		"-n", ns,
		"--image="+clockprinterImage(),
		"--image-pull-policy=Never",
		"--restart=Never",
		"--labels=app=updatetest",
	)
	runCmd(t, "kubectl", "wait",
		"-n", ns,
		"pod/"+pod,
		"--for=condition=Ready",
		"--timeout=60s",
	)

	firstTarget := time.Now().UTC().AddDate(1, 0, 0).Truncate(time.Second)
	secondTarget := time.Now().UTC().AddDate(5, 0, 0).Truncate(time.Second)

	err := sdk.WithTime(ctx, client, ns, "app=updatetest", firstTarget, 10*time.Minute,
		func(ctx context.Context, ts *sdk.Timeshift) error {
			// WaitForActive confirmed the initial injection; wait for one print cycle.
			time.Sleep(2 * time.Second)

			logs := strings.TrimSpace(outputCmd(t,
				"kubectl", "logs", "-n", ns, pod, "--tail=5",
			))
			got := lastYear(logs)
			if got != fmt.Sprintf("%d", firstTarget.Year()) {
				return fmt.Errorf("before update: year = %q, want %d\nlogs:\n%s",
					got, firstTarget.Year(), logs)
			}

			// UpdateTimeshift writes the new offset via process_vm_writev (synchronous).
			// Sleep 2 s so the clockprinter prints at least one line with the new time.
			if _, err := client.UpdateTimeshift(ctx, ts.ID, secondTarget); err != nil {
				return fmt.Errorf("UpdateTimeshift: %w", err)
			}
			time.Sleep(2 * time.Second)

			logs = strings.TrimSpace(outputCmd(t,
				"kubectl", "logs", "-n", ns, pod, "--tail=5",
			))
			got = lastYear(logs)
			if got != fmt.Sprintf("%d", secondTarget.Year()) {
				return fmt.Errorf("after update: year = %q, want %d\nlogs:\n%s",
					got, secondTarget.Year(), logs)
			}
			t.Logf("UpdateTimeshift verified: %d → %d", firstTarget.Year(), secondTarget.Year())
			return nil
		},
	)
	if err != nil {
		t.Fatalf("WithTime: %v", err)
	}
}

// TestTimeshiftReachesProcessStartedLater starts a second clockprinter in a pod
// that is already on a fake clock. A new program begins on real time, and only
// the agent's periodic check can move it to the fake one: nothing here updates
// the timeshift.
func TestTimeshiftReachesProcessStartedLater(t *testing.T) {
	controllerURL := os.Getenv("EPOCHD_URL")
	if controllerURL == "" {
		t.Skip("EPOCHD_URL not set — run via 'make e2e'")
	}

	ctx := context.Background()
	client := sdk.NewClient(controllerURL).WithToken(os.Getenv("EPOCHD_TOKEN"))

	const (
		ns  = "epochd-e2e"
		pod = "newproctest"
	)

	exec.Command("kubectl", "create", "namespace", ns).Run() //nolint:errcheck
	t.Cleanup(func() {
		runCmd(t, "kubectl", "delete", "pod", pod, "-n", ns, "--ignore-not-found=true")
	})

	runCmd(t, "kubectl", "run", pod,
		"-n", ns,
		"--image="+clockprinterImage(),
		"--image-pull-policy=Never",
		"--restart=Never",
		"--labels=app=newproctest",
	)
	runCmd(t, "kubectl", "wait",
		"-n", ns,
		"pod/"+pod,
		"--for=condition=Ready",
		"--timeout=60s",
	)

	target := time.Now().UTC().AddDate(1, 0, 0).Truncate(time.Second)

	err := sdk.WithTime(ctx, client, ns, "app=newproctest", target, 10*time.Minute,
		func(ctx context.Context, ts *sdk.Timeshift) error {
			// Cancelling kills kubectl, which ends the stream.
			execCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(execCtx, "kubectl", "exec", "-n", ns, pod, "--", "/clockprinter")
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				return err
			}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				return fmt.Errorf("kubectl exec: %w", err)
			}
			defer func() {
				cancel()
				_ = cmd.Wait()
			}()

			var seen []string
			lines := bufio.NewScanner(stdout)
			for lines.Scan() {
				seen = append(seen, lines.Text())
				if lastYear(lines.Text()) == fmt.Sprintf("%d", target.Year()) {
					t.Logf("new process was on the fake clock after %d line(s)", len(seen))
					return nil
				}
			}
			return fmt.Errorf("the new process never printed year %d\noutput:\n%s\nstderr:\n%s",
				target.Year(), strings.Join(seen, "\n"), stderr.String())
		},
	)
	if err != nil {
		t.Fatalf("WithTime: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func runCmd(t *testing.T, name string, args ...string) {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

func outputCmd(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

// lastYear scans newline-separated log lines from the bottom (most recent) and
// returns the year portion of the first RFC3339 timestamp found.
func lastYear(logs string) string {
	lines := strings.Split(logs, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		ts, err := time.Parse(time.RFC3339, line)
		if err == nil {
			return fmt.Sprintf("%d", ts.Year())
		}
	}
	return ""
}
