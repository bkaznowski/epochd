//go:build linux && (amd64 || arm64)

package main

import (
	"bufio"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bkaznowski/epochd/pkg/faketime"
)

type shop struct{ url string }

func startShop(t *testing.T, s *faketime.Session) shop {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "shop")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	cmd := exec.Command(bin)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return shop{"http://" + strings.TrimSpace(addr)}
}

func (s shop) get(t *testing.T, path string) string {
	t.Helper()
	r, err := http.Get(s.url + path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (s shop) startTrial(t *testing.T, user string) { t.Helper(); s.get(t, "/start?user="+user) }

func (s shop) expect(t *testing.T, user, want string) {
	t.Helper()
	got := s.get(t, "/trial?user="+user)
	if got != want {
		t.Fatalf("%s's trial is %s, want %s", user, got, want)
	}
	t.Logf("the shop says it is %s, and %s's trial is %s", s.get(t, "/date"), user, got)
}
