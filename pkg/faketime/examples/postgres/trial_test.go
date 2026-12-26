//go:build linux && (amd64 || arm64)

package main

import (
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"
)

const day = 24 * time.Hour

// testTrial moves the clock of a running service and its database past the end of a trial.
func (s *stack) testTrial(t *testing.T) {
	t.Helper()
	const name = "ann"
	s.startTrial(t, name, 14*day)
	s.expect(t, name, "service: active, database: active")

	// The service still has its connection from before.
	if err := s.session.Advance(14*day + time.Hour); err != nil {
		t.Fatal(err)
	}
	s.expect(t, name, "service: expired, database: expired")

	// A new connection has a new process in PostgreSQL.
	want := s.session.EffectiveTime().Format("2006-01-02") + "\n"
	out, err := s.postgres("psql", "-h", s.dir, "-U", "postgres", "-Atc", "select (now() at time zone 'UTC')::date").CombinedOutput()
	if err != nil || string(out) != want {
		t.Errorf("a new connection says it is %q (%v), want %q", out, err, want)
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
