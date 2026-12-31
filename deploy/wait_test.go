package deploy_test

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The integration tests once began before their connection to the cluster was open.
func TestWaitForURL(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() //nolint:errcheck // to be opened again later

	wait := func(pid int, seconds string) (string, error) {
		out, err := exec.Command("bash", "../scripts/wait-for-url.sh", "http://"+addr+"/healthz", strconv.Itoa(pid), seconds).CombinedOutput()
		return string(out), err
	}
	if out, err := wait(os.Getpid(), "1"); err == nil || !strings.Contains(out, "did not answer within 1 seconds") {
		t.Errorf("nothing serves the URL: %v, %q", err, out)
	}
	ended := exec.Command("true")
	if err := ended.Run(); err != nil {
		t.Fatal(err)
	}
	if out, err := wait(ended.Process.Pid, "20"); err == nil || !strings.Contains(out, "has ended") {
		t.Errorf("the server has ended: %v, %q", err, out)
	}

	const delay = 700 * time.Millisecond
	srv := &http.Server{Addr: addr, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), ReadHeaderTimeout: time.Second}
	defer srv.Close() //nolint:errcheck
	began := time.Now()
	time.AfterFunc(delay, func() { srv.ListenAndServe() }) //nolint:errcheck // the wait fails then
	if out, err := wait(os.Getpid(), "20"); err != nil || time.Since(began) < delay {
		t.Errorf("a server that starts late: %v after %v, %q", err, time.Since(began), out)
	}
}
