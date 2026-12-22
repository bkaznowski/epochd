// Package elftest builds tiny static Linux executables for tests, so they
// need no C compiler. It is only for tests.
package elftest

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

const (
	loadAddr = 0x400000
	hdrSize  = 64 + 56 // ELF header plus one program header
)

// Static writes a statically linked executable under a fresh directory and returns
// its path. It has no interpreter, so the dynamic loader never runs for it, which
// makes it a stand-in for a static launcher.
//
// With execPath == "" the program just exits with status 0. Otherwise it execs
// execPath with the arguments and the environment it was started with (so
// LD_PRELOAD and friends pass straight through), which is what a Python .pex
// launcher does to its interpreter; the exit status is 127 if the exec fails.
//
// The test is skipped on anything but linux/amd64 and linux/arm64, whose machine
// code this has.
func Static(t testing.TB, execPath string) string {
	t.Helper()
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("elftest builds linux/amd64 and linux/arm64 executables")
	}

	machine, code := uint16(62), []byte(nil) // e_machine: x86-64
	if runtime.GOARCH == "arm64" {
		machine, code = 183, arm64Code(execPath)
	} else {
		code = amd64Code(t, execPath)
	}

	total := uint64(hdrSize + len(code))
	var b bytes.Buffer
	w := func(v any) { binary.Write(&b, binary.LittleEndian, v) } //nolint:errcheck // a bytes.Buffer cannot fail
	b.Write([]byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	w(uint16(2))                  // e_type: ET_EXEC
	w(machine)                    // e_machine
	w(uint32(1))                  // e_version
	w(uint64(loadAddr + hdrSize)) // e_entry
	w(uint64(64))                 // e_phoff
	w(uint64(0))                  // e_shoff
	w(uint32(0))                  // e_flags
	w(uint16(64))                 // e_ehsize
	w(uint16(56))                 // e_phentsize
	w(uint16(1))                  // e_phnum
	w(uint16(64))                 // e_shentsize
	w(uint16(0))                  // e_shnum
	w(uint16(0))                  // e_shstrndx
	w(uint32(1))                  // p_type: PT_LOAD
	w(uint32(5))                  // p_flags: R+X
	w(uint64(0))                  // p_offset
	w(uint64(loadAddr))           // p_vaddr
	w(uint64(loadAddr))           // p_paddr
	w(total)                      // p_filesz
	w(total)                      // p_memsz
	w(uint64(0x1000))             // p_align
	b.Write(code)

	path := filepath.Join(t.TempDir(), "static")
	if err := os.WriteFile(path, b.Bytes(), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// Foreign writes a file with a valid ELF header and one PT_INTERP program header
// (so it parses as a dynamically linked program) for the given class (1 = 32-bit,
// 2 = 64-bit) and machine (3 = i386, 62 = x86-64, 183 = aarch64). It is not
// runnable; it exists to be classified, not executed.
func Foreign(t testing.TB, class byte, machine uint16) string {
	t.Helper()
	var b bytes.Buffer
	w := func(v any) { binary.Write(&b, binary.LittleEndian, v) } //nolint:errcheck // a bytes.Buffer cannot fail
	b.Write([]byte{0x7f, 'E', 'L', 'F', class, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	w(uint16(2)) // e_type: ET_EXEC
	w(machine)   // e_machine
	w(uint32(1)) // e_version
	if class == 2 {
		w(uint64(0x400078)) // e_entry
		w(uint64(64))       // e_phoff
		w(uint64(0))        // e_shoff
		w(uint32(0))        // e_flags
		w(uint16(64))       // e_ehsize
		w(uint16(56))       // e_phentsize
		w(uint16(1))        // e_phnum
		w(uint16(64))       // e_shentsize
		w(uint16(0))        // e_shnum
		w(uint16(0))        // e_shstrndx
		w(uint32(3))        // p_type: PT_INTERP
		w(uint32(4))        // p_flags
		w(uint64(0))        // p_offset
		w(uint64(0x400000)) // p_vaddr
		w(uint64(0x400000)) // p_paddr
		w(uint64(120))      // p_filesz
		w(uint64(120))      // p_memsz
		w(uint64(1))        // p_align
	} else {
		w(uint32(0x08048078)) // e_entry
		w(uint32(52))         // e_phoff
		w(uint32(0))          // e_shoff
		w(uint32(0))          // e_flags
		w(uint16(52))         // e_ehsize
		w(uint16(32))         // e_phentsize
		w(uint16(1))          // e_phnum
		w(uint16(40))         // e_shentsize
		w(uint16(0))          // e_shnum
		w(uint16(0))          // e_shstrndx
		w(uint32(3))          // p_type: PT_INTERP
		w(uint32(0))          // p_offset
		w(uint32(0x08048000)) // p_vaddr
		w(uint32(0x08048000)) // p_paddr
		w(uint32(84))         // p_filesz
		w(uint32(84))         // p_memsz
		w(uint32(4))          // p_flags
		w(uint32(1))          // p_align
	}
	path := filepath.Join(t.TempDir(), "foreign")
	if err := os.WriteFile(path, b.Bytes(), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func amd64Code(t testing.TB, execPath string) []byte {
	t.Helper()
	var code []byte
	if execPath == "" {
		code = []byte{
			0xb8, 0x3c, 0x00, 0x00, 0x00, // mov eax, 60  (exit)
			0x31, 0xff, // xor edi, edi
			0x0f, 0x05, // syscall
		}
	} else {
		// At entry: [rsp] = argc, then argv[0..argc-1], NULL, then envp.
		code = []byte{
			0x59,             // pop rcx           ; argc
			0x48, 0x89, 0xe6, // mov rsi, rsp      ; argv
			0x48, 0x8d, 0x54, 0xce, 0x08, // lea rdx,[rsi+rcx*8+8] ; envp = argv + argc + 1
			0x48, 0x8d, 0x3d, 0x13, 0x00, 0x00, 0x00, // lea rdi,[rip+19] ; the path below
			0xb8, 0x3b, 0x00, 0x00, 0x00, // mov eax, 59  (execve)
			0x0f, 0x05, // syscall
			0xb8, 0x3c, 0x00, 0x00, 0x00, // mov eax, 60  (exit)
			0xbf, 0x7f, 0x00, 0x00, 0x00, // mov edi, 127
			0x0f, 0x05, // syscall
		}
		// The lea displacement above (19) is the distance from the end of that
		// instruction to the path, which follows the code immediately.
		if len(code) != 35 {
			t.Fatalf("elftest: launcher code is %d bytes, the displacement assumes 35", len(code))
		}
		code = append(code, append([]byte(execPath), 0)...)
	}
	return code
}

func arm64Code(execPath string) []byte {
	var insns []uint32
	if execPath == "" {
		insns = []uint32{
			0xd2800ba8, // mov x8, #93   (exit)
			0xd2800000, // mov x0, #0
			0xd4000001, // svc #0
		}
	} else {
		// At entry: [sp] = argc, then argv[0..argc-1], NULL, then envp.
		insns = []uint32{
			0xf94003e3, // ldr x3, [sp]          ; argc
			0x910023e1, // add x1, sp, #8        ; argv
			0x8b030c22, // add x2, x1, x3, lsl #3
			0x91002042, // add x2, x2, #8        ; envp = argv + argc + 1
			0x100000c0, // adr x0, #24           ; the path below
			0xd2801ba8, // mov x8, #221          (execve)
			0xd4000001, // svc #0
			0xd2800ba8, // mov x8, #93           (exit)
			0xd2800fe0, // mov x0, #127
			0xd4000001, // svc #0
		}
	}
	var code []byte
	for _, insn := range insns {
		code = binary.LittleEndian.AppendUint32(code, insn)
	}
	if execPath != "" {
		code = append(code, append([]byte(execPath), 0)...)
	}
	return code
}
