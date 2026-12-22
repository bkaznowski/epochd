//go:build linux && (amd64 || arm64)

package main

import (
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/faketime/examples/internal/app"
)

func TestCertificateRenewalAndExpiry(t *testing.T) {
	a := app.Start(t, time.Date(2030, 1, 15, 0, 0, 0, 0, time.UTC))
	a.Expect(t, "ok")

	// Ten days before the certificate expires.
	if err := a.Clock.SetTime(time.Date(2030, 3, 22, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	a.Expect(t, "renew")

	if err := a.Clock.Advance(11 * 24 * time.Hour); err != nil {
		t.Fatal(err)
	}
	a.Expect(t, "expired")
}
