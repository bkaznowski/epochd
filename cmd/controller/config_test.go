package main

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func logTo(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func status(h http.Handler, path, authorization string) int {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

var ok200 = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") }) //nolint:errcheck

func TestAPIConfigWrap(t *testing.T) {
	t.Run("refuses to start without authentication", func(t *testing.T) {
		_, err := apiConfig{}.wrap(ok200, logTo(&bytes.Buffer{}))
		if err == nil || !strings.Contains(err.Error(), "--auth-token-file") {
			t.Fatalf("got %v, want an error naming --auth-token-file", err)
		}
	})

	t.Run("a token protects the API but not the probes", func(t *testing.T) {
		h, err := apiConfig{TokenFile: writeFile(t, "s3cret\n")}.wrap(ok200, logTo(&bytes.Buffer{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			path, authz string
			want        int
		}{
			{"/timeshifts", "", http.StatusUnauthorized},
			{"/timeshifts", "Bearer wrong", http.StatusUnauthorized},
			{"/timeshifts", "Bearer s3cret", http.StatusOK},
			{"/healthz", "", http.StatusOK},
			{"/metrics", "", http.StatusOK},
		} {
			if got := status(h, c.path, c.authz); got != c.want {
				t.Errorf("GET %s with %q: status %d, want %d", c.path, c.authz, got, c.want)
			}
		}
	})

	t.Run("an unreadable or empty token file is an error", func(t *testing.T) {
		if _, err := (apiConfig{TokenFile: filepath.Join(t.TempDir(), "missing")}).wrap(ok200, logTo(&bytes.Buffer{})); err == nil {
			t.Error("a missing token file was accepted")
		}
		if _, err := (apiConfig{TokenFile: writeFile(t, " \n")}).wrap(ok200, logTo(&bytes.Buffer{})); err == nil {
			t.Error("an empty token file was accepted")
		}
	})

	t.Run("running open is allowed on request, and loudly", func(t *testing.T) {
		var logs bytes.Buffer
		h, err := apiConfig{AllowUnauthenticated: true}.wrap(ok200, logTo(&logs))
		if err != nil {
			t.Fatal(err)
		}
		if got := status(h, "/timeshifts", ""); got != http.StatusOK {
			t.Errorf("status %d, want 200", got)
		}
		if !strings.Contains(logs.String(), "WITHOUT authentication") {
			t.Errorf("no warning was logged: %q", logs.String())
		}
	})

	t.Run("a token wins over allow-unauthenticated", func(t *testing.T) {
		h, err := apiConfig{TokenFile: writeFile(t, "tok"), AllowUnauthenticated: true}.wrap(ok200, logTo(&bytes.Buffer{}))
		if err != nil {
			t.Fatal(err)
		}
		if got := status(h, "/timeshifts", ""); got != http.StatusUnauthorized {
			t.Errorf("status %d, want 401: the token must still be required", got)
		}
	})
}

func TestAgentConfigTLSRequested(t *testing.T) {
	cases := []struct {
		name string
		cfg  agentConfig
		want bool
	}{
		{"nothing", agentConfig{}, false},
		{"only a token and a timeout", agentConfig{TokenFile: "t", Timeout: time.Second}, false},
		{"CA", agentConfig{CAFile: "ca"}, true},
		{"client cert", agentConfig{ClientCertFile: "c"}, true},
		{"client key", agentConfig{ClientKeyFile: "k"}, true},
		{"server name", agentConfig{ServerName: "agent.local"}, true},
	}
	for _, c := range cases {
		if got := c.cfg.tlsRequested(); got != c.want {
			t.Errorf("%s: tlsRequested = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAgentConfigPoolOptions(t *testing.T) {
	t.Run("without credentials it says so", func(t *testing.T) {
		var logs bytes.Buffer
		opts, err := agentConfig{Timeout: time.Second}.poolOptions(logTo(&logs))
		if err != nil {
			t.Fatal(err)
		}
		if len(opts) != 1 {
			t.Errorf("%d options, want just the timeout", len(opts))
		}
		if !strings.Contains(logs.String(), "without credentials") {
			t.Errorf("no warning: %q", logs.String())
		}
	})

	t.Run("a token without TLS warns that it travels in the clear", func(t *testing.T) {
		var logs bytes.Buffer
		opts, err := agentConfig{TokenFile: writeFile(t, "tok")}.poolOptions(logTo(&logs))
		if err != nil {
			t.Fatal(err)
		}
		if len(opts) != 2 {
			t.Errorf("%d options, want the timeout and the token", len(opts))
		}
		if !strings.Contains(logs.String(), "in the clear") {
			t.Errorf("no warning: %q", logs.String())
		}
		if strings.Contains(logs.String(), "without credentials") {
			t.Errorf("warned about missing credentials although a token was given: %q", logs.String())
		}
	})

	t.Run("bad inputs are errors, not warnings", func(t *testing.T) {
		if _, err := (agentConfig{TokenFile: filepath.Join(t.TempDir(), "missing")}).poolOptions(logTo(&bytes.Buffer{})); err == nil {
			t.Error("a missing token file was accepted")
		}
		if _, err := (agentConfig{CAFile: filepath.Join(t.TempDir(), "missing")}).poolOptions(logTo(&bytes.Buffer{})); err == nil {
			t.Error("a missing CA file was accepted")
		}
		if _, err := (agentConfig{CAFile: writeFile(t, "not a certificate")}).poolOptions(logTo(&bytes.Buffer{})); err == nil {
			t.Error("a CA file with no certificate in it was accepted")
		}
	})
}
