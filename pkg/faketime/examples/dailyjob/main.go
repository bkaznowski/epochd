// Command dailyjob runs a job each time the date changes (UTC).
package main

import (
	"fmt"
	"time"
)

func main() {
	next := nextMidnight(time.Now())
	fmt.Println("waiting")

	for {
		// Look at the wall clock at short intervals. One long
		// time.Sleep(time.Until(next)) would not notice the clock being moved:
		// sleeps are measured on the monotonic clock, which is not faked.
		if now := time.Now(); !now.Before(next) {
			fmt.Println("ran report for", next.AddDate(0, 0, -1).Format(time.DateOnly))
			next = nextMidnight(now)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// nextMidnight builds the deadline with time.Date, so it holds only a wall-clock
// time.
func nextMidnight(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
}
