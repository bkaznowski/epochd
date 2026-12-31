//go:build linux

package vdso

import (
	"bufio"
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// VDSOInfo holds the vDSO mapping range and the resolved addresses of the
// wall-clock-reading functions within the target process's address
// space. clock_gettime, gettimeofday, and time are independent functions at
// independent addresses in the vDSO (they are not aliases of one another),
// so callers that only patch clock_gettime miss any code that reads the
// clock via one of the other two -- notably PostgreSQL's GetCurrentTimestamp
// and glibc/bash's own wall-clock reads, both of which call gettimeofday.
type VDSOInfo struct {
	Start, End       uintptr
	ClockGettimeAddr uintptr
	GettimeofdayAddr uintptr
	TimeAddr         uintptr // zero on arm64, whose vDSO has no time()
}

// Err32Bit is returned (wrapped) for a 32-bit program. The hooks are 64-bit code.
var Err32Bit = errors.New("this is a 32-bit program, and only 64-bit ones are supported")

// Locate finds the vDSO mapping in the given process and resolves the absolute
// addresses of clock_gettime, gettimeofday, and time. The caller must already
// hold ptrace attachment (or be reading their own process) since
// /proc/<pid>/mem requires ptrace permission.
func Locate(pid int) (*VDSOInfo, error) {
	start, end, err := findVDSORange(pid)
	if err != nil {
		return nil, err
	}

	data, err := readProcMem(pid, start, end-start)
	if err != nil {
		return nil, err
	}
	return parseVDSO(data, start, end)
}

// parseVDSO resolves the three entry points in the ELF image data, which was read from
// the mapping [start, end). It is Locate without the process, so it can be fuzzed.
func parseVDSO(data []byte, start, end uintptr) (*VDSOInfo, error) {
	ef, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("vdso: parsing ELF: %w", err)
	}
	defer ef.Close()
	if ef.Class != elf.ELFCLASS64 {
		return nil, fmt.Errorf("vdso: %w", Err32Bit)
	}

	syms, err := ef.DynamicSymbols()
	if err != nil {
		return nil, fmt.Errorf("vdso: reading dynamic symbols: %w", err)
	}

	// The names differ by architecture, and arm64 has no time function: there
	// libc's time() goes through clock_gettime.
	names := [3][2]string{
		{"clock_gettime", "__vdso_clock_gettime"},
		{"gettimeofday", "__vdso_gettimeofday"},
		{"time", "__vdso_time"},
	}
	count := 3
	if ef.Machine == elf.EM_AARCH64 {
		names[0] = [2]string{"__kernel_clock_gettime", "__kernel_clock_gettime"}
		names[1] = [2]string{"__kernel_gettimeofday", "__kernel_gettimeofday"}
		count = 2
	}

	info := &VDSOInfo{Start: start, End: end}
	out := [3]*uintptr{&info.ClockGettimeAddr, &info.GettimeofdayAddr, &info.TimeAddr}
	for i := range count {
		val, err := resolveSymbol(syms, names[i][0], names[i][1])
		if err != nil {
			return nil, err
		}
		addr := start + uintptr(val)
		if addr < start || addr >= end {
			return nil, fmt.Errorf("vdso: %s symbol produces address 0x%x outside vDSO [0x%x, 0x%x)", names[i][0], addr, start, end)
		}
		*out[i] = addr
	}
	return info, nil
}

// resolveSymbol looks up preferred (e.g. "clock_gettime") or fallback (e.g.
// "__vdso_clock_gettime") in the ELF dynamic symbol table and returns the
// symbol's value (relative offset from vDSO base).
func resolveSymbol(syms []elf.Symbol, preferredName, fallbackName string) (uint64, error) {
	var preferred, fallback uint64
	var hasPreferred, hasFallback bool
	for _, sym := range syms {
		switch sym.Name {
		case preferredName:
			preferred = sym.Value
			hasPreferred = true
		case fallbackName:
			fallback = sym.Value
			hasFallback = true
		}
	}

	if hasPreferred {
		return preferred, nil
	}
	if hasFallback {
		return fallback, nil
	}
	return 0, fmt.Errorf("vdso: neither %s nor %s found in dynamic symbol table", preferredName, fallbackName)
}

// findVDSORange parses /proc/<pid>/maps and returns the start and end addresses
// of the [vdso] mapping.
func findVDSORange(pid int) (start, end uintptr, err error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return 0, 0, fmt.Errorf("vdso: opening maps: %w", err)
	}
	defer f.Close()
	return vdsoRangeIn(f, pid)
}

// vdsoRangeIn is findVDSORange on the text of a maps file; pid is used only in the
// error message.
func vdsoRangeIn(maps io.Reader, pid int) (start, end uintptr, err error) {
	scanner := bufio.NewScanner(maps)
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[5] != "[vdso]" {
			continue
		}
		dash := strings.IndexByte(fields[0], '-')
		if dash < 0 {
			return 0, 0, fmt.Errorf("vdso: malformed address range %q", fields[0])
		}
		s, err := strconv.ParseUint(fields[0][:dash], 16, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("vdso: parsing start address: %w", err)
		}
		e, err := strconv.ParseUint(fields[0][dash+1:], 16, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("vdso: parsing end address: %w", err)
		}
		// The kernel never prints an empty or reversed range; a line that did would make the
		// caller size a read with end-start, which wraps around.
		if e <= s {
			return 0, 0, fmt.Errorf("vdso: empty or reversed [vdso] range %q", fields[0])
		}
		return uintptr(s), uintptr(e), nil
	}
	if err := scanner.Err(); err != nil {
		return 0, 0, fmt.Errorf("vdso: scanning maps: %w", err)
	}
	return 0, 0, fmt.Errorf("vdso: no [vdso] mapping found in /proc/%d/maps", pid)
}

// readProcMem reads size bytes from addr in the given process via /proc/<pid>/mem.
func readProcMem(pid int, addr, size uintptr) ([]byte, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/mem", pid))
	if err != nil {
		return nil, fmt.Errorf("vdso: opening mem: %w", err)
	}
	defer f.Close()

	buf := make([]byte, size)
	n, err := f.ReadAt(buf, int64(addr))
	if err != nil {
		return nil, fmt.Errorf("vdso: reading /proc/%d/mem at 0x%x: %w", pid, addr, err)
	}
	if n != int(size) {
		return nil, fmt.Errorf("vdso: short read from /proc/%d/mem: got %d, want %d", pid, n, size)
	}
	return buf, nil
}
