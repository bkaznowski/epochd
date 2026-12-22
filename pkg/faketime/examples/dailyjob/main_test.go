//go:build linux && (amd64 || arm64)

package main

import (
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/faketime/examples/internal/app"
)

func TestJobRunsAtMidnight(t *testing.T) {
	// Start just before the end of a leap February.
	a := app.Start(t, time.Date(2032, 2, 28, 23, 59, 59, 0, time.UTC))
	a.Expect(t, "waiting")
	a.Expect(t, "ran report for 2032-02-28")

	// Skip the next day instead of waiting for it.
	if err := a.Clock.Advance(24 * time.Hour); err != nil {
		t.Fatal(err)
	}
	a.Expect(t, "ran report for 2032-02-29")
}
