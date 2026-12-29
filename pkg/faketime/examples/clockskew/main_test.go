//go:build linux && (amd64 || arm64)

package main

import (
	"bufio"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/faketime"
)

var now = time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)

func TestServicesWhoseClocksDisagree(t *testing.T) {
	for _, tc := range []struct {
		name   string
		skew   time.Duration // of the checker's clock, from the issuer's
		leeway string
		want   string
	}{
		{"same time", 0, "0s", "valid"},
		{"checker 30s behind", -30 * time.Second, "0s", "not valid yet"},
		{"checker 30s behind, 1m allowed", -30 * time.Second, "1m", "valid"},
		{"checker 2m behind, 1m allowed", -2 * time.Minute, "1m", "not valid yet"},
		{"checker 30s ahead", 30 * time.Second, "0s", "valid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			issuer := startService(t, now)
			checker := startService(t, now.Add(tc.skew), "-leeway", tc.leeway)

			token := issuer.get(t, "/issue")
			if got := checker.get(t, "/check/"+token); got != tc.want {
				t.Errorf("a new token is %q, want %q", got, tc.want)
			}
		})
	}
}

// Drift is easiest to miss at the end of a token's life: the issuer still accepts a token
// that the checker no longer does.
func TestServicesDriftApart(t *testing.T) {
	issuer, checker := startService(t, now), startService(t, now)
	token := issuer.get(t, "/issue")

	almost := now.Add(lifetime - 10*time.Second)
	issuer.setClock(t, almost)
	checker.setClock(t, almost.Add(30*time.Second))

	if got := issuer.get(t, "/check/"+token); got != "valid" {
		t.Errorf("the issuer says %q, want valid", got)
	}
	if got := checker.get(t, "/check/"+token); got != "expired" {
		t.Errorf("the checker says %q, want expired", got)
	}
}

// service is a running copy with a clock of its own.
type service struct {
	clock *faketime.Session
	url   string
}

// startService starts a copy with its clock stopped at the given time, so that nothing but
// the test decides how far apart two clocks are.
func startService(t *testing.T, at time.Time, args ...string) *service {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	clock := faketime.NewTestSession(t, at) // stops the service when the test ends
	if err := clock.Freeze(at); err != nil {
		t.Fatal(err)
	}
	if err := clock.Start(cmd); err != nil {
		t.Fatal(err)
	}
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("the service did not say where it listens: %v", err)
	}
	return &service{clock: clock, url: "http://" + strings.TrimSpace(addr)}
}

func (s *service) setClock(t *testing.T, at time.Time) {
	t.Helper()
	if err := s.clock.Freeze(at); err != nil {
		t.Fatal(err)
	}
}

func (s *service) get(t *testing.T, path string) string {
	t.Helper()
	r, err := http.Get(s.url + path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

var bin string // the service, built by TestMain

func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "clockskew-")
		if err != nil {
			log.Print(err)
			return 1
		}
		defer os.RemoveAll(dir)
		bin = filepath.Join(dir, "service")
		if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, ".").CombinedOutput(); err != nil {
			log.Printf("go build: %v\n%s", err, out)
			return 1
		}
		return m.Run()
	}())
}
