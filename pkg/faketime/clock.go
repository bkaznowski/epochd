//go:build linux && (amd64 || arm64)

package faketime

import (
	"time"

	"github.com/bkaznowski/epochd/internal/trampoline"
)

// clock is a fake clock: one that runs, some way from the real one, or one that is
// frozen. The zero clock is the real one.
type clock struct {
	offset   shift     // while it runs
	frozenAt time.Time // while it is frozen
	frozen   bool
}

// clockAt is the clock that reads target now.
func clockAt(target time.Time, frozen bool) clock {
	if frozen {
		return clock{frozenAt: target, frozen: true}
	}
	return clock{offset: shiftTo(target)}
}

// effectiveTime returns what the clock reads now.
func (c clock) effectiveTime() time.Time {
	if c.frozen {
		return c.frozenAt
	}
	return c.offset.at(time.Now())
}

// shifted is the clock that reads d later than c.
func (c clock) shifted(d time.Duration) clock {
	if c.frozen {
		c.frozenAt = c.frozenAt.Add(d)
		return c
	}
	nsec := c.offset.nsec + int64(d%time.Second)
	c.offset.sec += int64(d/time.Second) + nsec/int64(time.Second)
	c.offset.nsec = nsec % int64(time.Second)
	return c
}

// shift is how far a clock is from the real one, as whole seconds and nanoseconds.
// It is deliberately not a time.Duration: that holds at most about 292 years in
// either direction and saturates silently, so a target in the year 2500 (or the
// zero time.Time) would have been given the wrong offset.
type shift struct{ sec, nsec int64 }

// shiftTo is the shift that makes the real clock read target right now.
func shiftTo(target time.Time) shift {
	sec, nsec := trampoline.Offset(target, time.Now())
	return shift{sec, nsec}
}

// at returns what a clock this far from the real one reads when the real one
// reads now. time.Unix accepts a nanosecond count outside [0, 1e9).
func (s shift) at(now time.Time) time.Time {
	return time.Unix(now.Unix()+s.sec, int64(now.Nanosecond())+s.nsec)
}
