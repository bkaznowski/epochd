//go:build linux

package inject

import (
	"encoding/binary"
	"testing"
)

// Kernels differ in how the vDSO's functions begin. Whichever it is, the hook changes one
// instruction, and is recognised afterwards.
func TestJumpKeepsTheLandingPad(t *testing.T) {
	const from, page = 0x7f0000000840, 0x7f0000000000 - 0x10000
	const other = 0x71003c1f // cmp w0, #15
	h := hook{name: "clock_gettime", addr: from}
	for _, c := range []struct {
		name    string
		first   uint32
		changed int
		signed  bool
	}{
		{"paciasp", insnPACIASP, 1, true},
		{"bti c", insnBTIC, 1, false},
		{"no landing pad", other, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var entry [hookLen]byte
			binary.LittleEndian.PutUint32(entry[:], c.first)
			binary.LittleEndian.PutUint32(entry[4:], other)
			if got := landing(h, entry) != h.entryOffset; got != c.signed {
				t.Errorf("goes to the entry for a signed address: %v, want %v", got, c.signed)
			}
			to := uintptr(page + landing(h, entry))
			b, err := encodeJump(from, to, entry)
			if err != nil {
				t.Fatal(err)
			}
			for i := range 2 {
				same := [4]byte(b[4*i:]) == [4]byte(entry[4*i:])
				if same == (i == c.changed) {
					t.Errorf("instruction %d unchanged: %v", i, same)
				}
			}
			if got, ok := decodeJump(from, b); !ok || got != to {
				t.Errorf("decodeJump = %#x, %v, want %#x", got, ok, to)
			}
			if got := landing(h, b); uintptr(page+got) != to {
				t.Errorf("landing changed with the hook to %#x", got)
			}
			if _, ok := decodeJump(from, entry); ok {
				t.Error("the entry without the hook counts as a jump")
			}
		})
	}
}
