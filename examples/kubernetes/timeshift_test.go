// Package kubernetes_test shows how an end-to-end test moves the clock of running
// pods. It needs a cluster with epochd and my-service.yaml deployed, and is skipped
// unless EPOCHD_URL is set.
package kubernetes_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/sdk"
)

func TestMonthEndOnRunningPods(t *testing.T) {
	client := sdk.NewClient(os.Getenv("EPOCHD_URL")).WithToken(os.Getenv("EPOCHD_TOKEN"))

	// Change the namespace and selector to match the service under test.
	monthEnd := time.Date(2030, 1, 31, 23, 59, 0, 0, time.UTC)
	sdk.WithTimeT(t, client, "default", "app=my-service", monthEnd, 10*time.Minute,
		func(t *testing.T, ts *sdk.Timeshift) {
			// Every matching pod is on the fake clock now. Replace these checks with
			// what your service should do before the month ends, and after it.
			waitForLog(t, "2030-01-31T23:59")

			moved, err := client.AdvanceTimeshift(context.Background(), ts.ID, 2*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if len(moved.Warnings) > 0 {
				t.Fatalf("not every pod moved to the new time: %q", moved.Warnings)
			}
			waitForLog(t, "2030-02-01T00:01")
		})
}

// waitForLog waits until the last line the service logged starts with prefix.
func waitForLog(t *testing.T, prefix string) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		out, err := exec.Command("kubectl", "logs", "--namespace=default", "deployment/my-service", "--tail=1").CombinedOutput()
		last = strings.TrimSpace(string(out))
		if err == nil && strings.HasPrefix(last, prefix) {
			return
		}
	}
	t.Fatalf("the service's last log line is %q, want one that starts with %q", last, prefix)
}
