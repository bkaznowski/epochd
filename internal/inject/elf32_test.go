//go:build linux && amd64

package inject

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/bkaznowski/epochd/internal/vdso"
)

// elf32Program writes a 32-bit program that sleeps until it is killed.
func elf32Program(t *testing.T) string {
	t.Helper()
	code := []byte{
		0xb8, 29, 0, 0, 0, // mov eax, SYS_pause
		0xcd, 0x80, // int 0x80
		0xeb, 0xf7, // jmp to the start
	}
	const base, headers = 0x08048000, 52 + 32
	var b bytes.Buffer
	b.Write([]byte{0x7f, 'E', 'L', 'F', 1, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	for _, v := range []any{
		uint16(2), uint16(3), uint32(1), // an executable for the i386
		uint32(base + headers), uint32(52), uint32(0), uint32(0), // entry, program headers, no sections
		uint16(52), uint16(32), uint16(1), uint16(40), uint16(0), uint16(0),
		uint32(1), uint32(0), uint32(base), uint32(base), // load the whole file
		uint32(headers + len(code)), uint32(headers + len(code)), uint32(5), uint32(0x1000),
	} {
		binary.Write(&b, binary.LittleEndian, v) //nolint:errcheck // to memory
	}
	b.Write(code)
	p := filepath.Join(t.TempDir(), "elf32")
	if err := os.WriteFile(p, b.Bytes(), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

// The hooks are 64-bit code. A 32-bit program has to be refused with an error that says so,
// and left as it was.
func TestInjectRefusesA32BitProgram(t *testing.T) {
	cmd := exec.Command(elf32Program(t))
	if err := cmd.Start(); err != nil {
		if errors.Is(err, unix.ENOEXEC) {
			t.Skip("this kernel does not run 32-bit programs")
		}
		t.Fatal(err)
	}
	defer cmd.Wait()         //nolint:errcheck
	defer cmd.Process.Kill() //nolint:errcheck
	pid := cmd.Process.Pid

	if _, err := InjectAtTime(pid, time.Now().Add(time.Hour)); !errors.Is(err, vdso.Err32Bit) {
		t.Errorf("InjectAtTime = %v, want an error wrapping %q", err, vdso.Err32Bit)
	}
	if _, err := Adopt(pid); !errors.Is(err, ErrNotInjected) {
		t.Errorf("Adopt = %v, want ErrNotInjected", err)
	}
	time.Sleep(50 * time.Millisecond)
	var ws unix.WaitStatus
	if got, err := unix.Wait4(pid, &ws, unix.WNOHANG, nil); got != 0 || err != nil {
		t.Errorf("the program did not survive: %#x, %v", ws, err)
	}
}
