//go:build linux

package inject

import (
	"strings"
	"testing"

	"github.com/bkaznowski/epochd/internal/trampoline"
)

// The page is chosen by its distance from clock_gettime. The other functions must reach it
// too, wherever in the vDSO they are, from either end of what is searched.
func TestEveryEntryReachesAPageAtTheLimit(t *testing.T) {
	const near = uintptr(0x7ffd00000ff0)
	const vdsoSize = 0x4000
	lowest, err := gapInMaps(strings.NewReader(""), 1, near, 0)
	if err != nil {
		t.Fatal(err)
	}
	highest := (near + jumpReach) &^ (pageSize - 1)
	for _, page := range []uintptr{lowest, highest} {
		for _, entry := range []uintptr{near - vdsoSize, near, near + vdsoSize} {
			for _, offset := range []int{0, trampoline.StateOffset} {
				if _, err := encodeJump(entry, page+uintptr(offset), [hookLen]byte{}); err != nil {
					t.Errorf("clock_gettime at %#x, another function at %#x: %v", near, entry, err)
				}
			}
		}
	}
}
