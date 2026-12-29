//go:build linux

package vdso

import (
	"os"
	"strings"
	"testing"
)

// FuzzParseVDSO feeds parseVDSO arbitrary bytes as the contents of the [vdso] mapping.
// Whatever they are it must not panic, and any address it does return must lie inside
// the mapping it was told about, because the caller patches code there.
func FuzzParseVDSO(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("\x7fELF"))
	f.Add([]byte("\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00"))
	// This process's own vDSO: a well-formed image to mutate from.
	if start, end, err := findVDSORange(os.Getpid()); err == nil {
		if data, err := readProcMem(os.Getpid(), start, end-start); err == nil {
			f.Add(data)
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		const start = uintptr(0x7fff_0000_0000)
		end := start + uintptr(len(data))
		info, err := parseVDSO(data, start, end)
		if err != nil {
			return
		}
		for name, addr := range map[string]uintptr{
			"clock_gettime": info.ClockGettimeAddr,
			"gettimeofday":  info.GettimeofdayAddr,
			"time":          info.TimeAddr,
		} {
			if name == "time" && addr == 0 {
				continue // an arm64 image, which has no time()
			}
			if addr < start || addr >= end {
				t.Errorf("%s address %#x is outside the mapping [%#x, %#x)", name, addr, start, end)
			}
		}
	})
}

// FuzzVDSORange feeds vdsoRangeIn arbitrary text as /proc/<pid>/maps. A range it accepts
// must be non-empty: Locate sizes a read as end-start, which wraps around otherwise.
func FuzzVDSORange(f *testing.F) {
	f.Add("")
	f.Add("7ffd1e5f0000-7ffd1e5f2000 r-xp 00000000 00:00 0                          [vdso]\n")
	f.Add("7ffd1e5f2000-7ffd1e5f0000 r-xp 00000000 00:00 0                          [vdso]\n")
	f.Add("00400000-00452000 r-xp 00000000 08:01 1234  /usr/bin/cat\n[vdso]\n")
	f.Add("-  - - - - [vdso]\n")
	f.Fuzz(func(t *testing.T, maps string) {
		start, end, err := vdsoRangeIn(strings.NewReader(maps), 1)
		if err == nil && end <= start {
			t.Errorf("accepted the empty or reversed range [%#x, %#x)", start, end)
		}
	})
}
