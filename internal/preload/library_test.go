//go:build linux

package preload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/internal/inject"
)

// The committed libraries must come from the committed source: fails when that, or the
// Dockerfile with the compiler flags, was edited without running build.sh.
func TestLibrariesMatchTheirSource(t *testing.T) {
	const sums = "libepochd_preload.sha256"
	recorded, err := os.ReadFile(sums)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(recorded)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("malformed line in %s: %q", sums, line)
		}
		want[fields[1]] = fields[0]
	}
	for _, path := range []string{
		"lib/epochd_preload.c", "lib/Dockerfile", "libepochd_preload_amd64.so", "libepochd_preload_arm64.so",
	} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]); got != want[filepath.Base(path)] {
			t.Errorf("%s changed since the libraries were built (hash %s, recorded %q); run lib/build.sh and commit the results",
				path, got, want[filepath.Base(path)])
		}
	}
}

// clock_gettime may be called from a signal handler that interrupted malloc. Thread-local
// data that is reached in any but the "initial exec" way can make it call malloc too, once
// the program has loaded another library, and that corrupts the heap.
func TestLibraryReachesThreadLocalDataWithoutAllocating(t *testing.T) {
	for name, lazy := range map[string]map[uint32]string{
		"libepochd_preload_amd64.so": {
			uint32(elf.R_X86_64_DTPMOD64): "DTPMOD64",
			uint32(elf.R_X86_64_DTPOFF64): "DTPOFF64",
			uint32(elf.R_X86_64_TLSDESC):  "TLSDESC",
		},
		"libepochd_preload_arm64.so": {
			uint32(elf.R_AARCH64_TLS_DTPMOD64): "DTPMOD64",
			uint32(elf.R_AARCH64_TLS_DTPREL64): "DTPREL64",
			uint32(elf.R_AARCH64_TLSDESC):      "TLSDESC",
		},
	} {
		f, err := elf.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		seen := 0
		for _, s := range f.Sections {
			if s.Type != elf.SHT_RELA {
				continue
			}
			data, err := s.Data()
			if err != nil {
				t.Fatal(err)
			}
			relocs := make([]elf.Rela64, len(data)/24)
			if err := binary.Read(bytes.NewReader(data), binary.LittleEndian, relocs); err != nil {
				t.Fatal(err)
			}
			for _, r := range relocs {
				seen++
				if kind, bad := lazy[elf.R_TYPE64(r.Info)]; bad {
					t.Errorf("%s has a %s relocation; build it with -ftls-model=initial-exec", name, kind)
				}
			}
		}
		if seen == 0 {
			t.Errorf("%s: found no relocations at all, so this test checks nothing", name)
		}
	}
}

// A program whose vDSO another epochd has hooked must still see the clock of its Handle,
// not the two added together, and its deadlines must still be right.
func TestClockInAProgramWithHooks(t *testing.T) {
	requireTool(t, "date")
	target := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	hooks := map[string]func(*exec.Cmd) (*inject.Handle, error){
		"advancing hooks": func(cmd *exec.Cmd) (*inject.Handle, error) {
			return inject.InjectAtTimeFollowChild(cmd, time.Now().Add(40*24*time.Hour))
		},
		"frozen hooks": func(cmd *exec.Cmd) (*inject.Handle, error) {
			return inject.InjectFrozenFollowChild(cmd, time.Now().Add(-40*24*time.Hour))
		},
	}
	for name, start := range hooks {
		run := func(t *testing.T, cmd *exec.Cmd) string {
			t.Helper()
			h, err := New(target)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			cmd.Env = h.Env(nil)
			cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if _, err := start(cmd); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Errorf("%v\n%s", err, out.String())
			}
			return out.String()
		}
		t.Run(name, func(t *testing.T) {
			out := run(t, exec.Command("date", "-u", "+%Y-%m-%d"))
			if got := strings.TrimSpace(out); got != "2030-01-01" {
				t.Errorf("date printed %q, want 2030-01-01", got)
			}
		})
		t.Run(name+", C program", func(t *testing.T) {
			prog := buildC(t, "deadline_test", "lib/deadline_test.c", "-lpthread", "-lrt")
			// A deadline on the wrong clock can be weeks away.
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			run(t, exec.CommandContext(ctx, prog))
		})
	}
}

const startDateEnv = "EPOCHD_TEST_START_DATE"

// A Go test binary under `epochd run` can use preload mode itself. Its own clock is then
// fake, and that of the program it starts must not be off by as much.
func TestClockStartedFromAFakeClock(t *testing.T) {
	requireTool(t, "date")
	target := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	if os.Getenv(startDateEnv) != "" {
		cmd := exec.Command("date", "-u", "+clock=%Y-%m-%d")
		cmd.Stdout = os.Stdout
		h, err := Start(cmd, target)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if y := time.Now().Year(); y != 2040 {
			t.Errorf("this program is not on a fake clock itself: it is %d, want 2040", y)
		}
		return
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), startDateEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if _, err := inject.InjectAtTimeFollowChild(cmd, time.Date(2040, 6, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "clock=2030-01-01") {
		t.Errorf("want clock=2030-01-01 from date, got:\n%s", out.String())
	}
}
