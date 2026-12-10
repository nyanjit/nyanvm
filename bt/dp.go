package bt

import (
	"math/bits"

	"github.com/nyanjit/nyanjit/ir"
)

func field(insn uint32, lo, n uint) uint32 { return (insn >> lo) & (1<<n - 1) }
func rd(insn uint32) int                   { return int(insn & 31) }
func rn(insn uint32) int                   { return int((insn >> 5) & 31) }
func rm(insn uint32) int                   { return int((insn >> 16) & 31) }
func sf(insn uint32) bool                  { return insn>>31 != 0 }

func widthMask(is64 bool) uint64 {
	if is64 {
		return ^uint64(0)
	}
	return 0xffffffff
}

func ones(n uint) uint64 {
	if n >= 64 {
		return ^uint64(0)
	}
	return 1<<n - 1
}

// decodeBitMasks implements the A64 DecodeBitMasks pseudocode; ok is false
// for reserved encodings.
func decodeBitMasks(n, imms, immr uint32, logical bool, datasize uint) (wmask uint64, ok bool) {
	combined := n<<6 | (^imms & 0x3f)
	if combined == 0 {
		return 0, false
	}
	length := uint(bits.Len32(combined)) - 1
	if length < 1 {
		return 0, false
	}
	levels := uint32(1)<<length - 1
	if logical && imms&levels == levels {
		return 0, false
	}
	s := uint(imms & levels)
	r := uint(immr & levels)
	esize := uint(1) << length
	if esize > datasize {
		return 0, false
	}
	welem := ones(s + 1)
	// rotate right within esize
	if r != 0 {
		welem = (welem>>r | welem<<(esize-r)) & ones(esize)
	}
	for e := esize; e < datasize; e *= 2 {
		welem |= welem << e
	}
	return welem & ones(datasize), true
}

// ---- data processing, immediate ----

func (k *blk) dpImm(insn uint32) bool {
	b := k.b
	is64 := sf(insn)
	switch field(insn, 23, 3) {
	case 0, 1: // ADR, ADRP
		imm := int64(field(insn, 5, 19)<<2|field(insn, 29, 2)) << 43 >> 43
		var v uint64
		if insn>>31 != 0 {
			v = (k.pc &^ 0xfff) + uint64(imm<<12)
		} else {
			v = k.pc + uint64(imm)
		}
		k.setX(rd(insn), k.lit(v), true)
		return true
	case 2: // add/sub immediate
		imm := uint64(field(insn, 10, 12))
		if field(insn, 22, 1) != 0 {
			imm <<= 12
		}
		sub := field(insn, 30, 1) != 0
		setf := field(insn, 29, 1) != 0
		a := k.rdsp(rn(insn), is64)
		k.addSub(a, k.lit(imm), sub, setf, is64, rd(insn), !setf)
		if setf && imm < 4096 {
			k.fl.bImm, k.fl.bIsImm = imm, true
		}
		return true
	case 4: // logical immediate
		datasize := uint(32)
		if is64 {
			datasize = 64
		} else if field(insn, 22, 1) != 0 {
			return false
		}
		mask, ok := decodeBitMasks(field(insn, 22, 1), field(insn, 10, 6), field(insn, 16, 6), true, datasize)
		if !ok {
			return false
		}
		a := k.rd(rn(insn), is64)
		var res Value
		opc := field(insn, 29, 2)
		switch opc {
		case 0, 3:
			res = b.And(a, k.lit(mask))
		case 1:
			res = b.Or(a, k.lit(mask))
		case 2:
			res = b.Xor(a, k.lit(mask))
		}
		if opc == 3 {
			k.setFlagsLogic(res, is64)
			k.setX(rd(insn), res, is64)
		} else {
			k.setXSP(rd(insn), res, is64)
		}
		return true
	case 5: // move wide
		hw := uint(field(insn, 21, 2))
		if !is64 && hw > 1 {
			return false
		}
		imm := uint64(field(insn, 5, 16)) << (16 * hw)
		switch field(insn, 29, 2) {
		case 0: // MOVN
			v := ^imm
			if !is64 {
				v &= 0xffffffff
			}
			k.setX(rd(insn), k.lit(v), true)
		case 2: // MOVZ
			k.setX(rd(insn), k.lit(imm), true)
		case 3: // MOVK
			old := k.rd(rd(insn), is64)
			v := b.Or(b.And(old, k.lit(^(uint64(0xffff)<<(16*hw)))), k.lit(imm))
			k.setX(rd(insn), v, is64)
		default:
			return false
		}
		return true
	case 6: // bitfield
		return k.bitfield(insn)
	case 7: // EXTR
		if field(insn, 29, 2) != 0 || field(insn, 21, 1) != 0 || field(insn, 22, 1) != field(insn, 31, 1) {
			return false
		}
		lsb := uint8(field(insn, 10, 6))
		if !is64 && lsb >= 32 {
			return false
		}
		hi, lo := k.rd(rn(insn), is64), k.rd(rm(insn), is64)
		size := uint8(32)
		if is64 {
			size = 64
		}
		var res Value
		if lsb == 0 {
			res = lo
		} else {
			res = b.Or(b.ShiftRight(lo, lsb), b.ShiftLeft(hi, size-lsb))
		}
		k.setX(rd(insn), res, is64)
		return true
	}
	return false
}

// op32 computes a 32-bit operation as 32-bit IR and returns the result
// zero-extended, so the backend can use W-register instructions.
func (k *blk) op32(a, bv Value, op func(x, y Value) Value) Value {
	b := k.b
	n := func(v Value) Value {
		if c, ok := k.constOf(v); ok {
			return b.ConstBits(32, c&0xffffffff)
		}
		return b.CastUnsigned(v, 32)
	}
	return k.markClean(b.CastUnsigned(op(n(a), n(bv)), 64))
}

// addSub emits Rd = a +/- bv with optional flags. dstSP selects SP for 31.
func (k *blk) addSub(a, bv Value, sub, setf, is64 bool, d int, dstSP bool) {
	b := k.b
	var res Value
	if is64 {
		if sub {
			res = b.Sub(a, bv)
		} else {
			res = b.Add(a, bv)
		}
	} else {
		res = k.op32(a, bv, func(x, y Value) Value {
			if sub {
				return b.Sub(x, y)
			}
			return b.Add(x, y)
		})
	}
	if setf {
		if sub {
			k.setFlagsSub(a, bv, res, is64)
		} else {
			k.setFlagsAdd(a, bv, res, is64)
		}
	}
	if dstSP {
		k.setXSP(d, res, is64)
	} else {
		k.setX(d, res, is64)
	}
}

func (k *blk) bitfield(insn uint32) bool {
	b := k.b
	is64 := sf(insn)
	if field(insn, 22, 1) != field(insn, 31, 1) {
		return false
	}
	size := uint8(32)
	if is64 {
		size = 64
	}
	immr, imms := uint8(field(insn, 16, 6)), uint8(field(insn, 10, 6))
	if immr >= size || imms >= size {
		return false
	}
	src := k.rd(rn(insn), is64)
	var res Value
	switch field(insn, 29, 2) {
	case 0: // SBFM
		if imms >= immr {
			w := imms - immr + 1
			res = b.ShiftRightArithmetic(b.ShiftLeft(src, 63-imms), 64-w)
		} else {
			w := imms + 1
			res = b.ShiftLeft(b.ShiftRightArithmetic(b.ShiftLeft(src, 64-w), 64-w), size-immr)
		}
	case 1: // BFM
		dst := k.rd(rd(insn), is64)
		if imms >= immr {
			w := uint(imms - immr + 1)
			f := b.And(b.ShiftRight(src, immr), k.lit(ones(w)))
			res = b.Or(b.And(dst, k.lit(^ones(w))), f)
		} else {
			w := uint(imms + 1)
			pos := size - immr
			m := ones(w) << pos
			res = b.Or(b.And(dst, k.lit(^m)), b.ShiftLeft(b.And(src, k.lit(ones(w))), pos))
		}
	case 2: // UBFM
		if imms >= immr {
			w := uint(imms - immr + 1)
			res = b.ShiftRight(src, immr)
			if uint(size)-uint(immr) > w {
				res = b.And(res, k.lit(ones(w)))
			}
		} else {
			w := uint(imms + 1)
			res = b.ShiftLeft(b.And(src, k.lit(ones(w))), size-immr)
		}
	default:
		return false
	}
	k.setX(rd(insn), res, is64)
	return true
}

// ---- data processing, register ----

// shifted applies an LSL/LSR/ASR/ROR shift to a register operand.
func (k *blk) shifted(v Value, typ uint32, amount uint8, is64 bool) Value {
	b := k.b
	if amount == 0 {
		return v
	}
	switch typ {
	case 0:
		v = b.ShiftLeft(v, amount)
	case 1:
		v = b.ShiftRight(v, amount)
	case 2:
		if is64 {
			v = b.ShiftRightArithmetic(v, amount)
		} else {
			v = b.ShiftRightArithmetic(b.SignExtend(v, 32), amount)
		}
	case 3:
		if is64 {
			v = b.RotateRight(v, amount)
		} else {
			v = b.Or(b.ShiftRight(v, amount), b.ShiftLeft(v, 32-amount))
		}
	}
	if !is64 {
		v = k.trunc32(v)
	}
	return v
}

// extended applies an extend-and-shift to a register operand.
func (k *blk) extended(v Value, option uint32, shift uint8) Value {
	b := k.b
	switch option {
	case 0:
		v = b.And(v, k.lit(0xff))
	case 1:
		v = b.And(v, k.lit(0xffff))
	case 2:
		v = b.And(v, k.lit(0xffffffff))
	case 4:
		v = b.SignExtend(v, 8)
	case 5:
		v = b.SignExtend(v, 16)
	case 6:
		v = b.SignExtend(v, 32)
	}
	if shift != 0 {
		v = b.ShiftLeft(v, shift)
	}
	return v
}

func (k *blk) dpReg(insn uint32) bool {
	b := k.b
	is64 := sf(insn)
	switch {
	case insn&0x1f000000 == 0x0a000000: // logical (shifted register)
		amount := uint8(field(insn, 10, 6))
		if !is64 && amount >= 32 {
			return false
		}
		if opc := field(insn, 29, 2); !is64 && amount == 0 && field(insn, 21, 1) == 0 {
			// Plain 32-bit AND/ORR/EOR/ANDS of registers: 32-bit IR.
			ops := []func(x, y Value) Value{b.And, b.Or, b.Xor, b.And}
			res := k.op32(k.x(rn(insn)), k.x(rm(insn)), ops[opc])
			if opc == 3 {
				k.setFlagsLogic(res, false)
			}
			k.setX(rd(insn), res, false)
			return true
		}
		a := k.rd(rn(insn), is64)
		m := k.shifted(k.rd(rm(insn), is64), field(insn, 22, 2), amount, is64)
		if field(insn, 21, 1) != 0 {
			m = b.Xor(m, k.lit(widthMask(is64)))
		}
		var res Value
		opc := field(insn, 29, 2)
		switch opc {
		case 0, 3:
			res = b.And(a, m)
		case 1:
			res = b.Or(a, m)
		case 2:
			res = b.Xor(a, m)
		}
		if !is64 && opc != 0 && opc != 3 {
			// OR/XOR of two clean operands is clean (AND already is, by And).
			if k.clean[a] && k.clean[m] {
				k.markClean(res)
			}
		} else if !is64 && (k.clean[a] || k.clean[m]) {
			k.markClean(res)
		}
		if opc == 3 {
			k.setFlagsLogic(res, is64)
		}
		k.setX(rd(insn), res, is64)
		return true
	case insn&0x1f200000 == 0x0b000000: // add/sub (shifted register)
		amount := uint8(field(insn, 10, 6))
		typ := field(insn, 22, 2)
		if typ == 3 || (!is64 && amount >= 32) {
			return false
		}
		a := k.rd(rn(insn), is64)
		m := k.shifted(k.rd(rm(insn), is64), typ, amount, is64)
		k.addSub(a, m, field(insn, 30, 1) != 0, field(insn, 29, 1) != 0, is64, rd(insn), false)
		return true
	case insn&0x1f200000 == 0x0b200000: // add/sub (extended register)
		shift := uint8(field(insn, 10, 3))
		if shift > 4 || field(insn, 22, 2) != 0 {
			return false
		}
		a := k.rdsp(rn(insn), is64)
		m := k.extended(k.x(rm(insn)), field(insn, 13, 3), shift)
		if !is64 {
			m = k.trunc32(m)
		}
		setf := field(insn, 29, 1) != 0
		k.addSub(a, m, field(insn, 30, 1) != 0, setf, is64, rd(insn), !setf)
		return true
	case insn&0x1fe0fc00 == 0x1a000000: // ADC/SBC
		return k.adcSbc(insn)
	case insn&0x1fe00410 == 0x1a400000: // CCMP/CCMN register or immediate (bit 11 picks)
		return k.condCompare(insn)
	case insn&0x3fe00800 == 0x1a800000: // conditional select
		cond := field(insn, 12, 4)
		n := k.rd(rn(insn), is64)
		m := k.rd(rm(insn), is64)
		switch field(insn, 30, 1)<<1 | field(insn, 10, 1) {
		case 1: // CSINC
			m = b.Add(m, k.lit(1))
		case 2: // CSINV
			m = b.Xor(m, k.lit(^uint64(0)))
		case 3: // CSNEG
			m = b.Sub(k.lit(0), m)
		}
		k.setX(rd(insn), b.Select(k.condValue(cond), n, m), is64)
		return true
	case insn&0x7fe00000 == 0x1ac00000: // data processing (2 source)
		return k.dp2(insn)
	case insn&0x7fff0000 == 0x5ac00000: // data processing (1 source)
		return k.dp1(insn)
	case insn&0x1f000000 == 0x1b000000: // data processing (3 source)
		return k.dp3(insn)
	}
	return false
}

func (k *blk) adcSbc(insn uint32) bool {
	b := k.b
	is64 := sf(insn)
	sub := field(insn, 30, 1) != 0
	setf := field(insn, 29, 1) != 0
	a := k.rd(rn(insn), is64)
	m := k.rd(rm(insn), is64)
	if sub {
		m = b.Xor(m, k.lit(widthMask(is64)))
	}
	c := k.carryIn()
	var res, cout, v Value
	if is64 {
		t := b.Add(a, m)
		res = b.Add(t, c)
		cout = b.Or(b.CompareValue(t, ir.BranchBelow, a), b.CompareValue(res, ir.BranchBelow, t))
		v = b.ShiftRight(b.And(b.Xor(a, res), b.Xor(m, res)), 63)
	} else {
		sum := b.Add(b.Add(a, m), c)
		res = k.trunc32(sum)
		cout = k.bit(sum, 32)
		v = k.bit(b.And(b.Xor(a, res), b.Xor(m, res)), 31)
	}
	if setf {
		top := uint8(31)
		if is64 {
			top = 63
		}
		k.setFlagsPacked(k.nzcv(k.bit(res, top), k.isZero01(res), cout, v))
	}
	k.setX(rd(insn), res, is64)
	return true
}

func (k *blk) condCompare(insn uint32) bool {
	b := k.b
	is64 := sf(insn)
	if field(insn, 29, 1) == 0 || field(insn, 4, 1) != 0 || field(insn, 10, 1) != 0 {
		return false
	}
	cond := field(insn, 12, 4)
	a := k.rd(rn(insn), is64)
	var m Value
	if field(insn, 11, 1) != 0 {
		m = k.lit(uint64(field(insn, 16, 5)))
	} else {
		m = k.rd(rm(insn), is64)
	}
	sub := field(insn, 30, 1) != 0
	var res Value
	if sub {
		res = b.Sub(a, m)
	} else {
		res = b.Add(a, m)
	}
	if !is64 {
		res = k.trunc32(res)
	}
	prev := new(flags)
	*prev = k.fl
	f := flags{kind: flagsCond, is64: is64, a: a, b: m, res: res, prev: prev, cond: cond,
		cmpKind: flagsAdd, imm: uint64(field(insn, 0, 4)) << 28}
	if sub {
		f.cmpKind = flagsSub
	}
	if field(insn, 11, 1) != 0 {
		f.bImm, f.bIsImm = uint64(field(insn, 16, 5)), true
	}
	k.setFlags(f)
	return true
}

func (k *blk) dp2(insn uint32) bool {
	b := k.b
	is64 := sf(insn)
	if field(insn, 29, 1) != 0 {
		return false
	}
	n := k.rd(rn(insn), is64)
	m := k.rd(rm(insn), is64)
	size := uint64(32)
	if is64 {
		size = 64
	}
	var res Value
	switch field(insn, 10, 6) {
	case 2: // UDIV
		if is64 {
			res = b.Div(n, m)
		} else {
			res = b.CastUnsigned(b.Div(b.CastUnsigned(n, 32), b.CastUnsigned(m, 32)), 64)
		}
	case 3: // SDIV
		if is64 {
			res = b.DivSigned(n, m)
		} else {
			res = b.CastUnsigned(b.DivSigned(b.CastUnsigned(n, 32), b.CastUnsigned(m, 32)), 64)
		}
	case 8: // LSLV
		res = b.ShiftLeftBy(n, b.And(m, k.lit(size-1)))
	case 9: // LSRV
		res = b.ShiftRightBy(n, b.And(m, k.lit(size-1)))
	case 10: // ASRV
		if is64 {
			res = b.ShiftRightArithmeticBy(n, b.And(m, k.lit(63)))
		} else {
			res = b.ShiftRightArithmeticBy(b.SignExtend(n, 32), b.And(m, k.lit(31)))
		}
	case 11: // RORV
		if is64 {
			res = b.RotateRightBy(n, m)
		} else {
			res = b.CastUnsigned(b.RotateRightBy(b.CastUnsigned(n, 32), b.CastUnsigned(m, 32)), 64)
		}
	default:
		return false
	}
	k.setX(rd(insn), res, is64)
	return true
}

func (k *blk) dp1(insn uint32) bool {
	b := k.b
	is64 := sf(insn)
	n := k.rd(rn(insn), is64)
	var res Value
	op := field(insn, 10, 6)
	switch {
	case op == 0: // RBIT
		res = k.rbit(n, is64)
	case op == 1: // REV16
		m := uint64(0x00ff00ff00ff00ff)
		res = b.Or(b.ShiftLeft(b.And(n, k.lit(m)), 8), b.And(b.ShiftRight(n, 8), k.lit(m)))
	case op == 2 && is64: // REV32
		r := b.ReverseBytes(n)
		res = b.RotateRight(r, 32)
	case (op == 2 && !is64) || (op == 3 && is64): // REV
		if is64 {
			res = b.ReverseBytes(n)
		} else {
			res = b.CastUnsigned(b.ReverseBytes(b.CastUnsigned(n, 32)), 64)
		}
	case op == 4: // CLZ
		if is64 {
			res = b.LeadingZeros(n)
		} else {
			res = b.CastUnsigned(b.LeadingZeros(b.CastUnsigned(n, 32)), 64)
		}
	case op == 5: // CLS: leading sign bits excluding the sign bit
		if is64 {
			res = b.Sub(b.LeadingZeros(b.Xor(n, b.ShiftRightArithmetic(n, 63))), k.lit(1))
		} else {
			s := b.SignExtend(n, 32)
			x := b.CastUnsigned(b.Xor(s, b.ShiftRightArithmetic(s, 63)), 32)
			res = b.Sub(b.CastUnsigned(b.LeadingZeros(x), 64), k.lit(1))
		}
	default:
		return false
	}
	k.setX(rd(insn), res, is64)
	return true
}

func (k *blk) rbit(n Value, is64 bool) Value {
	b := k.b
	type step struct {
		sh uint8
		m  uint64
	}
	v := n
	for _, s := range []step{{1, 0x5555555555555555}, {2, 0x3333333333333333}, {4, 0x0f0f0f0f0f0f0f0f}} {
		v = b.Or(b.And(b.ShiftRight(v, s.sh), k.lit(s.m)), b.ShiftLeft(b.And(v, k.lit(s.m)), s.sh))
	}
	v = b.ReverseBytes(v)
	if !is64 {
		v = b.ShiftRight(v, 32)
	}
	return v
}

func (k *blk) dp3(insn uint32) bool {
	b := k.b
	is64 := sf(insn)
	if field(insn, 29, 2) != 0 {
		return false
	}
	op31 := field(insn, 21, 3)
	o0 := field(insn, 15, 1)
	ra := int(field(insn, 10, 5))
	var res Value
	switch {
	case op31 == 0 && !is64 && ra == 31 && o0 == 0: // MUL (32-bit)
		res = k.op32(k.x(rn(insn)), k.x(rm(insn)), b.Mul)
	case op31 == 0: // MADD/MSUB (MUL, MNEG with Ra = XZR)
		n, m := k.rd(rn(insn), is64), k.rd(rm(insn), is64)
		p := b.Mul(n, m)
		switch {
		case ra == 31 && o0 == 0:
			res = p
		case ra == 31:
			res = b.Sub(k.lit(0), p)
		case o0 == 0:
			res = b.Add(k.rd(ra, is64), p)
		default:
			res = b.Sub(k.rd(ra, is64), p)
		}
	case is64 && (op31 == 1 || op31 == 5): // SMADDL/SMSUBL, UMADDL/UMSUBL
		n, m := k.x(rn(insn)), k.x(rm(insn))
		if op31 == 1 {
			n, m = b.SignExtend(n, 32), b.SignExtend(m, 32)
		} else {
			n, m = k.trunc32(n), k.trunc32(m)
		}
		p := b.Mul(n, m)
		a := k.x(ra)
		if o0 == 0 {
			res = b.Add(a, p)
		} else {
			res = b.Sub(a, p)
		}
	case is64 && op31 == 2 && o0 == 0: // SMULH
		res = b.MulHighSigned(k.x(rn(insn)), k.x(rm(insn)))
	case is64 && op31 == 6 && o0 == 0: // UMULH
		res = b.MulHigh(k.x(rn(insn)), k.x(rm(insn)))
	default:
		return false
	}
	k.setX(rd(insn), res, is64)
	return true
}
