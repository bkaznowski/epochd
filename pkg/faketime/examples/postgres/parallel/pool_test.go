//go:build linux && (amd64 || arm64)

package parallel

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/faketime/experimental/stackpool"
)

const day = 24 * time.Hour

var trials atomic.Int64

// newName returns a name for a trial. Tests find each other's trials in the database, so
// every name is used only once, even with -count.
func newName() string { return fmt.Sprintf("trial%d", trials.Add(1)) }

// Each running test borrows one of up to four copies of the service and its database.
var stacks = &stackpool.Pool[*stack]{Size: 4, Start: startStack, Stop: (*stack).stop}

func TestTrialExpires(t *testing.T) {
	for _, days := range []int{3, 7, 14, 30, 60, 90, 180, 365} {
		t.Run(fmt.Sprintf("%d days", days), func(t *testing.T) {
			t.Parallel()
			s := stacks.Get(t) // after t.Parallel; goes back when the test ends

			name, length := newName(), time.Duration(days)*day
			s.startTrial(t, name, length)

			s.advance(t, length-time.Hour)
			s.expect(t, name, "service: active, database: active")
			s.advance(t, 2*time.Hour)
			s.expect(t, name, "service: expired, database: expired")
		})
	}
}

// advance moves the clock of the service and the database together.
func (s *stack) advance(t *testing.T, d time.Duration) {
	t.Helper()
	if err := s.session.Advance(d); err != nil {
		t.Fatal(err)
	}
}

func (s *stack) startTrial(t *testing.T, name string, length time.Duration) {
	t.Helper()
	r, err := http.PostForm(s.url+"/trials/"+name, url.Values{"for": {length.String()}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if body, _ := io.ReadAll(r.Body); r.StatusCode != http.StatusOK {
		t.Fatalf("starting a trial: %s: %s", r.Status, body)
	}
}

func (s *stack) expect(t *testing.T, name, want string) {
	t.Helper()
	r, err := http.Get(s.url + "/trials/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if got, _ := io.ReadAll(r.Body); string(got) != want {
		t.Errorf("%s is %q, want %q", name, got, want)
	}
}
