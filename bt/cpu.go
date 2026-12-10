// Package bt translates arm64 guest code into host code with nyanjit.
//
// Each guest basic block (or region of blocks) becomes one C-ABI function
//
//	uint64 f(uint64 cpu, uint64 mem) // returns the next guest PC
//
// entered from Go through Enter. A translation that leaves for another
// translated address looks it up in the address space's jump table and
// tail-calls it, so control stays in translated code across blocks.
//
// where cpu is the address of a CPU and mem the host address of guest
// address 0 (mm.Space.Base). Guest registers live in the CPU; a block loads
// what it reads, keeps values in host registers while it runs and writes back
// what it changed before it returns. A block that needs the kernel (svc), an
// emulated instruction or an undefined one sets CPU.Exit and returns.
package bt

import "unsafe"

// Exit reasons in CPU.Exit.
const (
	ExitNone      = 0 // plain control transfer to the returned PC
	ExitSyscall   = 1 // svc #0 executed; the returned PC is the next instruction
	ExitEmulate   = 2 // CPU.ExitInsn at the returned PC needs the Go emulator
	ExitUndefined = 3 // CPU.ExitInsn at the returned PC is not implemented
	ExitBreak     = 4 // brk; the returned PC is the brk
	ExitFetch     = 5 // the returned PC is not executable
	ExitFault     = 6 // a load or store at the returned PC faulted; see FaultAddr, FaultWrite
)

// Page permission bits in the table at CPU.PermBase, one byte per guest page.
const (
	PermRead  = 1
	PermWrite = 2
	PermExec  = 4
)

// CPU is the architectural state of one guest thread. Its layout is shared
// with translated code through the offsets below; keep it pointer-free.
type CPU struct {
	X     [32]uint64 // X[31] is SP; the zero register has no slot
	PC    uint64
	NZCV  uint64 // PSTATE.NZCV in bits 31:28, as MRS NZCV reads it
	TPIDR uint64
	FPCR  uint64
	FPSR  uint64

	Exit     uint64
	ExitInsn uint64

	// PermBase is the host address of the address space's page permission
	// table; translated code checks it before every guest access.
	PermBase   uint64
	FaultAddr  uint64
	FaultWrite uint64

	// JumpTable is the host address of the address space's jump table,
	// through which translated code chains to the next translation; Chain
	// is how many more chained transfers it may make before returning to Go.
	JumpTable uint64
	Chain     uint64

	// Exclusive monitor for LDXR/STXR.
	ExclAddr  uint64
	ExclValue uint64

	V [32][2]uint64 // SIMD&FP registers, low half first
}

var (
	offX     = uint64(unsafe.Offsetof(CPU{}.X))
	offNZCV  = uint64(unsafe.Offsetof(CPU{}.NZCV))
	offTPIDR = uint64(unsafe.Offsetof(CPU{}.TPIDR))
	offFPCR  = uint64(unsafe.Offsetof(CPU{}.FPCR))
	offFPSR  = uint64(unsafe.Offsetof(CPU{}.FPSR))
	offExit  = uint64(unsafe.Offsetof(CPU{}.Exit))
	offInsn  = uint64(unsafe.Offsetof(CPU{}.ExitInsn))
	offPerm  = uint64(unsafe.Offsetof(CPU{}.PermBase))
	offFltA  = uint64(unsafe.Offsetof(CPU{}.FaultAddr))
	offFltW  = uint64(unsafe.Offsetof(CPU{}.FaultWrite))
	offJmpT  = uint64(unsafe.Offsetof(CPU{}.JumpTable))
	offChain = uint64(unsafe.Offsetof(CPU{}.Chain))
	offExclA = uint64(unsafe.Offsetof(CPU{}.ExclAddr))
	offExclV = uint64(unsafe.Offsetof(CPU{}.ExclValue))
	offV     = uint64(unsafe.Offsetof(CPU{}.V))
)

// SP is the stack pointer slot.
const SP = 31
