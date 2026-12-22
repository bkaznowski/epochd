//go:build linux

#include "textflag.h"

// func Call(entry, arg1, arg2 uintptr) uintptr
//
// The callee preserves x19-x29 and SP, as the AAPCS64 requires, which covers the
// registers Go cares about (g is in x28). The frame makes the assembler save LR.
TEXT ·Call(SB), NOSPLIT, $16-32
	MOVD entry+0(FP), R2
	MOVD arg1+8(FP), R0
	MOVD arg2+16(FP), R1
	CALL (R2)
	MOVD R0, ret+24(FP)
	RET
