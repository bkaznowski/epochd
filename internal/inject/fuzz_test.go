//go:build linux

package inject

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// checkGap holds what any address gapInMaps returns must satisfy, whatever the input:
// page aligned, at or above the floor it was given, and inside the +-2 GB window the
// trampoline can reach with a rel32 jump.
func checkGap(t *testing.T, addr, near, minAddr uintptr) {
	t.Helper()
	const window = uintptr(1 << 31)
	if addr%pageSize != 0 {
		t.Errorf("gap %#x is not page aligned", addr)
	}
	if addr < minAddr {
		t.Errorf("gap %#x is below the floor %#x", addr, minAddr)
	}
	if addr > near && addr-near > window {
		t.Errorf("gap %#x is more than 2 GB above %#x", addr, near)
	}
	if addr < near && near-addr > window && addr >= pageSize {
		t.Errorf("gap %#x is more than 2 GB below %#x", addr, near)
	}
}

// FuzzGapInMaps feeds gapInMaps arbitrary text as /proc/<pid>/maps: no panic, and any
// gap it returns satisfies checkGap.
func FuzzGapInMaps(f *testing.F) {
	f.Add("", uint64(0x7ffd1e5f0000), uint64(0))
	f.Add("00400000-00452000 r-xp 00000000 08:01 1234  /usr/bin/cat\n7ffd1e5f0000-7ffd1e5f2000 r-xp 0 00:00 0 [vdso]\n", uint64(0x7ffd1e5f0000), uint64(0))
	f.Add("garbage\n\n-\nzz-zz\n", uint64(1), uint64(1<<40))
	f.Add("0-ffffffffffffffff rwxp 0 0:0 0\n", uint64(0x7ffd1e5f0000), uint64(0))
	f.Add("ffffffffff600000-ffffffffff601000 --xp 0 0:0 0 [vsyscall]\n", ^uint64(0), uint64(0))
	// Found by the fuzzer: an address too large to parse, then a line out of order, made
	// the gap wrap around to page 0, below the floor.
	f.Add("-10000000000000000\n1000-7ffd00000000", uint64(140725112995840), uint64(76))
	f.Fuzz(func(t *testing.T, maps string, near, minAddr uint64) {
		addr, err := gapInMaps(strings.NewReader(maps), 1, uintptr(near), uintptr(minAddr))
		if err == nil {
			checkGap(t, addr, uintptr(near), uintptr(minAddr))
		}
	})
}

// A real maps file is sorted and does not overlap, and then the gap that comes back must
// not be inside any mapping. The fuzz test cannot assert that for arbitrary text, so this
// generates well-formed maps files and checks it for each.
func TestGapInMapsNeverReturnsAMappedPage(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 2000; i++ {
		near := uintptr(rng.Int63n(1<<47)) &^ (pageSize - 1)
		var sb strings.Builder
		type span struct{ s, e uintptr }
		var spans []span
		at := uintptr(rng.Int63n(1<<20)) &^ (pageSize - 1)
		for n := rng.Intn(60); n > 0; n-- {
			s := at + uintptr(rng.Int63n(1<<24))&^(pageSize-1)
			// Dense around near, so that the windows are mostly full.
			if rng.Intn(3) == 0 && near > 1<<30 {
				s = near - uintptr(rng.Int63n(1<<31)) + uintptr(rng.Int63n(1<<31))
				s &^= pageSize - 1
				if len(spans) > 0 && s < spans[len(spans)-1].e {
					continue
				}
			}
			e := s + pageSize*uintptr(1+rng.Intn(1<<10))
			spans = append(spans, span{s, e})
			fmt.Fprintf(&sb, "%08x-%08x rw-p 00000000 00:00 0\n", s, e)
			at = e
		}
		addr, err := gapInMaps(strings.NewReader(sb.String()), 1, near, 0)
		if err != nil {
			continue
		}
		checkGap(t, addr, near, 0)
		for _, sp := range spans {
			if addr < sp.e && addr+pageSize > sp.s {
				t.Fatalf("iteration %d: gap %#x overlaps the mapping [%#x, %#x)\n%s", i, addr, sp.s, sp.e, sb.String())
			}
		}
	}
}
