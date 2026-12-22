//go:build linux && (amd64 || arm64)

package main

import (
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/faketime/examples/internal/app"
)

var start = time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)

func TestTokenExpires(t *testing.T) {
	a := app.Start(t, start)
	a.Expect(t, "valid")

	if err := a.Clock.Advance(2 * time.Hour); err != nil {
		t.Fatal(err)
	}
	a.Expect(t, "expired")
}

// A deadline that still has its monotonic reading is compared on the monotonic
// clock, which epochd does not fake, so moving the wall clock does not expire it.
func TestMonotonicDeadlineIgnoresFakeTime(t *testing.T) {
	a := app.Start(t, start, "-monotonic")
	a.Expect(t, "valid")

	if err := a.Clock.Advance(2 * time.Hour); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		a.Expect(t, "valid")
	}
}
