// Command tokenexpiry holds a one-hour token and reports whether it is still
// valid, checking it in the two ways Go programs usually do.
package main

import (
	"flag"
	"fmt"
	"time"
)

func main() {
	monotonic := flag.Bool("monotonic", false, "keep the monotonic reading in the deadline")
	flag.Parse()

	expiresAt := time.Now().Add(time.Hour)
	if !*monotonic {
		// Round(0) strips the monotonic reading, leaving a wall-clock time. A
		// deadline that was parsed (a JWT "exp", a database column) is already
		// like this.
		expiresAt = expiresAt.Round(0)
	}

	for {
		if time.Now().Before(expiresAt) {
			fmt.Println("valid")
		} else {
			fmt.Println("expired")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
