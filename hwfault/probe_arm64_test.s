#include "textflag.h"

// probeLoad loads from addr; its fault handler is probeRecover.
TEXT ·probeLoad(SB), NOSPLIT|NOFRAME, $0-16
	MOVD	addr+0(FP), R0
	MOVD	$0, R9
	MOVD	$0, R16
	MOVD	(R0), R0
	MOVD	R0, ret+8(FP)
	RET

// probeRecover returns the fault address (R16 or R9) in probeLoad's frame.
TEXT ·probeRecover(SB), NOSPLIT|NOFRAME, $0-16
	ORR	R9, R16, R0
	MOVD	R0, ret+8(FP)
	RET

// func probeAddrs() (load, recover uintptr)
TEXT ·probeAddrs(SB), NOSPLIT, $0-16
	MOVD	$·probeLoad(SB), R0
	MOVD	R0, load+0(FP)
	MOVD	$·probeRecover(SB), R0
	MOVD	R0, recover+8(FP)
	RET
