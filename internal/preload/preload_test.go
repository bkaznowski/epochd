//go:build linux

package preload

import (
	"bufio"
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/bkaznowski/epochd/internal/elftest"
	"github.com/bkaznowski/epochd/internal/trampoline"
)

// secondsTolerance absorbs process startup and `date`'s one-second resolution.
const secondsTolerance = 3

func requireTool(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s not available: %v", name, err)
	}
	return p
}

// epochOf parses the output of `date -u +%s`.
func epochOf(t *testing.T, out []byte) int64 {
	t.Helper()
	n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		t.Fatalf("unexpected output %q: %v", out, err)
	}
	return n
}

func within(got, want int64) bool {
	d := got - want
	return d >= -secondsTolerance && d <= secondsTolerance
}

func TestAdvancingClock(t *testing.T) {
	requireTool(t, "date")
	target := time.Now().Add(48 * time.Hour)

	cmd := exec.Command("date", "-u", "+%s")
	var out bytes.Buffer
	cmd.Stdout = &out
	h, err := Start(cmd, target)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if got := epochOf(t, out.Bytes()); !within(got, target.Unix()) {
		t.Errorf("date printed %d, want ~%d (target %s)", got, target.Unix(), target)
	}
}

func TestNegativeOffset(t *testing.T) {
	requireTool(t, "date")
	target := time.Now().Add(-90*24*time.Hour - 500*time.Millisecond)

	cmd := exec.Command("date", "-u", "+%s")
	var out bytes.Buffer
	cmd.Stdout = &out
	h, err := Start(cmd, target)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if got := epochOf(t, out.Bytes()); !within(got, target.Unix()) {
		t.Errorf("date printed %d, want ~%d (target %s)", got, target.Unix(), target)
	}
}

// A frozen clock must return the same instant to every process in the tree, and
// the child processes here (sh -> date, date) prove LD_PRELOAD is inherited.
func TestFrozenClockAcrossChildren(t *testing.T) {
	requireTool(t, "sh")
	requireTool(t, "date")
	requireTool(t, "sleep")
	target := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC)

	cmd := exec.Command("sh", "-c", "date -u +%s; sleep 1.2; date -u +%s")
	var out bytes.Buffer
	cmd.Stdout = &out
	h, err := StartFrozen(cmd, target)
	if err != nil {
		t.Fatalf("StartFrozen: %v", err)
	}
	defer h.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	lines := strings.Fields(out.String())
	if len(lines) != 2 {
		t.Fatalf("want 2 lines of output, got %q", out.String())
	}
	for i, l := range lines {
		got, _ := strconv.ParseInt(l, 10, 64)
		if got != target.Unix() {
			t.Errorf("line %d = %d, want exactly %d (clock should not advance)", i, got, target.Unix())
		}
	}
}

// SetTime, Freeze and Reset change the clock of a process that is already
// running, which is the point of keeping the state in shared memory.
func TestLiveUpdates(t *testing.T) {
	requireTool(t, "sh")
	requireTool(t, "date")

	cmd := exec.Command("sh", "-c", "while read x; do date -u +%s; done")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	h, err := Start(cmd, time.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		stdin.Close()
		cmd.Wait() //nolint:errcheck
		h.Close()
	}()

	buf := make([]byte, 64)
	read := func() int64 {
		t.Helper()
		if _, err := stdin.Write([]byte("go\n")); err != nil {
			t.Fatalf("write: %v", err)
		}
		n, err := stdout.Read(buf)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return epochOf(t, buf[:n])
	}

	if got, want := read(), time.Now().Add(24*time.Hour).Unix(); !within(got, want) {
		t.Errorf("initial: got %d, want ~%d", got, want)
	}

	later := time.Now().Add(10 * 24 * time.Hour)
	if err := h.SetTime(later); err != nil {
		t.Fatal(err)
	}
	if got := read(); !within(got, later.Unix()) {
		t.Errorf("after SetTime: got %d, want ~%d", got, later.Unix())
	}

	pinned := time.Date(2040, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := h.Freeze(pinned); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != pinned.Unix() {
		t.Errorf("after Freeze: got %d, want exactly %d", got, pinned.Unix())
	}

	if err := h.Reset(); err != nil {
		t.Fatal(err)
	}
	if got := read(); !within(got, time.Now().Unix()) {
		t.Errorf("after Reset: got %d, want ~%d (real time)", got, time.Now().Unix())
	}
}

// One Handle is one clock for several independent processes.
func TestSharedClockAcrossProcesses(t *testing.T) {
	requireTool(t, "date")
	target := time.Now().Add(72 * time.Hour)

	h, err := New(target)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	for i := 0; i < 3; i++ {
		cmd := exec.Command("date", "-u", "+%s")
		var out bytes.Buffer
		cmd.Stdout = &out
		if err := h.Start(cmd); err != nil {
			t.Fatalf("Start #%d: %v", i, err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("Wait #%d: %v", i, err)
		}
		if got := epochOf(t, out.Bytes()); !within(got, target.Unix()) {
			t.Errorf("process %d: got %d, want ~%d", i, got, target.Unix())
		}
	}
}

func TestEnv(t *testing.T) {
	h, err := New(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	env := h.Env([]string{"A=1", "LD_PRELOAD=/other.so", "EPOCHD_STATE_FILE=/stale", "B=2"})
	get := func(k string) []string {
		var vs []string
		for _, kv := range env {
			if strings.HasPrefix(kv, k+"=") {
				vs = append(vs, strings.TrimPrefix(kv, k+"="))
			}
		}
		return vs
	}
	if got := get("LD_PRELOAD"); len(got) != 1 || got[0] != h.libPath+":/other.so" {
		t.Errorf("LD_PRELOAD = %q, want ours followed by the existing one", got)
	}
	if got := get("EPOCHD_STATE_FILE"); len(got) != 1 || got[0] != h.statePath {
		t.Errorf("EPOCHD_STATE_FILE = %q, want exactly %q", got, h.statePath)
	}
	if len(get("A")) != 1 || len(get("B")) != 1 {
		t.Errorf("unrelated variables were not preserved: %q", env)
	}

	if got := (&Handle{libPath: "/lib.so", statePath: "/s"}).Env([]string{"LD_PRELOAD="}); got[len(got)-2] != "LD_PRELOAD=/lib.so" {
		t.Errorf("empty LD_PRELOAD should not leave a dangling colon: %q", got)
	}
}

func TestCloseRemovesFilesAndRejectsWrites(t *testing.T) {
	h, err := New(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir := h.dir
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("temp dir %s still exists after Close (err=%v)", dir, err)
	}
	if err := h.SetTime(time.Now()); err == nil {
		t.Error("SetTime after Close should fail")
	}
	if err := h.Close(); err != nil {
		t.Errorf("second Close should be a no-op, got %v", err)
	}
}

// The state file shares the trampoline's field order, so both implementations
// can be driven from the same notion of a clock.
func TestStateLayoutMatchesTrampoline(t *testing.T) {
	target := time.Date(2033, 5, 6, 7, 8, 9, 123456789, time.UTC)
	h, err := NewFrozen(target)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	got, err := os.ReadFile(h.statePath)
	if err != nil {
		t.Fatal(err)
	}
	want := trampoline.EncodeState(target.Unix(), int64(target.Nanosecond()), trampoline.MaskFrozen, 0)
	if len(got) != trampoline.StateSize {
		t.Fatalf("state file is %d bytes, want %d", len(got), trampoline.StateSize)
	}
	if !bytes.Equal(got[:offSeq], want[:offSeq]) {
		t.Errorf("state fields differ from trampoline layout:\n got % x\nwant % x", got[:offSeq], want[:offSeq])
	}
	if seq := binary.LittleEndian.Uint32(got[offSeq:]); seq%2 != 0 || seq == 0 {
		t.Errorf("seq = %d, want a nonzero even value after a completed write", seq)
	}
}

func TestCheckInterposable(t *testing.T) {
	t.Run("go binary is rejected", func(t *testing.T) {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		err = CheckInterposable(self)
		if !errors.Is(err, ErrNotInterposable) || !strings.Contains(err.Error(), "Go binary") {
			t.Errorf("got %v, want ErrNotInterposable mentioning a Go binary", err)
		}
	})
	t.Run("dynamic C binary is accepted", func(t *testing.T) {
		requireTool(t, "date")
		if err := CheckInterposable("date"); err != nil {
			t.Errorf("date: %v", err)
		}
	})
	t.Run("script is accepted", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.sh")
		if err := os.WriteFile(p, []byte("#!/bin/sh\ntrue\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := CheckInterposable(p); err != nil {
			t.Errorf("script: %v", err)
		}
	})
	t.Run("Start refuses a Go binary and leaves nothing behind", func(t *testing.T) {
		self, _ := os.Executable()
		tmp := t.TempDir() // other tests use the shared one at the same time
		t.Setenv("TMPDIR", tmp)
		if _, err := Start(exec.Command(self), time.Now()); !errors.Is(err, ErrNotInterposable) {
			t.Errorf("got %v, want ErrNotInterposable", err)
		}
		if left, _ := os.ReadDir(tmp); len(left) > 0 {
			t.Errorf("temp dir leaked on refusal: %v", left)
		}
	})
}

// Guards the compatibility floor: Redpanda bundles glibc 2.35, so the embedded
// library must not require anything newer. Catches rebuilding it on a newer distro.
func TestEmbeddedLibrary(t *testing.T) {
	native, err := os.ReadFile("libepochd_preload_" + runtime.GOARCH + ".so")
	if err != nil || !bytes.Equal(native, library) {
		t.Errorf("the embedded library is not the committed file for %s (%v)", runtime.GOARCH, err)
	}
	for name, machine := range map[string]elf.Machine{
		"libepochd_preload_amd64.so": elf.EM_X86_64,
		"libepochd_preload_arm64.so": elf.EM_AARCH64,
	} {
		t.Run(name, func(t *testing.T) { checkLibrary(t, name, machine) })
	}
}

func checkLibrary(t *testing.T, name string, machine elf.Machine) {
	f, err := elf.Open(name)
	if err != nil {
		t.Fatalf("embedded library is not a valid ELF file: %v", err)
	}
	defer f.Close()
	if f.Type != elf.ET_DYN {
		t.Errorf("type = %v, want a shared object", f.Type)
	}
	if f.Machine != machine {
		t.Errorf("machine = %v, want %v", f.Machine, machine)
	}

	syms, err := f.DynamicSymbols()
	if err != nil {
		t.Fatal(err)
	}
	exported := map[string]bool{}
	for _, s := range syms {
		if s.Section != elf.SHN_UNDEF {
			exported[s.Name] = true
		}
	}
	for _, name := range []string{
		"clock_gettime", "gettimeofday", "time", "timespec_get",
		"clock_nanosleep", "timerfd_settime", "timer_create", "timer_settime",
		"sem_timedwait", "sem_clockwait", "pthread_cond_timedwait", "pthread_cond_clockwait",
		"pthread_mutex_timedlock", "pthread_mutex_clocklock",
		"pthread_rwlock_timedrdlock", "pthread_rwlock_timedwrlock", "pthread_rwlock_clockrdlock", "pthread_rwlock_clockwrlock",
		"pthread_timedjoin_np", "pthread_clockjoin_np",
		"cnd_timedwait", "mtx_timedlock", "mq_timedreceive", "mq_timedsend",
	} {
		if !exported[name] {
			t.Errorf("library does not export %s", name)
		}
	}

	// The same file must load under musl, whose loader has no libc.so.6 and no
	// fortified *_chk functions: a DT_NEEDED or such an import makes it fail to
	// load there (and the process then runs on real time).
	if needed, _ := f.ImportedLibraries(); len(needed) != 0 {
		t.Errorf("library depends on %v; it must have no DT_NEEDED so it also loads under musl", needed)
	}
	imports, err := f.ImportedSymbols()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range imports {
		if strings.Contains(s.Name, "_chk") {
			t.Errorf("import %s is glibc-only; build with -U_FORTIFY_SOURCE -fno-stack-protector", s.Name)
		}
	}
	for _, s := range imports {
		if !strings.HasPrefix(s.Version, "GLIBC_2.") {
			continue
		}
		minor, _ := strconv.Atoi(strings.Split(strings.TrimPrefix(s.Version, "GLIBC_2."), ".")[0])
		if minor > 35 {
			t.Errorf("import %s requires %s, newer than the glibc 2.35 floor", s.Name, s.Version)
		}
	}
}

// The library counts each process that loads it, so a command that bypassed the
// preload is distinguishable from one the clock simply did not move.
func TestAttachedCountsLoadedProcesses(t *testing.T) {
	requireTool(t, "date")

	t.Run("a process that loads the library is counted", func(t *testing.T) {
		cmd := exec.Command("date", "-u", "+%s")
		h, err := Start(cmd, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if got := h.Attached(); got != 1 {
			t.Errorf("Attached() = %d after one process, want 1", got)
		}
	})

	t.Run("a process started without the preload environment is not", func(t *testing.T) {
		h, err := New(time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if err := exec.Command("date").Run(); err != nil { // plain environment
			t.Fatal(err)
		}
		if got := h.Attached(); got != 0 {
			t.Errorf("Attached() = %d, want 0 when nothing loaded the library", got)
		}
	})

	t.Run("each exec counts and a closed handle reports zero", func(t *testing.T) {
		requireTool(t, "sh")
		cmd := exec.Command("sh", "-c", "date >/dev/null; date >/dev/null")
		h, err := Start(cmd, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if got := h.Attached(); got != 3 { // sh + two dates
			t.Errorf("Attached() = %d, want 3 (sh and two dates)", got)
		}
		h.Close()
		if got := h.Attached(); got != 0 {
			t.Errorf("Attached() after Close = %d, want 0", got)
		}
	})

	t.Run("counting must not disturb the clock fields", func(t *testing.T) {
		target := time.Date(2034, 1, 2, 3, 4, 5, 0, time.UTC)
		cmd := exec.Command("date", "-u", "+%s")
		var out bytes.Buffer
		cmd.Stdout = &out
		h, err := StartFrozen(cmd, target)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		cmd.Wait() //nolint:errcheck
		if got := epochOf(t, out.Bytes()); got != target.Unix() {
			t.Errorf("date printed %d, want exactly %d", got, target.Unix())
		}
		b, _ := os.ReadFile(h.statePath)
		if binary.LittleEndian.Uint64(b[offSec:]) != uint64(target.Unix()) {
			t.Errorf("a loading process changed the clock fields: % x", b)
		}
	})
}

// A child that changes uid cannot enter a 0700 directory, and the loader then
// drops the preload without a word. The directory has to be traversable.
func TestTempDirIsTraversable(t *testing.T) {
	h, err := New(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	fi, err := os.Stat(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o711 {
		t.Errorf("dir mode = %o, want 711 (others may traverse, not list)", got)
	}
	for _, p := range []string{h.libPath, h.statePath} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o004 == 0 {
			t.Errorf("%s mode %o is not world-readable", p, fi.Mode().Perm())
		}
		if fi.Mode().Perm()&0o002 != 0 {
			t.Errorf("%s mode %o is world-writable", p, fi.Mode().Perm())
		}
	}
}

// If the writer dies mid-update the sequence number stays odd for good. A
// long-lived reader must carry on with the clock it last saw instead of
// snapping back to real time, which its program would see as a jump of the
// whole offset.
func TestStuckWriterKeepsLastGoodClock(t *testing.T) {
	requireTool(t, "bash") // needs one process that reads the clock repeatedly
	cmd := exec.Command("bash", "-c", `while read x; do printf '%(%s)T\n' -1; done`)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	target := time.Now().Add(72 * time.Hour)
	h, err := Start(cmd, target)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	defer func() { stdin.Close(); cmd.Wait() }() //nolint:errcheck
	rd := bufio.NewReader(stdout)
	poke := func() int64 {
		t.Helper()
		if _, err := stdin.Write([]byte("go\n")); err != nil {
			t.Fatal(err)
		}
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		return epochOf(t, []byte(line))
	}

	if got := poke(); !within(got, target.Unix()) {
		t.Fatalf("before the writer died the process saw %d, want ~%d", got, target.Unix())
	}

	// Simulate a writer killed between its two increments.
	h.mu.Lock()
	atomic.AddUint32((*uint32)(unsafe.Pointer(&h.mem[offSeq])), 1)
	h.mu.Unlock()

	if got := poke(); !within(got, target.Unix()) {
		t.Errorf("with a stuck writer the process saw %d, want the last good clock ~%d (real time is ~%d)",
			got, target.Unix(), time.Now().Unix())
	}
}

func TestCheckStrict(t *testing.T) {
	requireTool(t, "date")
	is := func(t *testing.T, err error, substr string) {
		t.Helper()
		if !errors.Is(err, ErrNotInterposable) || !strings.Contains(err.Error(), substr) {
			t.Errorf("got %v, want ErrNotInterposable mentioning %q", err, substr)
		}
	}

	t.Run("dynamic C binary passes", func(t *testing.T) {
		if err := CheckStrict("date"); err != nil {
			t.Errorf("date: %v", err)
		}
	})
	t.Run("go binary is refused", func(t *testing.T) {
		self, _ := os.Executable()
		is(t, CheckStrict(self), "Go binary")
	})
	t.Run("script is refused although CheckInterposable lets it through", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "s.sh")
		if err := os.WriteFile(p, []byte("#!/bin/sh\ntrue\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := CheckInterposable(p); err != nil {
			t.Fatalf("premise: CheckInterposable should accept a script, got %v", err)
		}
		is(t, CheckStrict(p), "not an ELF")
	})
	t.Run("setuid copy is refused", func(t *testing.T) {
		src, err := exec.LookPath("date")
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "date-suid")
		if err := os.WriteFile(p, b, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o755|os.ModeSetuid); err != nil {
			t.Skipf("cannot set the setuid bit here: %v", err)
		}
		is(t, CheckStrict(p), "setuid")
	})
	t.Run("missing file is refused", func(t *testing.T) {
		is(t, CheckStrict(filepath.Join(t.TempDir(), "nope")), "no such file")
	})
}

func TestNewInUsesTheGivenDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "does", "not", "exist", "yet")
	h, err := NewIn(dir, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("NewIn: %v", err)
	}
	if filepath.Dir(h.dir) != dir {
		t.Errorf("clock directory %s is not directly under %s", h.dir, dir)
	}
	for _, p := range []string{h.libPath, h.statePath} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%v", err)
		}
	}
	if env := strings.Join(h.Env([]string{}), "\n"); !strings.Contains(env, "LD_PRELOAD="+h.libPath) {
		t.Errorf("Env does not point at the library in %s:\n%s", dir, env)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.dir); !os.IsNotExist(err) {
		t.Errorf("Close left %s behind", h.dir)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("Close should remove only its own directory, not the parent: %v", err)
	}

	f, err := NewFrozenIn(dir, time.Now())
	if err != nil {
		t.Fatalf("NewFrozenIn: %v", err)
	}
	defer f.Close()
	if filepath.Dir(f.dir) != dir {
		t.Errorf("frozen clock directory %s is not under %s", f.dir, dir)
	}
}

func TestClassify(t *testing.T) {
	requireTool(t, "date")
	self, _ := os.Executable()
	script := filepath.Join(t.TempDir(), "s.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntrue\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		path string
		want Kind
	}{
		{"dynamic C program", "date", KindDynamic},
		{"Go binary", self, KindGo},
		{"script", script, KindScript},
		{"static binary", elftest.Static(t, ""), KindStatic},
		{"missing file", filepath.Join(t.TempDir(), "nope"), KindUnknown},
	}
	for _, c := range cases {
		if got := Classify(c.path); got != c.want {
			t.Errorf("%s: Classify = %v, want %v", c.name, got, c.want)
		}
		// CheckStrict accepts exactly the dynamic ones.
		if err := CheckStrict(c.path); (err == nil) != (c.want == KindDynamic) {
			t.Errorf("%s: CheckStrict = %v, but the kind is %v", c.name, err, c.want)
		}
	}
	for k, want := range map[Kind]string{KindDynamic: "dynamic", KindScript: "script", KindStatic: "static", KindGo: "go", KindSecureExec: "secure-exec", KindUnknown: "unknown"} {
		if k.String() != want {
			t.Errorf("Kind(%d).String() = %q, want %q", int(k), k.String(), want)
		}
	}
}

// A static launcher that execs a dynamic program: Start refuses it, StartUnchecked
// runs it, and the program it execs loads the library.
func TestStartUncheckedLetsALauncherExecADynamicProgram(t *testing.T) {
	requireTool(t, "date")
	date, _ := exec.LookPath("date")
	launcher := elftest.Static(t, date)
	target := time.Now().Add(36 * time.Hour)

	h, err := New(target)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	if err := h.Start(exec.Command(launcher, "-u", "+%s")); !errors.Is(err, ErrNotInterposable) {
		t.Fatalf("Start on a static launcher = %v, want ErrNotInterposable", err)
	}

	cmd := exec.Command(launcher, "-u", "+%s")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := h.StartUnchecked(cmd); err != nil {
		t.Fatalf("StartUnchecked: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the launcher failed: %v", err)
	}
	if got := epochOf(t, out.Bytes()); !within(got, target.Unix()) {
		t.Errorf("the exec'd date printed %d, want ~%d", got, target.Unix())
	}
	if n := h.Attached(); n != 1 {
		t.Errorf("Attached() = %d, want 1 (only the exec'd program loaded the library)", n)
	}
}

func TestStripEnv(t *testing.T) {
	lib := "/tmp/epochd-preload-123/libepochd_preload.so"
	for _, tc := range []struct {
		name    string
		in      []string
		want    []string
		changed bool
	}{
		{"nothing to strip", []string{"A=1", "LD_PRELOAD=/lib/libjemalloc.so"}, []string{"A=1", "LD_PRELOAD=/lib/libjemalloc.so"}, false},
		{"only ours", []string{"A=1", "LD_PRELOAD=" + lib, "EPOCHD_STATE_FILE=/x"}, []string{"A=1"}, true},
		{"ours first", []string{"LD_PRELOAD=" + lib + ":/lib/libjemalloc.so"}, []string{"LD_PRELOAD=/lib/libjemalloc.so"}, true},
		{"ours last, space separated", []string{"LD_PRELOAD=/lib/a.so " + lib}, []string{"LD_PRELOAD=/lib/a.so"}, true},
		{"two copies", []string{"LD_PRELOAD=" + lib + ":" + lib}, []string{}, true},
		{"state file without library", []string{"EPOCHD_STATE_FILE=/x", "B=2"}, []string{"B=2"}, true},
		{"empty", nil, nil, false},
	} {
		got, changed := StripEnv(tc.in)
		if changed != tc.changed || strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
			t.Errorf("%s: StripEnv = %q, %v; want %q, %v", tc.name, got, changed, tc.want, tc.changed)
		}
	}
}

// A process that is itself under a preload clock and starts another must not end
// up with two copies of the library: the second reads the same state file and the
// clock would be shifted twice.
func TestEnvDoesNotStackAnExistingEpochdLibrary(t *testing.T) {
	h, err := New(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	outer := "/tmp/epochd-preload-OLD/libepochd_preload.so"
	env := h.Env([]string{"LD_PRELOAD=" + outer + ":/lib/libjemalloc.so", "EPOCHD_STATE_FILE=/old", "X=1"})

	var ld, state string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "LD_PRELOAD="); ok {
			ld = v
		}
		if v, ok := strings.CutPrefix(kv, "EPOCHD_STATE_FILE="); ok {
			state = v
		}
	}
	if ld != h.libPath+":/lib/libjemalloc.so" {
		t.Errorf("LD_PRELOAD = %q, want our library then the unrelated one only", ld)
	}
	if state != h.statePath {
		t.Errorf("EPOCHD_STATE_FILE = %q, want this clock's %q", state, h.statePath)
	}
	if strings.Count(strings.Join(env, "\n"), "libepochd_preload.so") != 1 {
		t.Errorf("more than one epochd library in the environment: %q", env)
	}
}

// The library is for one architecture: a 32-bit or foreign program would skip it with a
// one-line warning and run on real time, so it must not be called dynamic.
func TestClassifyOtherArchitectures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		class    byte
		machine  uint16
		wantKind Kind
	}{
		{"x86-64", 2, 62, KindOtherArch},
		{"32-bit x86", 1, 3, KindOtherArch},
		{"aarch64", 2, 183, KindOtherArch},
	} {
		if tc.class == 2 && tc.machine == uint16(nativeMachine) {
			tc.wantKind = KindDynamic
		}
		p := elftest.Foreign(t, tc.class, tc.machine)
		if got := Classify(p); got != tc.wantKind {
			t.Errorf("%s: Classify = %v, want %v", tc.name, got, tc.wantKind)
		}
		err := CheckInterposable(p)
		if (err == nil) != (tc.wantKind == KindDynamic) {
			t.Errorf("%s: CheckInterposable = %v", tc.name, err)
		}
		if tc.wantKind == KindOtherArch && !errors.Is(err, ErrNotInterposable) {
			t.Errorf("%s: error %v does not wrap ErrNotInterposable", tc.name, err)
		}
	}
}

// Programs pass NULL to gettimeofday, although some headers declare the pointer
// nonnull. A compiler that believes them deletes the library's check, and the
// program then crashes in either mode.
func TestGettimeofdayAcceptsNull(t *testing.T) {
	requireTool(t, "python3")
	for _, frozen := range []bool{false, true} {
		cmd := exec.Command("python3", "-c",
			"import ctypes; print(ctypes.CDLL(None).gettimeofday(None, None))")
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		h, err := New(time.Now().Add(48 * time.Hour))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer h.Close()
		if frozen {
			if err := h.Freeze(time.Now().Add(48 * time.Hour)); err != nil {
				t.Fatalf("Freeze: %v", err)
			}
		}
		if err := h.Start(cmd); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := cmd.Wait(); err != nil || strings.TrimSpace(out.String()) != "0" {
			t.Errorf("frozen=%v: gettimeofday(NULL) = %q, err %v; want 0", frozen, out.String(), err)
		}
	}
}

// The loader resolves a relative path against each program's own directory.
func TestRelativeDirectoryWorksFromAnotherDirectory(t *testing.T) {
	requireTool(t, "date")
	t.Chdir(t.TempDir())
	target := time.Now().Add(48 * time.Hour)
	h, err := NewIn("pre", target)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	cmd := exec.Command("date", "-u", "+%s")
	cmd.Dir = "/"
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := h.Start(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := epochOf(t, out.Bytes()); !within(got, target.Unix()) {
		t.Errorf("date printed %d, want ~%d", got, target.Unix())
	}
}

func TestDirectoryThatLDPreloadCannotNameIsRefused(t *testing.T) {
	base := t.TempDir()
	for _, name := range []string{"a b", "a:b", "a\tb"} {
		dir := filepath.Join(base, name)
		refused := func(how string, h *Handle, err error) {
			t.Helper()
			if err == nil {
				h.Close() //nolint:errcheck
				t.Errorf("%s with %q was accepted, but the loader would not find the library", how, dir)
			} else if !strings.Contains(err.Error(), "LD_PRELOAD cannot name") {
				t.Errorf("%s with %q: %v, which does not say what is wrong", how, dir, err)
			}
		}
		h, err := NewIn(dir, time.Now())
		refused("NewIn", h, err)
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%q was created although it cannot be used (%v)", dir, err)
		}

		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", dir)
		h, err = New(time.Now())
		refused("TMPDIR", h, err)
	}
}

// os/exec looks for a relative cmd.Path in cmd.Dir, so the check must do the same: a Go
// binary that it does not find would be started and run on real time.
func TestStartChecksTheFileInTheDirectoryOfTheCommand(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if err := os.Mkdir("sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, "sub/goprog"); err != nil {
		t.Fatal(err)
	}
	h, err := New(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for _, path := range []string{"./goprog", "goprog", "../sub/goprog"} {
		cmd := &exec.Cmd{Path: path, Args: []string{path, "-test.run=^$"}, Dir: "sub"}
		if err := h.Start(cmd); !errors.Is(err, ErrNotInterposable) {
			t.Errorf("Start of a Go binary as %q in another directory = %v, want ErrNotInterposable", path, err)
			if err == nil {
				cmd.Wait() //nolint:errcheck
			}
		}
	}
}

func TestCommandPath(t *testing.T) {
	for _, c := range []struct{ path, dir, want string }{
		{"/bin/date", "", "/bin/date"},
		{"/bin/date", "/tmp", "/bin/date"},
		{"./date", "/bin", "/bin/./date"},
		{"date", "/bin", "/bin/date"},
		{"date", "", "./date"},
		{"../bin/date", "link", "link/../bin/date"},
		{"", "/bin", ""},
	} {
		if got := CommandPath(&exec.Cmd{Path: c.path, Dir: c.dir}); got != c.want {
			t.Errorf("CommandPath(%q in %q) = %q, want %q", c.path, c.dir, got, c.want)
		}
	}
}

// A command without an environment of its own gets a PWD that matches its directory from
// os/exec, and giving it the preload variables must not undo that.
func TestStartSetsPWD(t *testing.T) {
	printenv := requireTool(t, "printenv")
	h, err := New(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for _, c := range []struct {
		name string
		env  []string
		want string
	}{
		{"no environment", nil, "/"},
		{"an environment of its own", []string{"PWD=/kept"}, "/kept"},
	} {
		cmd := exec.Command(printenv, "PWD")
		cmd.Dir, cmd.Env = "/", c.env
		var out bytes.Buffer
		cmd.Stdout = &out
		if err := h.StartUnchecked(cmd); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(out.String()); got != c.want {
			t.Errorf("%s: PWD = %q, want %q", c.name, got, c.want)
		}
	}
}

// The lenient check lets a setuid file through, but not one whose content is wrong.
func TestCheckInterposableLooksInsideASetuidFile(t *testing.T) {
	self, _ := os.Executable()
	static := elftest.Static(t, "")
	dynamic := elftest.Foreign(t, 2, uint16(nativeMachine))
	goCopy := filepath.Join(t.TempDir(), "gobinary")
	b, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goCopy, b, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, path string
		ok         bool
	}{
		{"dynamic", dynamic, true},
		{"static", static, false},
		{"Go", goCopy, false},
	} {
		if err := os.Chmod(c.path, 0o755|os.ModeSetuid); err != nil {
			t.Skipf("cannot set the setuid bit here: %v", err)
		}
		if err := CheckInterposable(c.path); (err == nil) != c.ok {
			t.Errorf("CheckInterposable of a setuid %s file = %v", c.name, err)
		}
		if k := Classify(c.path); k != KindSecureExec {
			t.Errorf("Classify of a setuid %s file = %v, want %v", c.name, k, KindSecureExec)
		}
	}
}

// buildC compiles C code for a test.
func buildC(t *testing.T, out string, args ...string) string {
	t.Helper()
	cc, err := exec.LookPath("gcc")
	if err != nil {
		t.Skip("gcc not available")
	}
	out = filepath.Join(t.TempDir(), out)
	if msg, err := exec.Command(cc, append([]string{"-o", out}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("gcc: %v\n%s", err, msg)
	}
	return out
}

// runDeadlineTest runs lib/deadline_test.c on h's clock.
func runDeadlineTest(t *testing.T, h *Handle, prog string, env ...string) {
	t.Helper()
	// Without translation the program waits for a day or more.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, prog)
	cmd.Env = append(os.Environ(), env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := h.Start(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("%v\n%s", err, out.String())
	}
}

func TestDeadlines(t *testing.T) {
	prog := buildC(t, "deadline_test", "lib/deadline_test.c", "-lpthread", "-lrt")
	const day = 24 * time.Hour
	now := time.Now()
	for _, c := range []struct {
		name   string
		clock  time.Time
		frozen bool
	}{
		{"a day ahead", now.Add(day), false},
		{"a day behind", now.Add(-day), false},
		{"40 years ahead", now.AddDate(40, 0, 0), false},
		{"frozen in 2001", time.Unix(1_000_000_000, 0), true},
		{"frozen in 2096", time.Unix(4_000_000_000, 999_999_999), true},
		{"2 January 1970", time.Unix(86400, 0), false},
		{"frozen in 1970", time.Unix(86400, 0), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			create := New
			if c.frozen {
				create = NewFrozen
			}
			h, err := create(c.clock)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			runDeadlineTest(t, h, prog)
		})
	}
	// The offsets with the most to lose if gettimeofday cuts off microseconds too soon.
	for _, nsec := range []int64{-999, 999} {
		t.Run(fmt.Sprintf("a day and %dns ahead", nsec), func(t *testing.T) {
			t.Parallel()
			h, err := New(now)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			if err := h.write(86400, nsec, trampoline.MaskEnabled); err != nil {
				t.Fatal(err)
			}
			runDeadlineTest(t, h, prog)
		})
	}
}

// Up to glibc 2.35 at least, an ordinary dlsym(RTLD_NEXT) on x86-64 finds the oldest version
// of a function and not the one that programs are linked with. Newer ones find the right one,
// so a library loaded after ours makes dlsym behave as it did.
func TestDeadlinesWhereDlsymFindsTheOldestVersion(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("only x86-64 has old versions that differ")
	}
	src := filepath.Join(t.TempDir(), "olddlsym.c")
	if err := os.WriteFile(src, []byte(`#define _GNU_SOURCE
#include <dlfcn.h>
#ifdef __GLIBC__
void *dlsym(void *restrict handle, const char *restrict name)
{
	void *(*real)(void *, const char *) = dlvsym(RTLD_NEXT, "dlsym", "GLIBC_2.2.5");
	void *oldest = handle == RTLD_NEXT ? dlvsym(RTLD_NEXT, name, "GLIBC_2.2.5") : 0;
	return oldest ? oldest : real(handle, name);
}
#endif
`), 0o600); err != nil {
		t.Fatal(err)
	}
	prog := buildC(t, "deadline_test", "lib/deadline_test.c", "-lpthread", "-lrt")
	old := buildC(t, "olddlsym.so", "-shared", "-fPIC", src, "-ldl")
	h, err := New(time.Now().Add(24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	runDeadlineTest(t, h, prog, "LD_PRELOAD="+old)
}

// Root often has a umask of 077 or 027, and starts servers as another user.
func TestFilesAreReadableByOthersWhateverTheUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	h, err := New(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for path, want := range map[string]os.FileMode{h.dir: 0o711, h.libPath: 0o755, h.statePath: 0o644} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s has mode %o, want %o", path, got, want)
		}
	}
}
