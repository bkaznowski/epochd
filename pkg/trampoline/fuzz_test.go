//go:build linux

package trampoline

import "testing"

// FuzzStateRoundTrip: whatever four values go into EncodeState come back out of
// DecodeState, and a buffer that is too short is an error, not a panic.
func FuzzStateRoundTrip(f *testing.F) {
	f.Add(int64(0), int64(0), uint64(0), uint32(0), 0)
	f.Add(int64(-1), int64(999_999_999), ^uint64(0), ^uint32(0), 31)
	f.Add(int64(1<<62), int64(-5), uint64(3), uint32(7), 40)
	f.Fuzz(func(t *testing.T, sec, nsec int64, mask uint64, gen uint32, short int) {
		b := EncodeState(sec, nsec, mask, gen)
		gs, gn, gm, gg, err := DecodeState(b)
		if err != nil || gs != sec || gn != nsec || gm != mask || gg != gen {
			t.Fatalf("round trip: got (%d, %d, %#x, %d, %v), want (%d, %d, %#x, %d)", gs, gn, gm, gg, err, sec, nsec, mask, gen)
		}
		if short < 0 {
			short = -short
		}
		if short < 0 {
			short = 0
		}
		if n := short % StateSize; n < StateSize {
			if _, _, _, _, err := DecodeState(b[:n]); err == nil {
				t.Errorf("DecodeState accepted a %d byte buffer, StateSize is %d", n, StateSize)
			}
		}
	})
}
