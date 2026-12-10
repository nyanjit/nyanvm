package bt

import (
	"github.com/nyanjit/nyanjit/ir"
)

// ---- SIMD&FP register access. Registers live in CPU.V; nothing is cached
// across instructions. ----

func (k *blk) vlo(n int) Value { return k.cpuAddr(offV + 16*uint64(n)) }
func (k *blk) vhi(n int) Value { return k.cpuAddr(offV + 16*uint64(n) + 8) }

// fget reads the low bits (32 or 64) of V[n] as a scalar of that width.
func (k *blk) fget(n int, bits uint8) Value {
	lo := k.vlane(n, 0)
	if bits == 64 {
		return lo
	}
	return k.b.CastUnsigned(lo, 32)
}

// fset writes a scalar of 32 or 64 bits to V[n], zeroing the rest.
func (k *blk) fset(n int, v Value) {
	k.setVreg(n, k.b.InsertLane(k.vzero(64), 0, k.wide(v)))
}

// ftype returns the scalar FP width for the type field, or 0 if unsupported
// (half precision).
func ftype(insn uint32) uint8 {
	switch field(insn, 22, 2) {
	case 0:
		return 32
	case 1:
		return 64
	}
	return 0
}

// fp translates the scalar floating-point instructions.
func (k *blk) fp(insn uint32) bool {
	switch {
	case insn&0x7f20fc00 == 0x1e200000:
		return k.fpInt(insn)
	case insn&0x7f207c00 == 0x1e204000:
		return k.fp1(insn)
	case insn&0x7f20fc07 == 0x1e202000:
		return k.fcmp(insn)
	case insn&0x7f201fe0 == 0x1e201000:
		return k.fmovImm(insn)
	case insn&0x7f200c00 == 0x1e200400:
		return k.fccmp(insn)
	case insn&0x7f200c00 == 0x1e200800:
		return k.fp2(insn)
	case insn&0x7f200c00 == 0x1e200c00:
		return k.fcsel(insn)
	case insn&0x7f000000 == 0x1f000000:
		return k.fp3(insn)
	}
	return false
}

// fpInt handles conversions and moves between FP and general registers.
func (k *blk) fpInt(insn uint32) bool {
	b := k.b
	is64 := sf(insn)
	ib := uint8(32)
	if is64 {
		ib = 64
	}
	typ := field(insn, 22, 2)
	rmode, opcode := field(insn, 19, 2), field(insn, 16, 3)
	n, d := rn(insn), rd(insn)
	// FMOV forms.
	if opcode == 6 || opcode == 7 {
		toFP := opcode == 7
		switch {
		case rmode == 0 && typ == 0 && !is64: // W <-> S
			if toFP {
				k.fset(d, b.CastUnsigned(k.x(n), 32))
			} else {
				k.setX(d, k.wide(k.fget(n, 32)), true)
			}
		case rmode == 0 && typ == 1 && is64: // X <-> D
			if toFP {
				k.fset(d, k.x(n))
			} else {
				k.setX(d, k.fget(n, 64), true)
			}
		case rmode == 1 && typ == 2 && is64: // X <-> V.D[1]
			if toFP {
				k.setVreg(d, b.InsertLane(k.vreg(d), 1, k.x(n)))
			} else {
				k.setX(d, k.vlane(n, 1), true)
			}
		default:
			return false
		}
		return true
	}
	fb := ftype(insn)
	if fb == 0 {
		return false
	}
	switch {
	case rmode == 0 && (opcode == 2 || opcode == 3): // SCVTF, UCVTF
		src := k.x(n)
		var r Value
		if opcode == 2 {
			if !is64 {
				src = b.CastUnsigned(src, 32)
			}
			r = b.FFromSigned(src, fb)
		} else {
			if !is64 {
				src = b.CastUnsigned(src, 32)
			}
			r = b.FFromUnsigned(src, fb)
		}
		k.fset(d, r)
		return true
	case opcode <= 1 || opcode == 4 || opcode == 5: // FCVT{N,P,M,Z,A}{S,U}
		if opcode >= 4 || rmode != 3 {
			// Rounding other than toward zero has no IR operation:
			// Emulate runs it.
			return false
		}
		x := k.fget(n, fb)
		switch {
		case opcode >= 4:
			if rmode != 0 {
				return false
			}
			x = b.FRound(x) // ties away from zero
		case rmode == 0:
			x = b.FRoundToEven(x)
		case rmode == 1:
			x = b.FCeil(x)
		case rmode == 2:
			x = b.FFloor(x)
		}
		var r Value
		if opcode&1 == 0 {
			r = b.FToSigned(x, ib)
		} else {
			r = b.FToUnsigned(x, ib)
		}
		k.setX(d, k.wide(r), true)
		return true
	}
	return false
}

func (k *blk) fp1(insn uint32) bool {
	b := k.b
	fb := ftype(insn)
	if fb == 0 {
		return false
	}
	n, d := rn(insn), rd(insn)
	switch field(insn, 15, 6) {
	case 8, 9, 10, 11, 12, 14, 15: // FRINT*: Emulate runs them
		return false
	}
	x := k.fget(n, fb)
	var r Value
	switch op := field(insn, 15, 6); op {
	case 0:
		r = x
	case 1:
		r = b.FAbs(x)
	case 2:
		r = b.FNeg(x)
	case 3:
		r = b.FSqrt(x)
	case 4, 5: // FCVT to single, double
		to := uint8(32)
		if op == 5 {
			to = 64
		}
		if to == fb {
			return false
		}
		r = b.FConvert(x, to)
	case 8, 14, 15: // FRINTN, FRINTX, FRINTI (default rounding mode)
		r = b.FRoundToEven(x)
	case 9:
		r = b.FCeil(x)
	case 10:
		r = b.FFloor(x)
	case 11:
		r = b.FTrunc(x)
	case 12:
		r = b.FRound(x)
	default:
		return false
	}
	k.fset(d, r)
	return true
}

// fcmpFlags computes NZCV for an FP comparison.
func (k *blk) fcmpFlags(x, y Value) Value {
	b := k.b
	un := b.FCompare(x, ir.FloatUnordered, y)
	eq := b.FCompare(x, ir.FloatEqual, y)
	lt := b.FCompare(x, ir.FloatLess, y)
	// unordered 0011, equal 0110, less 1000, greater 0010
	w := func(v Value) Value { return k.wide(v) }
	r := b.Select(w(un), k.lit(0x30000000),
		b.Select(w(eq), k.lit(0x60000000),
			b.Select(w(lt), k.lit(0x80000000), k.lit(0x20000000))))
	return r
}

func (k *blk) fcmp(insn uint32) bool {
	fb := ftype(insn)
	if fb == 0 {
		return false
	}
	x := k.fget(rn(insn), fb)
	var y Value
	if field(insn, 3, 1) != 0 {
		if fb == 64 {
			y = k.b.Float64(0)
		} else {
			y = k.b.Float32(0)
		}
	} else {
		y = k.fget(rm(insn), fb)
	}
	k.setFlagsPacked(k.fcmpFlags(x, y))
	return true
}

// vfpExpandImm expands an 8-bit FP immediate.
func vfpExpandImm(imm8 uint32, bits uint8) uint64 {
	sign := uint64(imm8 >> 7)
	b6 := uint64(imm8>>6) & 1
	frac := uint64(imm8 & 0xf)
	expLow := uint64(imm8>>4) & 3
	if bits == 32 {
		exp := (b6^1)<<7 | (b6*0x1f)<<2 | expLow // NOT(b6):Replicate(b6,5):imm8<5:4>
		return sign<<31 | exp<<23 | frac<<19
	}
	exp := (b6^1)<<10 | (b6*0xff)<<2 | expLow // NOT(b6):Replicate(b6,8):imm8<5:4>
	return sign<<63 | exp<<52 | frac<<48
}

func (k *blk) fmovImm(insn uint32) bool {
	fb := ftype(insn)
	if fb == 0 || field(insn, 5, 5) != 0 {
		return false
	}
	k.fset(rd(insn), k.lit(vfpExpandImm(field(insn, 13, 8), fb)))
	return true
}

func (k *blk) fccmp(insn uint32) bool {
	b := k.b
	fb := ftype(insn)
	if fb == 0 {
		return false
	}
	cv := k.condValue(field(insn, 12, 4))
	cmp := k.fcmpFlags(k.fget(rn(insn), fb), k.fget(rm(insn), fb))
	k.setFlagsPacked(b.Select(cv, cmp, k.lit(uint64(field(insn, 0, 4))<<28)))
	return true
}

func (k *blk) fp2(insn uint32) bool {
	b := k.b
	fb := ftype(insn)
	if fb == 0 {
		return false
	}
	x, y := k.fget(rn(insn), fb), k.fget(rm(insn), fb)
	var r Value
	switch field(insn, 12, 4) {
	case 0:
		r = b.FMul(x, y)
	case 1:
		r = b.FDiv(x, y)
	case 2:
		r = b.FAdd(x, y)
	case 3:
		r = b.FSub(x, y)
	case 4:
		r = b.FMax(x, y)
	case 5:
		r = b.FMin(x, y)
	case 6, 7: // FMAXNM, FMINNM: a quiet NaN loses to a number
		var m Value
		if field(insn, 12, 4) == 6 {
			m = b.FMax(x, y)
		} else {
			m = b.FMin(x, y)
		}
		xn := k.wide(b.FCompare(x, ir.FloatUnordered, x))
		yn := k.wide(b.FCompare(y, ir.FloatUnordered, y))
		r = b.Select(xn, b.Select(yn, m, y), b.Select(yn, x, m))
	case 8:
		r = b.FNeg(b.FMul(x, y))
	default:
		return false
	}
	k.fset(rd(insn), r)
	return true
}

func (k *blk) fcsel(insn uint32) bool {
	fb := ftype(insn)
	if fb == 0 {
		return false
	}
	cv := k.condValue(field(insn, 12, 4))
	x, y := k.fget(rn(insn), fb), k.fget(rm(insn), fb)
	k.fset(rd(insn), k.b.Select(cv, x, y))
	return true
}

func (k *blk) fp3(insn uint32) bool {
	b := k.b
	fb := ftype(insn)
	if fb == 0 {
		return false
	}
	n, m, a := k.fget(rn(insn), fb), k.fget(rm(insn), fb), k.fget(int(field(insn, 10, 5)), fb)
	var r Value
	switch field(insn, 21, 1)<<1 | field(insn, 15, 1) {
	case 0: // FMADD: a + n*m
		r = b.FMA(n, m, a)
	case 1: // FMSUB: a - n*m
		r = b.FMA(b.FNeg(n), m, a)
	case 2: // FNMADD: -a - n*m
		r = b.FMA(b.FNeg(n), m, b.FNeg(a))
	case 3: // FNMSUB: n*m - a
		r = b.FMA(n, m, b.FNeg(a))
	}
	k.fset(rd(insn), r)
	return true
}
