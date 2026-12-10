package bt

import (
	"fmt"
	"math/bits"
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/nyanjit/nyanvm/mm"
)

// The interpreter is the first tier: code runs on it until it has been
// entered often enough to be worth compiling (see Translator.Cold). Most
// of a short program's code runs only a few times: in a busybox script,
// half of the blocks ran at most four times, and compiling them cost far
// more than running them would.
//
// It implements the integer instructions, branches, system instructions,
// loads and stores (including SIMD&FP ones, which only move bytes) and
// 32- and 64-bit exclusives. It stops before anything else, and the
// caller compiles a block there. Its state is the translated code's: the
// same CPU, the same exits, guest memory checked against the same
// permission table, and exclusives on the same monitor (CPU.ExclAddr,
// CPU.ExclValue), so a sequence can move between the tiers at any block.

// Stop says why Interpret returned.
type Stop int

const (
	// Stepped: it ran to the end of a block (a branch) or its step
	// budget; CPU.Exit is ExitNone and next is where to continue.
	Stepped Stop = iota
	// Unsupported: it stopped before the instruction at next, which it
	// does not implement, without running it.
	Unsupported
	// Exited: CPU.Exit says why, as after Enter, with next the PC Enter
	// would have returned.
	Exited
)

// Interpret runs guest code from pc with the CPU, the guest memory window
// at mem and its page permission table at perm. It reads code through
// fetch, or straight from the window when fetch is nil. At the end of a
// block it goes on to the next one while more (if not nil) says so, up to
// maxInterpretBlocks blocks: a round trip through the caller's dispatch
// loop costs more than a short block.
func Interpret(c *CPU, mem, perm unsafe.Pointer, fetch Fetch, pc uint64, more func(next uint64) bool) (next uint64, stop Stop) {
	x := interp{c: c, mem: mem, perm: perm, pc: pc}
	// The permission table says what is mapped, but another thread can
	// unmap a page between the check and the access: such a fault becomes
	// a panic, reported as a guest fault.
	old := debug.SetPanicOnFault(true)
	defer func() {
		debug.SetPanicOnFault(old)
		if r := recover(); r != nil {
			e, ok := r.(interface{ Addr() uintptr })
			if _, isRuntime := r.(runtime.Error); !ok || !isRuntime {
				panic(r)
			}
			c.FaultAddr = uint64(e.Addr() - uintptr(mem))
			c.FaultWrite = 0
			if x.writing {
				c.FaultWrite = 1
			}
			c.Exit = ExitFault
			next, stop = x.pc, Exited
		}
	}()
	codePage := ^uint64(0) // the page last found executable
	blocks := 0
	for i := 0; i < MaxBlockInsns; i++ {
		var insn uint32
		var ok bool
		if fetch != nil {
			insn, ok = fetch(x.pc)
		} else if x.pc&3 == 0 && x.pc < mm.WindowSize {
			if pg := x.pc >> mm.PageShift; pg == codePage || *(*byte)(unsafe.Add(perm, pg))&PermExec != 0 {
				codePage, ok = pg, true
				insn = *(*uint32)(unsafe.Add(mem, x.pc))
			}
		}
		if !ok {
			if i == 0 {
				c.Exit = ExitFetch
				return x.pc, Exited
			}
			return x.pc, Stepped
		}
		switch r := x.step(insn); r {
		case stepNext:
			x.pc += 4
		case stepBranch:
			if blocks++; more == nil || blocks >= maxInterpretBlocks || !more(x.next) {
				return x.next, Stepped
			}
			x.pc, i = x.next, -1
		case stepUnsupported:
			// The instructions the compiled tiers leave to Go (system
			// registers, cache maintenance, FP rounding) run here too.
			// Emulate changes nothing when it declines.
			if Emulate(c, insn) {
				x.pc += 4
				continue
			}
			if declineLog != "" {
				noteDeclined(x.pc, insn)
			}
			return x.pc, Unsupported
		case stepExit:
			return x.next, Exited
		}
	}
	return x.pc, Stepped
}

// maxInterpretBlocks bounds the blocks one Interpret call runs.
const maxInterpretBlocks = 256

type interp struct {
	c       *CPU
	mem     unsafe.Pointer
	perm    unsafe.Pointer
	pc      uint64
	next    uint64 // branch target or exit PC (stepBranch, stepExit)
	writing bool   // the access in progress is a store
}

type stepResult int

const (
	stepNext stepResult = iota
	stepBranch
	stepUnsupported
	stepExit
)

// Registers. Register 31 is XZR in r and set, SP in rsp and setSP.

func (x *interp) r(n int) uint64 {
	if n == 31 {
		return 0
	}
	return x.c.X[n]
}

func (x *interp) rsp(n int) uint64 { return x.c.X[n] }

func (x *interp) set(n int, v uint64, is64 bool) {
	if n == 31 {
		return
	}
	if !is64 {
		v = uint64(uint32(v))
	}
	x.c.X[n] = v
}

func (x *interp) setSP(n int, v uint64, is64 bool) {
	if !is64 {
		v = uint64(uint32(v))
	}
	x.c.X[n] = v
}

func (x *interp) branch(target uint64) stepResult {
	x.next = target
	return stepBranch
}

func (x *interp) exit(reason, next uint64) stepResult {
	x.c.Exit = reason
	x.next = next
	return stepExit
}

// Memory.

// access returns the host address of the guest range [a, a+size), or
// records a fault at its first inaccessible byte (as translated code does)
// and returns false.
func (x *interp) access(a, size uint64, write bool) (unsafe.Pointer, bool) {
	need := byte(PermRead)
	if write {
		need = PermWrite
	}
	x.writing = write
	p0 := (a & mm.Mask) >> mm.PageShift
	if *(*byte)(unsafe.Add(x.perm, p0))&need == 0 {
		x.fault(a, write)
		return nil, false
	}
	last := a + size - 1
	if p1 := (last & mm.Mask) >> mm.PageShift; p1 != p0 && *(*byte)(unsafe.Add(x.perm, p1))&need == 0 {
		x.fault(last&^(mm.PageSize-1), write)
		return nil, false
	}
	return unsafe.Add(x.mem, a&mm.Mask), true
}

func (x *interp) fault(a uint64, write bool) {
	x.c.FaultAddr = a
	x.c.FaultWrite = 0
	if write {
		x.c.FaultWrite = 1
	}
	x.c.Exit = ExitFault
	x.next = x.pc
}

func load(p unsafe.Pointer, size uint64) uint64 {
	switch size {
	case 1:
		return uint64(*(*uint8)(p))
	case 2:
		return uint64(*(*uint16)(p))
	case 4:
		return uint64(*(*uint32)(p))
	}
	return *(*uint64)(p)
}

func store(p unsafe.Pointer, size, v uint64) {
	switch size {
	case 1:
		*(*uint8)(p) = uint8(v)
	case 2:
		*(*uint16)(p) = uint16(v)
	case 4:
		*(*uint32)(p) = uint32(v)
	default:
		*(*uint64)(p) = v
	}
}

// The step function decodes one instruction. A handler that does not
// implement an encoding returns stepUnsupported before changing any state.

func (x *interp) step(insn uint32) stepResult {
	switch {
	case insn&0x1c000000 == 0x14000000:
		return x.branchSys(insn)
	case insn&0x1c000000 == 0x10000000:
		return x.dpImm(insn)
	case insn&0x0e000000 == 0x0a000000:
		return x.dpReg(insn)
	case insn&0x0a000000 == 0x08000000:
		return x.ldst(insn)
	case insn&0xff3e7c00 == 0x1e224000: // FCVT (between precisions)
		return x.fcvtPrecision(insn)
	case insn&0x7f3e0000 == 0x1e020000, insn&0x7f3e0000 == 0x1e180000: // [SU]CVTF, FCVTZ[SU] (fixed-point)
		return x.fpFixed(insn)
	case insn&0x7f000000 == 0x1e000000: // scalar FP, FP <-> integer
		if insn&0x7f20fc00 == 0x1e200000 {
			if r := x.fmovGeneral(insn); r != stepUnsupported {
				return r
			}
		}
		return x.fp(insn)
	case insn&0xbfe08c00 == 0x0e000000:
		return x.simdTable(insn)
	case insn&0x9ff80400 == 0x0f000400:
		return x.simdModImm(insn)
	case insn&0x9fe08400 == 0x0e000400:
		return x.simdCopy(insn)
	case insn&0x80000000 == 0:
		return x.simd(insn)
	}
	return stepUnsupported
}

// Flags.

const (
	flagN = 1 << 31
	flagZ = 1 << 30
	flagC = 1 << 29
	flagV = 1 << 28
)

func condHolds(cond uint32, nzcv uint64) bool {
	n, z, c, v := nzcv&flagN != 0, nzcv&flagZ != 0, nzcv&flagC != 0, nzcv&flagV != 0
	var r bool
	switch cond >> 1 {
	case 0:
		r = z
	case 1:
		r = c
	case 2:
		r = n
	case 3:
		r = v
	case 4:
		r = c && !z
	case 5:
		r = n == v
	case 6:
		r = n == v && !z
	default:
		return true // AL, NV
	}
	if cond&1 != 0 {
		r = !r
	}
	return r
}

// addWithCarry returns x + y + carry at the width and its NZCV.
func addWithCarry(a, b, carry uint64, is64 bool) (uint64, uint64) {
	var res, c, sign uint64
	if is64 {
		var c1, c2 uint64
		res, c1 = bits.Add64(a, b, 0)
		res, c2 = bits.Add64(res, carry, 0)
		c = c1 | c2
		sign = 63
	} else {
		a, b = uint64(uint32(a)), uint64(uint32(b))
		full := a + b + carry
		res, c = uint64(uint32(full)), full>>32&1
		sign = 31
	}
	f := c << 29
	if res>>sign&1 != 0 {
		f |= flagN
	}
	if res == 0 {
		f |= flagZ
	}
	if ((a^res)&(b^res))>>sign&1 != 0 {
		f |= flagV
	}
	return res, f
}

func logicFlags(res uint64, is64 bool) uint64 {
	var f uint64
	if is64 && res>>63 != 0 || !is64 && res>>31&1 != 0 {
		f |= flagN
	}
	if res == 0 {
		f |= flagZ
	}
	return f
}

func width(is64 bool) uint {
	if is64 {
		return 64
	}
	return 32
}

func shiftValue(v uint64, typ uint32, amount uint, is64 bool) uint64 {
	w := width(is64)
	v &= ones(w)
	amount %= w
	switch typ {
	case 0:
		v <<= amount
	case 1:
		v >>= amount
	case 2:
		if is64 {
			v = uint64(int64(v) >> amount)
		} else {
			v = uint64(uint32(int32(uint32(v)) >> amount))
		}
	case 3:
		if amount != 0 {
			v = v>>amount | v<<(w-amount)
		}
	}
	return v & ones(w)
}

func extendValue(v uint64, option uint32, shift uint) uint64 {
	switch option {
	case 0:
		v = uint64(uint8(v))
	case 1:
		v = uint64(uint16(v))
	case 2:
		v = uint64(uint32(v))
	case 4:
		v = uint64(int64(int8(v)))
	case 5:
		v = uint64(int64(int16(v)))
	case 6:
		v = uint64(int64(int32(v)))
	}
	return v << shift
}

// Branches, exceptions and system instructions.

func (x *interp) branchSys(insn uint32) stepResult {
	pc := x.pc
	switch {
	case insn&0x7c000000 == 0x14000000: // B, BL
		target := pc + uint64(sext(field(insn, 0, 26), 26)<<2)
		if insn>>31 != 0 {
			x.c.X[30] = pc + 4
		}
		return x.branch(target)
	case insn&0x7e000000 == 0x34000000: // CBZ, CBNZ
		v := x.r(rd(insn))
		if !sf(insn) {
			v = uint64(uint32(v))
		}
		if (v == 0) == (field(insn, 24, 1) == 0) {
			return x.branch(pc + uint64(sext(field(insn, 5, 19), 19)<<2))
		}
		return x.branch(pc + 4)
	case insn&0x7e000000 == 0x36000000: // TBZ, TBNZ
		bit := field(insn, 31, 1)<<5 | field(insn, 19, 5)
		set := x.r(rd(insn))>>bit&1 != 0
		if set == (field(insn, 24, 1) != 0) {
			return x.branch(pc + uint64(sext(field(insn, 5, 14), 14)<<2))
		}
		return x.branch(pc + 4)
	case insn&0xff000010 == 0x54000000: // B.cond
		if condHolds(field(insn, 0, 4), x.c.NZCV) {
			return x.branch(pc + uint64(sext(field(insn, 5, 19), 19)<<2))
		}
		return x.branch(pc + 4)
	case insn&0xfffffc1f == 0xd61f0000: // BR
		return x.branch(x.r(rn(insn)))
	case insn&0xfffffc1f == 0xd63f0000: // BLR
		target := x.r(rn(insn))
		x.c.X[30] = pc + 4
		return x.branch(target)
	case insn&0xfffffc1f == 0xd65f0000: // RET
		return x.branch(x.r(rn(insn)))
	case insn&0xffe0001f == 0xd4000001: // SVC
		return x.exit(ExitSyscall, pc+4)
	case insn&0xffe0001f == 0xd4200000: // BRK
		x.c.ExitInsn = uint64(insn)
		return x.exit(ExitBreak, pc)
	case insn&0xfffff01f == 0xd503201f: // hints: NOP, YIELD, BTI, PAC on cores without it
		return stepNext
	case insn&0xfffff0ff == 0xd503305f: // CLREX
		x.c.ExclAddr = ^uint64(0)
		return stepNext
	case insn&0xfffff0df == 0xd503309f: // DSB, DMB
		fence()
		return stepNext
	case insn&0xfffff0ff == 0xd50330df: // ISB
		return stepNext
	case insn&0xfff00000 == 0xd5300000: // MRS
		v, ok := x.readSys(field(insn, 5, 15))
		if !ok {
			return stepUnsupported
		}
		x.set(rd(insn), v, true)
		return stepNext
	case insn&0xfff00000 == 0xd5100000: // MSR (register)
		if !x.writeSys(field(insn, 5, 15), x.r(rd(insn))) {
			return stepUnsupported
		}
		return stepNext
	}
	return stepUnsupported
}

// fence orders memory as DMB ISH does: an atomic read-modify-write with
// acquire-release semantics keeps earlier accesses before it and later
// ones after it.
var fenceWord uint64

func fence() { atomic.AddUint64(&fenceWord, 0) }

// System registers by their 15-bit op0:op1:CRn:CRm:op2 encoding.
const (
	sysNZCV  = 0x5a10
	sysFPCR  = 0x5a20
	sysFPSR  = 0x5a21
	sysTPIDR = 0x5e82
)

func (x *interp) readSys(reg uint32) (uint64, bool) {
	switch reg {
	case sysNZCV:
		return x.c.NZCV, true
	case sysFPCR:
		return x.c.FPCR, true
	case sysFPSR:
		return x.c.FPSR, true
	case sysTPIDR:
		return x.c.TPIDR, true
	}
	return 0, false
}

func (x *interp) writeSys(reg uint32, v uint64) bool {
	switch reg {
	case sysNZCV:
		x.c.NZCV = v & 0xf0000000
	case sysFPCR:
		x.c.FPCR = uint64(uint32(v))
	case sysFPSR:
		x.c.FPSR = uint64(uint32(v))
	case sysTPIDR:
		x.c.TPIDR = v
	default:
		return false
	}
	return true
}

// Data processing, immediate.

func (x *interp) dpImm(insn uint32) stepResult {
	is64 := sf(insn)
	d, n := rd(insn), rn(insn)
	switch {
	case insn&0x1f000000 == 0x10000000: // ADR, ADRP
		imm := uint64(sext(field(insn, 5, 19)<<2|field(insn, 29, 2), 21))
		if insn>>31 == 0 {
			x.set(d, x.pc+imm, true)
		} else {
			x.set(d, x.pc&^0xfff+imm<<12, true)
		}
		return stepNext
	case insn&0x1f800000 == 0x11000000: // ADD, ADDS, SUB, SUBS (immediate)
		imm := uint64(field(insn, 10, 12))
		if field(insn, 22, 1) != 0 {
			imm <<= 12
		}
		sub, setFlags := field(insn, 30, 1) != 0, field(insn, 29, 1) != 0
		a := x.rsp(n)
		var res, flags uint64
		if sub {
			res, flags = addWithCarry(a, ^imm, 1, is64)
		} else {
			res, flags = addWithCarry(a, imm, 0, is64)
		}
		if setFlags {
			x.c.NZCV = flags
			x.set(d, res, is64)
		} else {
			x.setSP(d, res, is64)
		}
		return stepNext
	case insn&0x1f800000 == 0x12000000: // logical (immediate)
		if !is64 && field(insn, 22, 1) != 0 {
			return stepUnsupported
		}
		imm, ok := decodeBitMasks(field(insn, 22, 1), field(insn, 10, 6), field(insn, 16, 6), true, width(is64))
		if !ok {
			return stepUnsupported
		}
		a := x.r(n)
		var res uint64
		switch field(insn, 29, 2) {
		case 0, 3:
			res = a & imm
		case 1:
			res = a | imm
		case 2:
			res = a ^ imm
		}
		res &= ones(width(is64))
		if field(insn, 29, 2) == 3 {
			x.c.NZCV = logicFlags(res, is64)
			x.set(d, res, is64)
		} else {
			x.setSP(d, res, is64)
		}
		return stepNext
	case insn&0x1f800000 == 0x12800000: // MOVN, MOVZ, MOVK
		hw := field(insn, 21, 2)
		if !is64 && hw > 1 {
			return stepUnsupported
		}
		shift := 16 * hw
		imm := uint64(field(insn, 5, 16)) << shift
		switch field(insn, 29, 2) {
		case 0:
			x.set(d, ^imm, is64)
		case 2:
			x.set(d, imm, is64)
		case 3:
			x.set(d, x.r(d)&^(0xffff<<shift)|imm, is64)
		default:
			return stepUnsupported
		}
		return stepNext
	case insn&0x1f800000 == 0x13000000: // SBFM, BFM, UBFM
		return x.bitfield(insn)
	case insn&0x1f800000 == 0x13800000: // EXTR
		if field(insn, 22, 1) != field(insn, 31, 1) || field(insn, 21, 1) != 0 || field(insn, 29, 2) != 0 {
			return stepUnsupported
		}
		lsb := uint(field(insn, 10, 6))
		hi, lo := x.r(n), x.r(rm(insn))
		var res uint64
		if is64 {
			if lsb == 0 {
				res = lo
			} else {
				res = lo>>lsb | hi<<(64-lsb)
			}
		} else {
			if lsb >= 32 {
				return stepUnsupported
			}
			res = (uint64(uint32(hi))<<32 | uint64(uint32(lo))) >> lsb
		}
		x.set(d, res, is64)
		return stepNext
	}
	return stepUnsupported
}

// bitfield implements SBFM, BFM and UBFM (and with them LSL, LSR, ASR,
// SXT*, UXT*, [SU]BFX, [SU]BFIZ, BFI and BFXIL).
func (x *interp) bitfield(insn uint32) stepResult {
	is64 := sf(insn)
	if field(insn, 22, 1) != field(insn, 31, 1) {
		return stepUnsupported
	}
	w := width(is64)
	r, s := uint(field(insn, 16, 6)), uint(field(insn, 10, 6))
	if r >= w || s >= w {
		return stepUnsupported
	}
	opc := field(insn, 29, 2)
	if opc == 3 {
		return stepUnsupported
	}
	src := x.r(rn(insn)) & ones(w)
	d := rd(insn)
	var res, fieldMask uint64
	var top uint // the highest bit of the field in the result
	if s >= r {
		// Bits r..s of src go to the bottom.
		width := s - r + 1
		res = src >> r & ones(width)
		fieldMask = ones(width)
		top = width - 1
	} else {
		// Bits 0..s of src go to bit w-r up.
		width, lsb := s+1, w-r
		res = (src & ones(width)) << lsb
		fieldMask = ones(width) << lsb
		top = lsb + width - 1
	}
	switch opc {
	case 0: // SBFM: sign-extend from the field's top bit
		if res>>top&1 != 0 {
			res |= ones(w) &^ ones(top+1)
		}
	case 1: // BFM: the other bits from the destination
		res = x.r(d)&^fieldMask | res
	}
	x.set(d, res&ones(w), is64)
	return stepNext
}

// Data processing, register.

func (x *interp) dpReg(insn uint32) stepResult {
	is64 := sf(insn)
	w := width(is64)
	d, n, m := rd(insn), rn(insn), rm(insn)
	switch {
	case insn&0x1f000000 == 0x0a000000: // logical (shifted register)
		amount := uint(field(insn, 10, 6))
		if !is64 && amount >= 32 {
			return stepUnsupported
		}
		b := shiftValue(x.r(m), field(insn, 22, 2), amount, is64)
		if field(insn, 21, 1) != 0 {
			b = ^b
		}
		a := x.r(n)
		var res uint64
		switch field(insn, 29, 2) {
		case 0, 3:
			res = a & b
		case 1:
			res = a | b
		case 2:
			res = a ^ b
		}
		res &= ones(w)
		if field(insn, 29, 2) == 3 {
			x.c.NZCV = logicFlags(res, is64)
		}
		x.set(d, res, is64)
		return stepNext
	case insn&0x1f200000 == 0x0b000000: // ADD/SUB (shifted register)
		typ, amount := field(insn, 22, 2), uint(field(insn, 10, 6))
		if typ == 3 || !is64 && amount >= 32 {
			return stepUnsupported
		}
		b := shiftValue(x.r(m), typ, amount, is64)
		res, flags := x.addSub(x.r(n), b, insn)
		if field(insn, 29, 1) != 0 {
			x.c.NZCV = flags
		}
		x.set(d, res, is64)
		return stepNext
	case insn&0x1f200000 == 0x0b200000: // ADD/SUB (extended register)
		shift := uint(field(insn, 10, 3))
		if field(insn, 22, 2) != 0 || shift > 4 {
			return stepUnsupported
		}
		b := extendValue(x.r(m), field(insn, 13, 3), shift)
		res, flags := x.addSub(x.rsp(n), b, insn)
		if field(insn, 29, 1) != 0 {
			x.c.NZCV = flags
			x.set(d, res, is64)
		} else {
			x.setSP(d, res, is64)
		}
		return stepNext
	case insn&0x1fe0fc00 == 0x1a000000: // ADC, ADCS, SBC, SBCS
		b := x.r(m)
		if field(insn, 30, 1) != 0 {
			b = ^b
		}
		res, flags := addWithCarry(x.r(n), b, x.c.NZCV>>29&1, is64)
		if field(insn, 29, 1) != 0 {
			x.c.NZCV = flags
		}
		x.set(d, res, is64)
		return stepNext
	case insn&0x1fe00410 == 0x1a400000 && field(insn, 29, 1) == 1: // CCMN, CCMP
		if !condHolds(field(insn, 12, 4), x.c.NZCV) {
			x.c.NZCV = uint64(field(insn, 0, 4)) << 28
			return stepNext
		}
		var b uint64
		if field(insn, 11, 1) != 0 {
			b = uint64(field(insn, 16, 5))
		} else {
			b = x.r(m)
		}
		if field(insn, 30, 1) != 0 {
			_, x.c.NZCV = addWithCarry(x.r(n), ^b, 1, is64)
		} else {
			_, x.c.NZCV = addWithCarry(x.r(n), b, 0, is64)
		}
		return stepNext
	case insn&0x1fe00800 == 0x1a800000 && field(insn, 29, 1) == 0: // CSEL, CSINC, CSINV, CSNEG
		var res uint64
		if condHolds(field(insn, 12, 4), x.c.NZCV) {
			res = x.r(n)
		} else {
			res = x.r(m)
			switch field(insn, 30, 1)<<1 | field(insn, 10, 1) {
			case 1:
				res++
			case 2:
				res = ^res
			case 3:
				res = -res
			}
		}
		x.set(d, res, is64)
		return stepNext
	case insn&0x5fe00000 == 0x1ac00000 && field(insn, 29, 1) == 0: // data processing (2 source)
		a, b := x.r(n)&ones(w), x.r(m)&ones(w)
		var res uint64
		switch field(insn, 10, 6) {
		case 2: // UDIV
			if b != 0 {
				res = a / b
			}
		case 3: // SDIV
			if b != 0 {
				if is64 {
					if int64(a) == -1<<63 && int64(b) == -1 {
						res = a
					} else {
						res = uint64(int64(a) / int64(b))
					}
				} else {
					if int32(a) == -1<<31 && int32(b) == -1 {
						res = a
					} else {
						res = uint64(uint32(int32(a) / int32(b)))
					}
				}
			}
		case 8, 9, 10, 11: // LSLV, LSRV, ASRV, RORV
			res = shiftValue(a, field(insn, 10, 2), uint(b%uint64(w)), is64)
		default:
			return stepUnsupported
		}
		x.set(d, res, is64)
		return stepNext
	case insn&0x5fe00000 == 0x5ac00000 && field(insn, 29, 1) == 0: // data processing (1 source)
		if field(insn, 16, 5) != 0 {
			return stepUnsupported
		}
		a := x.r(n) & ones(w)
		var res uint64
		switch op := field(insn, 10, 6); {
		case op == 0: // RBIT
			res = bits.Reverse64(a) >> (64 - w)
		case op == 1: // REV16
			res = (a&0x00ff00ff00ff00ff)<<8 | (a>>8)&0x00ff00ff00ff00ff
		case op == 2 && is64: // REV32
			res = uint64(bits.ReverseBytes32(uint32(a))) | uint64(bits.ReverseBytes32(uint32(a>>32)))<<32
		case op == 2 || op == 3 && is64: // REV
			if is64 {
				res = bits.ReverseBytes64(a)
			} else {
				res = uint64(bits.ReverseBytes32(uint32(a)))
			}
		case op == 4: // CLZ
			res = uint64(bits.LeadingZeros64(a) - int(64-w))
		case op == 5: // CLS
			if is64 {
				res = uint64(bits.LeadingZeros64(a^uint64(int64(a)>>1)) - 1)
			} else {
				v := uint32(a)
				res = uint64(bits.LeadingZeros32(v^uint32(int32(v)>>1)) - 1)
			}
		default:
			return stepUnsupported
		}
		x.set(d, res, is64)
		return stepNext
	case insn&0x1f000000 == 0x1b000000 && field(insn, 29, 2) == 0: // data processing (3 source)
		a := x.r(int(field(insn, 10, 5)))
		sub := field(insn, 15, 1) != 0
		var res uint64
		switch op31 := field(insn, 21, 3); {
		case op31 == 0: // MADD, MSUB
			p := x.r(n) * x.r(m)
			if sub {
				res = a - p
			} else {
				res = a + p
			}
		case op31 == 1 && is64: // SMADDL, SMSUBL
			p := uint64(int64(int32(x.r(n))) * int64(int32(x.r(m))))
			if sub {
				res = a - p
			} else {
				res = a + p
			}
		case op31 == 5 && is64: // UMADDL, UMSUBL
			p := uint64(uint32(x.r(n))) * uint64(uint32(x.r(m)))
			if sub {
				res = a - p
			} else {
				res = a + p
			}
		case op31 == 2 && is64 && !sub: // SMULH
			hi, _ := bits.Mul64(x.r(n), x.r(m))
			if int64(x.r(n)) < 0 {
				hi -= x.r(m)
			}
			if int64(x.r(m)) < 0 {
				hi -= x.r(n)
			}
			res = hi
		case op31 == 6 && is64 && !sub: // UMULH
			res, _ = bits.Mul64(x.r(n), x.r(m))
		default:
			return stepUnsupported
		}
		x.set(d, res, is64)
		return stepNext
	}
	return stepUnsupported
}

// addSub computes ADD/ADDS/SUB/SUBS of a and b (insn bit 30: subtract).
func (x *interp) addSub(a, b uint64, insn uint32) (uint64, uint64) {
	if field(insn, 30, 1) != 0 {
		return addWithCarry(a, ^b, 1, sf(insn))
	}
	return addWithCarry(a, b, 0, sf(insn))
}

// FMOV between general and SIMD&FP registers.
func (x *interp) fmovGeneral(insn uint32) stepResult {
	is64 := sf(insn)
	typ, rmode, opcode := field(insn, 22, 2), field(insn, 19, 2), field(insn, 16, 3)
	n, d := rn(insn), rd(insn)
	switch {
	case opcode == 6 && rmode == 0 && (!is64 && typ == 0 || is64 && typ == 1): // FMOV Wd, Sn / Xd, Dn
		v := x.c.V[n][0]
		x.set(d, v, is64)
	case opcode == 7 && rmode == 0 && (!is64 && typ == 0 || is64 && typ == 1): // FMOV Sd, Wn / Dd, Xn
		v := x.r(n)
		if !is64 {
			v = uint64(uint32(v))
		}
		x.c.V[d] = [2]uint64{v, 0}
	case opcode == 6 && rmode == 1 && is64 && typ == 2: // FMOV Xd, Vn.D[1]
		x.set(d, x.c.V[n][1], true)
	case opcode == 7 && rmode == 1 && is64 && typ == 2: // FMOV Vd.D[1], Xn
		x.c.V[d][1] = x.r(n)
	default:
		return stepUnsupported
	}
	return stepNext
}

// Loads and stores.

func (x *interp) ldst(insn uint32) stepResult {
	switch {
	case insn&0x3b000000 == 0x39000000: // unsigned immediate offset
		return x.ldstReg(insn, 1)
	case insn&0x3b200000 == 0x38000000: // unscaled, post-index, unprivileged, pre-index
		return x.ldstReg(insn, 0)
	case insn&0x3b200c00 == 0x38200800: // register offset
		return x.ldstReg(insn, 2)
	case insn&0x3b000000 == 0x18000000: // literal
		return x.ldrLiteral(insn)
	case insn&0x3a000000 == 0x28000000: // pairs
		return x.ldstPair(insn)
	case insn&0x3f000000 == 0x08000000: // exclusives, acquire/release, CAS
		return x.exclusive(insn)
	case insn&0x3f200c00 == 0x38200000: // LSE atomic memory operations
		return x.lseAtomic(insn)
	case insn&0xbfbf0000 == 0x0c000000, insn&0xbfa00000 == 0x0c800000: // LD1/ST1 (multiple)
		return x.ldstMult(insn)
	}
	return stepUnsupported
}

// ldstReg handles single-register loads and stores; form: 0 unscaled or
// indexed, 1 unsigned offset, 2 register offset.
func (x *interp) ldstReg(insn uint32, form int) stepResult {
	size, vec, opc := field(insn, 30, 2), field(insn, 26, 1) != 0, field(insn, 22, 2)
	n, t := rn(insn), rd(insn)
	var bytes uint64
	isLoad, signed, to64 := opc&1 != 0, false, true
	if vec {
		if opc >= 2 {
			if size != 0 {
				return stepUnsupported
			}
			bytes = 16
		} else {
			bytes = 1 << size
		}
	} else {
		bytes = 1 << size
		switch opc {
		case 2:
			if size == 3 {
				return stepNext // PRFM, PRFUM: a hint
			}
			isLoad, signed = true, true
		case 3:
			if size >= 2 {
				return stepUnsupported
			}
			isLoad, signed, to64 = true, true, false
		}
	}
	base := x.rsp(n)
	addr := base
	var wb uint64
	writeback := false
	switch form {
	case 1:
		addr = base + uint64(field(insn, 10, 12))*bytes
	case 2:
		option := field(insn, 13, 3)
		if option&2 == 0 {
			return stepUnsupported
		}
		shift := uint(0)
		if field(insn, 12, 1) != 0 {
			shift = uint(bits.TrailingZeros64(bytes))
		}
		addr = base + extendValue(x.r(rm(insn)), option, shift)
	default:
		imm := uint64(sext(field(insn, 12, 9), 9))
		switch field(insn, 10, 2) {
		case 0, 2:
			addr = base + imm
		case 1:
			wb, writeback = base+imm, true
		case 3:
			addr = base + imm
			wb, writeback = addr, true
		}
	}
	p, ok := x.access(addr, bytes, !isLoad)
	if !ok {
		return stepExit
	}
	switch {
	case vec && isLoad:
		var v [2]uint64
		if bytes == 16 {
			v = [2]uint64{*(*uint64)(p), *(*uint64)(unsafe.Add(p, 8))}
		} else {
			v[0] = load(p, bytes)
		}
		x.c.V[t] = v
	case vec:
		if bytes == 16 {
			*(*uint64)(p), *(*uint64)(unsafe.Add(p, 8)) = x.c.V[t][0], x.c.V[t][1]
		} else {
			store(p, bytes, x.c.V[t][0])
		}
	case isLoad:
		v := load(p, bytes)
		if signed {
			v = signExtend(v, bytes)
		}
		x.set(t, v, to64)
	default:
		store(p, bytes, x.r(t))
	}
	if writeback {
		x.c.X[n] = wb
	}
	return stepNext
}

func signExtend(v, bytes uint64) uint64 {
	switch bytes {
	case 1:
		return uint64(int64(int8(v)))
	case 2:
		return uint64(int64(int16(v)))
	case 4:
		return uint64(int64(int32(v)))
	}
	return v
}

func (x *interp) ldrLiteral(insn uint32) stepResult {
	opc, vec, t := field(insn, 30, 2), field(insn, 26, 1) != 0, rd(insn)
	addr := x.pc + uint64(sext(field(insn, 5, 19), 19)<<2)
	var bytes uint64
	switch {
	case vec && opc < 3:
		bytes = 4 << opc
	case !vec && opc == 3:
		return stepNext // PRFM (literal)
	case !vec && opc == 2:
		bytes = 4
	case !vec:
		bytes = 4 << opc
	default:
		return stepUnsupported
	}
	p, ok := x.access(addr, bytes, false)
	if !ok {
		return stepExit
	}
	switch {
	case vec && bytes == 16:
		x.c.V[t] = [2]uint64{*(*uint64)(p), *(*uint64)(unsafe.Add(p, 8))}
	case vec:
		x.c.V[t] = [2]uint64{load(p, bytes), 0}
	case opc == 2:
		x.set(t, signExtend(load(p, 4), 4), true)
	default:
		x.set(t, load(p, bytes), true)
	}
	return stepNext
}

func (x *interp) ldstPair(insn uint32) stepResult {
	opc, vec, mode, isLoad := field(insn, 30, 2), field(insn, 26, 1) != 0, field(insn, 23, 2), field(insn, 22, 1) != 0
	n, t, t2 := rn(insn), rd(insn), int(field(insn, 10, 5))
	var bytes uint64
	signed := false
	if vec {
		if opc == 3 {
			return stepUnsupported
		}
		bytes = 4 << opc
	} else {
		switch opc {
		case 0:
			bytes = 4
		case 1:
			if !isLoad {
				return stepUnsupported // STGP
			}
			bytes, signed = 4, true
		case 2:
			bytes = 8
		default:
			return stepUnsupported
		}
	}
	imm := uint64(sext(field(insn, 15, 7), 7)) * bytes
	base := x.rsp(n)
	addr := base
	var wb uint64
	writeback := false
	switch mode {
	case 0, 2:
		addr = base + imm
	case 1:
		wb, writeback = base+imm, true
	case 3:
		addr = base + imm
		wb, writeback = addr, true
	}
	p, ok := x.access(addr, 2*bytes, !isLoad)
	if !ok {
		return stepExit
	}
	p2 := unsafe.Add(p, bytes)
	switch {
	case vec && isLoad:
		var v1, v2 [2]uint64
		if bytes == 16 {
			v1 = [2]uint64{*(*uint64)(p), *(*uint64)(unsafe.Add(p, 8))}
			v2 = [2]uint64{*(*uint64)(p2), *(*uint64)(unsafe.Add(p2, 8))}
		} else {
			v1[0], v2[0] = load(p, bytes), load(p2, bytes)
		}
		x.c.V[t], x.c.V[t2] = v1, v2
	case vec:
		a, b := x.c.V[t], x.c.V[t2]
		if bytes == 16 {
			*(*uint64)(p), *(*uint64)(unsafe.Add(p, 8)) = a[0], a[1]
			*(*uint64)(p2), *(*uint64)(unsafe.Add(p2, 8)) = b[0], b[1]
		} else {
			store(p, bytes, a[0])
			store(p2, bytes, b[0])
		}
	case isLoad:
		v1, v2 := load(p, bytes), load(p2, bytes)
		if signed {
			v1, v2 = signExtend(v1, 4), signExtend(v2, 4)
		}
		x.set(t, v1, true)
		x.set(t2, v2, true)
	default:
		a, b := x.r(t), x.r(t2)
		store(p, bytes, a)
		store(p2, bytes, b)
	}
	if writeback {
		x.c.X[n] = wb
	}
	return stepNext
}

// exclusive handles LDXR/STXR/LDAXR/STLXR and LDAR/STLR of 32 and 64 bits,
// on the translated code's monitor: a load-exclusive records the address
// and the value it saw, and a store-exclusive succeeds when a
// compare-and-swap against that value does.
func (x *interp) exclusive(insn uint32) stepResult {
	size := field(insn, 30, 2)
	o2, l, o1, o0 := field(insn, 23, 1), field(insn, 22, 1), field(insn, 21, 1), field(insn, 15, 1)
	if o1 != 0 && o2 == 1 && field(insn, 10, 5) == 31 {
		return x.cas(insn)
	}
	if o1 != 0 || size < 2 || field(insn, 10, 5) != 31 {
		return stepUnsupported // pairs, bytes and halfwords: compiled
	}
	bytes := uint64(1) << size
	n, t, s := rn(insn), rd(insn), rm(insn)
	addr := x.rsp(n)
	if addr&(bytes-1) != 0 {
		return stepUnsupported // alignment faults are the compiled code's
	}
	p, ok := x.access(addr, bytes, l == 0)
	if !ok {
		return stepExit
	}
	switch {
	case o2 == 1 && l == 1: // LDAR
		x.set(t, atomicLoad(p, bytes), true)
	case o2 == 1 && l == 0: // STLR
		atomicStore(p, bytes, x.r(t))
	case o2 == 0 && l == 1: // LDXR, LDAXR
		v := atomicLoad(p, bytes)
		x.c.ExclAddr, x.c.ExclValue = addr, v
		x.set(t, v, true)
	default: // STXR, STLXR (o0: release; the compare-and-swap orders)
		_ = o0
		status := uint64(1)
		if x.c.ExclAddr == addr && atomicCAS(p, bytes, x.c.ExclValue, x.r(t)) {
			status = 0
		}
		x.c.ExclAddr = ^uint64(0)
		if s != 31 {
			x.c.X[s] = status
		}
	}
	return stepNext
}

func atomicLoad(p unsafe.Pointer, bytes uint64) uint64 {
	if bytes == 4 {
		return uint64(atomic.LoadUint32((*uint32)(p)))
	}
	return atomic.LoadUint64((*uint64)(p))
}

func atomicStore(p unsafe.Pointer, bytes, v uint64) {
	if bytes == 4 {
		atomic.StoreUint32((*uint32)(p), uint32(v))
		return
	}
	atomic.StoreUint64((*uint64)(p), v)
}

func atomicCAS(p unsafe.Pointer, bytes, old, new uint64) bool {
	if bytes == 4 {
		return atomic.CompareAndSwapUint32((*uint32)(p), uint32(old), uint32(new))
	}
	return atomic.CompareAndSwapUint64((*uint64)(p), old, new)
}

// declineLog (NYANVM_INTERPLOG=FILE) collects the instructions the
// interpreter declined, one line per guest PC, in the format of elfconv's
// undecoded-instruction log ("[ecv-undecoded] vma= enc= fn="), which
// raptormark's decode-oracle (decode-report -log) groups by QEMU decode
// pattern and ranks: the interpreter's coverage worklist.
var declineLog = os.Getenv("NYANVM_INTERPLOG")

var declined struct {
	sync.Mutex
	sites map[uint64]uint32
}

func noteDeclined(pc uint64, insn uint32) {
	declined.Lock()
	if declined.sites == nil {
		declined.sites = map[uint64]uint32{}
	}
	declined.sites[pc] = insn
	declined.Unlock()
}

// WriteDeclineLog writes the declined instructions to NYANVM_INTERPLOG, if
// set.
func WriteDeclineLog() error {
	if declineLog == "" {
		return nil
	}
	declined.Lock()
	defer declined.Unlock()
	pcs := make([]uint64, 0, len(declined.sites))
	for pc := range declined.sites {
		pcs = append(pcs, pc)
	}
	sort.Slice(pcs, func(i, j int) bool { return pcs[i] < pcs[j] })
	f, err := os.Create(declineLog)
	if err != nil {
		return err
	}
	for _, pc := range pcs {
		fmt.Fprintf(f, "[ecv-undecoded] vma=%#x enc=%#08x fn=%#x\n", pc, declined.sites[pc], pc)
	}
	return f.Close()
}

// Insert enters b, entered at pc, in the first-level cache.
func (l *L1) Insert(c *Cache, b *Block) {
	if l.cache == c && l.gen == c.gen.Load() {
		l.entries[(b.Start>>2)&(l1Size-1)] = l1Entry{b.Start, b, l.epoch}
	}
}
