//go:build linux && (amd64 || arm64)

package diag

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// onMachine makes the checks read files, given by path, instead of this machine's own.
func onMachine(t *testing.T, files map[string]string) {
	t.Helper()
	old := root
	t.Cleanup(func() { root = old })
	root = t.TempDir()
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(root+path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(root+path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// What the report says about machines other than the one the tests run on. The advice in a
// hint matters most: it is what someone will go and change.
func TestAdviceForOtherMachines(t *testing.T) {
	const yama = "/proc/sys/kernel/yama/ptrace_scope"
	for name, c := range map[string]struct {
		check  func(*Report)
		files  map[string]string
		kube   string
		find   string
		status Status
		detail string // both are parts of the text
		hint   string // "" means that there must be none
	}{
		"no Yama":      {checkYama, nil, "", "ptrace_scope", Info, "not enabled", ""},
		"Yama 0":       {checkYama, map[string]string{yama: "0\n"}, "", "ptrace_scope", OK, "any process", ""},
		"Yama 1":       {checkYama, map[string]string{yama: "1\n"}, "", "ptrace_scope", OK, "descendants", ""},
		"Yama 2":       {checkYama, map[string]string{yama: "2\n"}, "", "ptrace_scope", Warn, "only processes with CAP_SYS_PTRACE", "Preload mode needs none"},
		"Yama 3":       {checkYama, map[string]string{yama: "3\n"}, "", "ptrace_scope", Fail, "ptrace is disabled", "preload mode"},
		"no seccomp":   {checkSeccomp, map[string]string{"/proc/self/status": "Name:\tx\nSeccomp:\t0\n"}, "", "seccomp", OK, "no filter", ""},
		"filter":       {checkSeccomp, map[string]string{"/proc/self/status": "Seccomp:\t2\n"}, "", "seccomp", Info, "must allow ptrace", ""},
		"strict":       {checkSeccomp, map[string]string{"/proc/self/status": "Seccomp:\t1\n"}, "", "seccomp", Warn, "strict", "almost no system calls"},
		"no status":    {checkSeccomp, nil, "", "seccomp", Info, "unknown", ""},
		"capability":   {checkPrivileges, map[string]string{"/proc/self/status": "CapEff:\t0000000000080000\n"}, "", "privileges", OK, "CAP_SYS_PTRACE held", ""},
		"bare machine": {checkContainer, nil, "", "environment", Info, "not detected", ""},
		"Docker":       {checkContainer, map[string]string{"/.dockerenv": "", "/proc/1/cgroup": "0::/docker/ab\n"}, "", "environment", Info, "Docker", ""},
		"Podman":       {checkContainer, map[string]string{"/run/.containerenv": ""}, "", "environment", Info, "Podman", ""},
		"cgroup only":  {checkContainer, map[string]string{"/proc/1/cgroup": "0::/kubepods/ab\n"}, "", "environment", Info, "from cgroups", ""},
		"pod":          {checkContainer, nil, "10.0.0.1", "environment", Info, "Kubernetes pod", ""},
		"gVisor":       {checkContainer, map[string]string{"/proc/version": "Linux version 4.4.0 (gVisor)\n"}, "", "environment", Warn, "gVisor", "use preload mode"},
		"no LSM":       {checkSecurityModules, nil, "", "security modules", Info, "none visible", ""},
		"SELinux": {checkSecurityModules, map[string]string{
			"/sys/kernel/security/lsm": "capability,selinux", "/proc/self/attr/current": "user_t\x00", "/sys/fs/selinux/enforce": "1",
		}, "", "security modules", Info, "active: capability,selinux; this process: user_t; SELinux enforcing", ""},
		"SELinux off": {checkSecurityModules, map[string]string{"/sys/fs/selinux/enforce": "0"}, "", "security modules", Info, "SELinux permissive", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("KUBERNETES_SERVICE_HOST", c.kube)
			onMachine(t, c.files)
			var r Report
			c.check(&r)
			got, ok := r.Find(c.find)
			if !ok {
				t.Fatalf("no %q check in:\n%s", c.find, r)
			}
			if got.Status != c.status || !strings.Contains(got.Detail, c.detail) {
				t.Errorf("got %v %q, want %v with %q", got.Status, got.Detail, c.status, c.detail)
			}
			if (got.Hint == "") != (c.hint == "") || !strings.Contains(got.Hint, c.hint) {
				t.Errorf("hint %q, want %q", got.Hint, c.hint)
			}
		})
	}
}

func TestAdviceWithoutTheCapability(t *testing.T) {
	onMachine(t, map[string]string{"/proc/self/status": "CapEff:\t0000000000000000\n"})
	t.Cleanup(func() { geteuid = os.Geteuid })
	for uid, want := range map[int]struct {
		status Status
		advice string
	}{
		0:    {Warn, "add CAP_SYS_PTRACE"},
		1000: {Info, "attaching to another process"},
	} {
		geteuid = func() int { return uid }
		var r Report
		checkPrivileges(&r)
		if c, _ := r.Find("privileges"); c.Status != want.status || (c.Hint != "") != (want.status == Warn) {
			t.Errorf("uid %d: got %+v, want %v, and a hint only for a warning", uid, c, want.status)
		}
		if !strings.Contains(r.String(), want.advice) {
			t.Errorf("uid %d: the printed report does not say %q:\n%s", uid, want.advice, r)
		}
		if !strings.Contains(r.String(), "as the same user") {
			t.Errorf("uid %d: the printed report does not say whose processes can be traced:\n%s", uid, r)
		}
	}
}

// How the output of a probe is read. A probe that ran on real time must not pass.
func TestJudgeAProbe(t *testing.T) {
	want := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return fmt.Sprintln(want.Add(d).Unix()) }
	for name, c := range map[string]struct {
		out    string
		err    error
		status Status
		detail string
		hint   bool
	}{
		"faked":        {at(time.Second), nil, OK, "2030-01-01T12:00:01Z", false},
		"real time":    {at(-probeAhead), nil, Fail, "the program saw 2029-12-30T12:00:00Z", true},
		"too late":     {at(time.Minute), nil, Fail, "the program saw", true},
		"not a time":   {"segfault\n", nil, Fail, `"segfault"`, false},
		"did not work": {"", errors.New("exit status 1"), Fail, "exit status 1", false},
	} {
		t.Run(name, func(t *testing.T) {
			var r Report
			judge(&r, "probe", bytes.NewBufferString(c.out), c.err, want, "why")
			got, _ := r.Find("probe")
			if got.Status != c.status || !strings.Contains(got.Detail, c.detail) || (got.Hint != "") != c.hint {
				t.Errorf("got %+v, want %v with %q, hint: %v", got, c.status, c.detail, c.hint)
			}
		})
	}
}
