//go:build linux && (amd64 || arm64)

package main

import (
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/faketime"
)

func TestTrialExpires(t *testing.T) {
	s := faketime.NewTestSession(t, time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC))
	shop := startShop(t, s) // a real, running service

	shop.startTrial(t, "ann") // 14 days
	shop.expect(t, "ann", "active")

	s.Advance(15 * 24 * time.Hour)
	shop.expect(t, "ann", "expired")
}
