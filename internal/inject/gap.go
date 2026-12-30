//go:build linux

package inject

// This file finds a free page within reach of the vDSO entry point.

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// findNearbyGap reads /proc/<pid>/maps (while the process is ptrace-stopped,
// so the map is stable) and returns the lowest page-aligned address within
// reach of near that is not currently mapped.  This address is then passed to
// remoteMmap with MAP_FIXED_NOREPLACE so the trampoline lands in jump
// reach of the vDSO.
func findNearbyGap(pid int, near uintptr) (uintptr, error) {
	return findNearbyGapFrom(pid, near, 0)
}

// findNearbyGapFrom is findNearbyGap restricted to addresses at or above
// minAddr, so a caller whose first choice turned out to be taken can ask for
// the next one.
func findNearbyGapFrom(pid int, near, minAddr uintptr) (uintptr, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return 0, fmt.Errorf("findNearbyGap: open maps: %w", err)
	}
	defer f.Close()
	return gapInMaps(f, pid, near, minAddr)
}

// gapInMaps is findNearbyGapFrom on the text of a maps file, which is what the fuzz
// test feeds it. pid is used only in the error message.
func gapInMaps(maps io.Reader, pid int, near, minAddr uintptr) (uintptr, error) {
	const window = jumpReach

	// Compute lo/hi with underflow/overflow protection.
	lo := near - window
	if lo > near {
		lo = pageSize // unsigned underflow — clamp near zero
	}
	if lo < minAddr {
		lo = minAddr
	}
	hi := near + window
	if hi < near {
		hi = ^uintptr(0) - pageSize // unsigned overflow — clamp near top
	}

	// Walk the sorted map entries and search each gap between consecutive spans.
	prev := lo
	sc := bufio.NewScanner(maps)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 1 {
			continue
		}
		dash := strings.IndexByte(fields[0], '-')
		if dash < 0 {
			continue
		}
		s := parseHexAddr(fields[0][:dash])
		e := parseHexAddr(fields[0][dash+1:])

		// Skip spans entirely below our window.
		if e <= lo {
			prev = e
			continue
		}
		// Stop once we're entirely above our window.
		if s >= hi {
			break
		}

		// Gap between prev and s (clipped to [lo, hi]).
		gapStart := prev
		gapEnd := s
		if gapStart < lo {
			gapStart = lo
		}
		if gapEnd > hi {
			gapEnd = hi
		}
		// Align gapStart up to a page boundary. A real maps file is sorted, but a line out of
		// order (or an address too large to parse) must not turn into a wrapped-around result.
		if aligned, ok := alignUp(gapStart); ok && aligned >= lo && aligned+pageSize > aligned && aligned+pageSize <= gapEnd {
			return aligned, nil
		}

		if e > prev {
			prev = e
		}
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("findNearbyGap: scan: %w", err)
	}

	// Gap after the last span within the window.
	gapStart := prev
	if gapStart < lo {
		gapStart = lo
	}
	if aligned, ok := alignUp(gapStart); ok && aligned >= lo && aligned+pageSize > aligned && aligned+pageSize <= hi {
		return aligned, nil
	}

	return 0, fmt.Errorf("findNearbyGap: no free page within reach of 0x%x in pid %d", near, pid)
}

// alignUp rounds x up to a page boundary; ok is false if that would wrap past the top of
// the address space.
func alignUp(x uintptr) (aligned uintptr, ok bool) {
	aligned = (x + pageSize - 1) &^ (pageSize - 1)
	return aligned, aligned >= x
}

func parseHexAddr(s string) uintptr {
	v, _ := strconv.ParseUint(s, 16, 64)
	return uintptr(v)
}
