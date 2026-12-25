//go:build linux

// Package trampoline holds the compiled vDSO hook payload and the helpers
// needed to encode and decode the state struct that sits at the end of it.
//
// The payload is built from trampoline.c and link.ld by build.sh. That script
// also regenerates offsets_generated.go (the entry and state offsets, read from
// the linked ELF's symbol table rather than counted by hand) and records a hash
// of the sources; the tests in this package fail if the committed artifacts
// disagree with each other or with the sources.
package trampoline

import (
	"encoding/binary"
	"fmt"
	"time"
)

// Payload is embedded by payload_amd64.go and payload_arm64.go.

// ClockGettimeEntryOffset, GettimeofdayEntryOffset, TimeEntryOffset and
// StateOffset are defined in offsets_generated.go. inject.go computes the
// JMP-rel32 target for a given vDSO function as (trampoline page base) +
// (its EntryOffset).

// State field offsets within Payload (absolute, not relative to StateOffset).
// Use these when computing the address to pass to procmem.WriteMem.
const (
	FieldOffsetSec   = StateOffset + 0  // int64
	FieldOffsetNsec  = StateOffset + 8  // int64
	FieldEnabledMask = StateOffset + 16 // uint64, bit 0 = CLOCK_REALTIME, bit 1 = freeze
	FieldGeneration  = StateOffset + 24 // uint32: the seqlock sequence (even = stable, odd = being written); see inject.writeSeqlocked
	FieldCheck       = StateOffset + 28 // uint32: checksum of the first three, written along with them
)

// Mask values for the enabledMask field.
const (
	// MaskEnabled activates CLOCK_REALTIME interception in advancing mode.
	MaskEnabled = uint64(1)
	// MaskFrozen activates both interception and freeze mode: time.Now() always
	// returns the stored absolute timestamp regardless of real time passing.
	MaskFrozen = uint64(3)
)

// StateSize is the byte length of the mutable state struct.
const StateSize = 32 // 8+8+8+4+4

// EncodeState serialises the four state fields into the 32-byte layout that the
// injected trampoline reads from the state struct.  Pass the result to
// procmem.WriteMem at the handle's StateAddr to update the fake time without
// stopping the target process.
//
// generation is stored in the sequence word, which the hooks treat as a seqlock
// (even = the fields are stable). Do not write the result to a live process in one
// piece: that is a torn read waiting to happen. inject.writeSeqlocked is how a live
// update is made; this is for building the initial payload and for tests.
func EncodeState(offsetSec, offsetNsec int64, mask uint64, generation uint32) []byte {
	b := make([]byte, StateSize)
	binary.LittleEndian.PutUint64(b[0:], uint64(offsetSec))
	binary.LittleEndian.PutUint64(b[8:], uint64(offsetNsec))
	binary.LittleEndian.PutUint64(b[16:], mask)
	binary.LittleEndian.PutUint32(b[24:], generation)
	binary.LittleEndian.PutUint32(b[28:], stateCheck(offsetSec, offsetNsec, mask))
	return b
}

// stateCheck is the checksum that lets a hook tell a whole copy of the fields from a mix
// of two updates. state_check in trampoline.c computes the same.
func stateCheck(sec, nsec int64, mask uint64) uint32 {
	const k = 0x9E3779B97F4A7C15
	x := uint64(sec)
	x = (x^x>>32)*k + uint64(nsec)
	x = (x^x>>32)*k + mask
	x = (x ^ x>>32) * k
	return uint32(x >> 32)
}

// DecodeState deserialises the four state fields from a 32-byte buffer.
func DecodeState(b []byte) (offsetSec, offsetNsec int64, mask uint64, generation uint32, err error) {
	if len(b) < StateSize {
		err = fmt.Errorf("trampoline: DecodeState: buffer too short (%d < %d)", len(b), StateSize)
		return
	}
	offsetSec = int64(binary.LittleEndian.Uint64(b[0:]))
	offsetNsec = int64(binary.LittleEndian.Uint64(b[8:]))
	mask = binary.LittleEndian.Uint64(b[16:])
	generation = binary.LittleEndian.Uint32(b[24:])
	return
}

// Offset returns the (sec, nsec) such that base + sec seconds + nsec nanoseconds
// equals target, which is what the state struct holds in advancing mode. Each is
// in (-1e9, 1e9) for nsec, and the stubs normalise the sum.
//
// It works in whole seconds and nanoseconds on purpose. Subtracting the two
// times gives a time.Duration, which holds at most about 292 years either way and
// silently saturates beyond that, so a target in the year 2500, or the zero
// time.Time, used to get the wrong offset without any error.
func Offset(target, base time.Time) (sec, nsec int64) {
	sec = target.Unix() - base.Unix()
	nsec = int64(target.Nanosecond()) - int64(base.Nanosecond())
	return sec, nsec
}
