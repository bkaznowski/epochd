//go:build linux && (amd64 || arm64)

package parallel

import (
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/faketime/experimental/sharedclock"
)

// The tests in this file run in parallel on ONE session: one service, one database and one
// clock. Each test has dates of its own, and waits for its turn with the clock.
var (
	one   *stack
	clock *sharedclock.Clock
)

// startOne is called by TestMain.
func startOne() (err error) {
	if one, err = startStack(); err != nil {
		return err
	}
	if clock, err = sharedclock.New(one.session); err != nil {
		one.stop()
	}
	return err
}

func TestTrialOverALeapDay(t *testing.T) {
	t.Parallel()
	c := clock.JoinAt(t, date(2032, 2, 28)) // after t.Parallel
	name := newName()
	one.startTrial(t, name, 2*day)

	// The clock is this test's until it asks for another time.
	c.SetTime(date(2032, 2, 29))
	one.expect(t, name, "service: active, database: active")
	c.SetTime(date(2032, 3, 1).Add(time.Hour))
	one.expect(t, name, "service: expired, database: expired")
}

func TestTrialOverNewYear(t *testing.T) {
	t.Parallel()
	c := clock.JoinAt(t, date(2030, 12, 25))
	name := newName()
	one.startTrial(t, name, 14*day)

	c.SetTime(date(2031, 1, 1))
	one.expect(t, name, "service: active, database: active")
	c.Advance(8 * day)
	one.expect(t, name, "service: expired, database: expired")
}

// This one does not care what the date is, so it starts at whatever time the clock has.
func TestTrialOfAWeek(t *testing.T) {
	t.Parallel()
	c := clock.Join(t)
	name := newName()
	one.startTrial(t, name, 7*day)

	c.Advance(7*day - time.Hour)
	one.expect(t, name, "service: active, database: active")
	c.Advance(2 * time.Hour)
	one.expect(t, name, "service: expired, database: expired")
}

func date(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 12, 0, 0, 0, time.UTC)
}
