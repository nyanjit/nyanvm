#include "textflag.h"

// Offsets in siginfo and the arm64 machine context.
#define SI_CODE 8
#ifdef GOOS_darwin
#define SI_ADDR 24
#define UC_MCONTEXT 48
#define UC_REGS 16
#define UC_PC 272
#define SIGBUS 10
#else
#define SI_ADDR 16
#define UC_REGS 184 // uc_mcontext.regs[0]
#define UC_PC 440   // uc_mcontext.pc
#define SYS_rt_sigaction 134
#define SIGBUS 7
#endif

// func trampAddr() uintptr
TEXT ·trampAddr(SB), NOSPLIT, $0-8
	MOVD	$·faultTramp(SB), R0
	MOVD	R0, ret+0(FP)
	RET

// faultTramp is the SIGSEGV and SIGBUS handler: R0 = signal, R1 = siginfo, R2 =
// ucontext, LR = the sigreturn trampoline. It uses only R3-R16 so
// that chaining can tail-branch to the previous handler with the
// arguments and LR intact.
TEXT ·faultTramp(SB), NOSPLIT|NOFRAME, $0
	// Forward explicitly sent signals to the previous handler.
	MOVW	SI_CODE(R1), R3
	CMPW	$0, R3
	BLE	chain
#ifdef GOOS_darwin
	CMPW	$3, R3 // SEGV_* and BUS_* hardware fault codes
	BHI	chain
	MOVD	UC_MCONTEXT(R2), R16
	CBZ	R16, chain
#else
	MOVD	R2, R16
#endif
	MOVD	UC_PC(R16), R3
	// Directory lookup: top[pc>>30], then leaf[(pc>>12)&(1<<18-1)].
	LSR	$30, R3, R4
	CMP	$(1<<18), R4
	BHS	chain
	MOVD	·dirTop(SB), R5
	CBZ	R5, chain
	MOVD	(R5)(R4<<3), R6
	CBZ	R6, chain
	UBFX	$12, R3, $18, R7
	MOVD	(R6)(R7<<3), R8
	CBZ	R8, chain
	// R8 is the page's list: [cap, n, records...]. Search each record,
	// last first; a cleared entry (0) is skipped. The count is read with
	// acquire semantics: Register writes an entry before publishing it.
	ADD	$8, R8, R7
	LDAR	(R7), R4 // n
	ADD	$16, R8, R5
next:
	CBZ	R4, chain
	SUB	$1, R4, R4
	MOVD	(R5)(R4<<3), R6
	CBZ	R6, next
	// Binary search the record's entries for start <= pc < end.
	MOVD	0(R6), R9    // hi = n
	MOVD	$0, R10      // lo
	ADD	$16, R6, R11 // entries
search:
	CMP	R9, R10
	BHS	next
	ADD	R9, R10, R12
	LSR	$1, R12, R12 // mid
	MOVD	$24, R13
	MADD	R13, R11, R12, R13 // &entries[mid]
	MOVD	0(R13), R14
	CMP	R14, R3
	BLO	below
	MOVD	8(R13), R14
	CMP	R14, R3
	BHS	above
	// Found: resume at the target with the fault address in the
	// record's address register.
	MOVD	16(R13), R14
	MOVD	8(R6), R15
	ADD	$(UC_REGS/8), R15, R15
	MOVD	SI_ADDR(R1), R4
	MOVD	R4, (R16)(R15<<3)
	MOVD	R14, UC_PC(R16)
	RET
below:
	MOVD	R12, R9
	B	search
above:
	ADD	$1, R12, R10
	B	search

chain:
	MOVD	·oldSegv(SB), R3
	CMPW	$SIGBUS, R0
	BNE	2(PC)
	MOVD	·oldBus(SB), R3
	CMP	$1, R3
	BLS	dfl
	JMP	(R3)
dfl:
	// No handler to chain to: restore the default action and return, so
	// the fault repeats and kills the process. (SIG_IGN cannot ignore a
	// synchronous fault either.)
	MOVD	$·dflAction(SB), R1
	MOVD	$0, R2
#ifdef GOOS_darwin
	SUB	$16, RSP
	MOVD	R30, (RSP)
	MOVD	·libcSigaction(SB), R16
	CALL	(R16)
	MOVD	(RSP), R30
	ADD	$16, RSP
#else
	MOVD	$8, R3
	MOVD	$SYS_rt_sigaction, R8
	SVC
#endif
	RET
