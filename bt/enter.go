package bt

import "unsafe"

// enter calls translated code at fn with the C ABI. cpu is a pointer, not a
// uintptr: enter's large frame may grow (move) the goroutine stack in its
// prologue, and only pointer arguments are adjusted when that happens, so a
// CPU on the stack still reaches the translated code at its new address.
func enter(fn uintptr, cpu unsafe.Pointer, mem uintptr) uintptr

// Enter runs translated code: blk with the CPU cpu and guest memory at mem.
// It returns the next guest PC; CPU.Exit says why it stopped.
func Enter(blk *Block, cpu *CPU, mem uintptr) uint64 {
	return uint64(enter(blk.Entry, unsafe.Pointer(cpu), mem))
}
