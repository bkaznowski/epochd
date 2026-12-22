// Package kubernetes_test shows how an end-to-end test moves the clock of running
// pods. It needs a cluster with epochd deployed, and is skipped unless EPOCHD_URL
// is set.
package kubernetes_test

import (
	"context"
	"os"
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
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := client.WaitForActive(ctx, ts.ID); err != nil {
				t.Fatal(err)
			}

			// Assert here on what the service does before the month ends.

			if _, err := client.AdvanceTimeshift(ctx, ts.ID, 2*time.Minute); err != nil {
				t.Fatal(err)
			}

			// Assert here on what it does in the new month.
		})
}
