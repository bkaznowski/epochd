package sdk

import (
	"context"
	"crypto/rand"
	"os"
	"strings"
	"testing"
	"time"
)

// WithTimeT is a test helper version of WithTime. The containers stay on the fake clock
// until the test ends, not only until fn returns as with WithTime, so that parallel
// subtests started by fn run on it too. Use t.Run to fake the time for only part of a
// test, or twice in one test.
//
// Like WithTime, WithTimeT waits for every targeted container to confirm the fake time
// before it calls fn. It fails the test where WithTime returns an error, so also when some
// of the matching containers could not be put on the fake clock.
//
// The timeshift is named after the test, with a few random characters, so that
// `epochd list` shows where one that was left behind came from.
//
// The test is skipped automatically when the EPOCHD_URL environment variable
// is not set, making it safe to include in regular unit test runs where no
// controller is available.
//
// Usage:
//
//	sdk.WithTimeT(t, client, "default", "app=svc", target, time.Hour,
//	    func(t *testing.T, ts *sdk.Timeshift) {
//	        // assertions here
//	    },
//	)
func WithTimeT(
	t *testing.T,
	c *Client,
	ns, labelSelector string,
	target time.Time,
	ttl time.Duration,
	fn func(t *testing.T, ts *Timeshift),
) {
	t.Helper()
	if os.Getenv("EPOCHD_URL") == "" {
		t.Skip("EPOCHD_URL not set; skipping timeshift test")
	}
	if ttl <= 0 {
		t.Fatal("sdk: WithTimeT requires a positive ttl")
	}

	ts, err := c.Create(t.Context(), CreateOptions{
		Name: nameForTest(t.Name()), Namespace: ns, LabelSelector: labelSelector, Time: target, TTL: ttl,
	})
	if err != nil {
		t.Fatalf("sdk: WithTimeT create: %v", err)
	}

	t.Cleanup(func() {
		if err := c.cleanup(context.Background(), ts.ID); err != nil && !IsNotFound(err) {
			t.Errorf("sdk: WithTimeT cleanup delete %s: %v", ts.ID, err)
		}
	})

	if err := c.confirm(t.Context(), ts); err != nil {
		t.Fatalf("sdk: WithTimeT: %v", err)
	}

	fn(t, ts)
}

// nameForTest turns the name of a test into a valid timeshift name. The random
// end keeps two runs of the same test apart.
func nameForTest(test string) string {
	const maxLen, randLen = 63, 6
	var b strings.Builder
	for _, r := range strings.ToLower(test) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else if s := b.String(); s != "" && s[len(s)-1] != '-' {
			b.WriteByte('-')
		}
	}
	name := b.String()
	if limit := maxLen - randLen - 1; len(name) > limit {
		name = name[:limit]
	}
	name = strings.TrimRight(name, "-")
	if name == "" {
		name = "test"
	}
	return name + "-" + strings.ToLower(rand.Text()[:randLen])
}
