#include "textflag.h"

// func enter(fn uintptr, cpu unsafe.Pointer, mem uintptr) uintptr
//
// Calls translated code (C ABI: x0 = cpu, x1 = mem, result in x0) on this
// frame's reserved area. Translated functions tail-call each other, so the
// stack they use stays within one frame of at most frameBudget bytes. X19 is
// callee-saved under the C ABI and keeps the Go stack pointer across the
// call; X28 (g) is callee-saved too.
TEXT ·enter(SB), 0, $8192-32
	MOVD	fn+0(FP), R16
	MOVD	cpu+8(FP), R0
	MOVD	mem+16(FP), R1
	MOVD	RSP, R19
	ADD	$8176, R19, R20
	AND	$~15, R20
	MOVD	R20, RSP
	CALL	(R16)
	MOVD	R19, RSP
	MOVD	R0, ret+24(FP)
	RET
