package bt

import (
	"github.com/nyanjit/nyanjit/ir"
)

// Advanced SIMD. Vector registers are loaded from and stored to CPU.V for
// every instruction; Q=0 forms compute on the whole register and clear the
// upper half when they store.

func vtype(esize uint8) ir.Type { return ir.Vec(uint16(128/uint(esize)), esize) }

// vget reads V[n] as a vector of esize-bit lanes.
func (k *blk) vget(n int, esize uint8) Value {
	v := k.vreg(n)
	if esize == 64 {
		return v
	}
	return k.b.Reinterpret(vtype(esize), v)
}

// vput writes a 128-bit vector to V[n]; with q=false only its low half is
// kept and the upper half is cleared.
func (k *blk) vput(n int, v Value, q bool) {
	b := k.b
	if v.Type() != v2x64 {
		v = b.Reinterpret(v2x64, v)
	}
	if !q {
		v = b.InsertLane(v, 1, b.Const(0))
	}
	k.setVreg(n, v)
}

func (k *blk) ones(esize uint8) Value {
	return k.b.Splat(vtype(esize), k.b.CastUnsigned(k.b.Const(^uint64(0)), esize))
}

func (k *blk) vnot(v Value, esize uint8) Value { return k.b.Xor(v, k.ones(esize)) }

func qbit(insn uint32) bool { return field(insn, 30, 1) != 0 }

func esizeOf(size uint32) uint8 { return 8 << size }

// concatIndex maps element j of (a[0:e] ++ b[0:e]) to a ShuffleLanes index
// over a‖b, where each register has l lanes.
func concatIndex(j, e, l int) uint16 {
	if j < e {
		return uint16(j)
	}
	return uint16(l + j - e)
}

// shuffle2 builds a vector from a‖b using f(i) for each of the l lanes; lanes
// at or beyond count (the Q=0 upper half) take lane 0.
func (k *blk) shuffle2(a, bv Value, l, count int, f func(i int) uint16) Value {
	idx := make([]uint16, l)
	for i := 0; i < l; i++ {
		if i < count {
			idx[i] = f(i)
		}
	}
	return k.b.ShuffleLanes(a, bv, idx)
}

func (k *blk) simd(insn uint32) bool {
	switch {
	case insn&0x9f200400 == 0x0e200400:
		return k.simd3same(insn)
	case insn&0x9f200c00 == 0x0e200000:
		return k.simd3diff(insn)
	case insn&0x9f3e0c00 == 0x0e200800:
		return k.simd2misc(insn)
	case insn&0x9f3e0c00 == 0x0e300800:
		return k.simdAcross(insn)
	case insn&0x9fe08400 == 0x0e000400:
		return k.simdCopy(insn)
	case insn&0x9ff80400 == 0x0f000400:
		return k.simdModImm(insn)
	case insn&0x9f800400 == 0x0f000400:
		return k.simdShiftImm(insn)
	case insn&0xbf208c00 == 0x0e000800:
		return k.simdPermute(insn)
	case insn&0xbf208400 == 0x2e000000:
		return k.simdExt(insn)
	case insn&0xffe0fc00 == 0x5e000400: // DUP (element, scalar), alias MOV
		imm5 := field(insn, 16, 5)
		if imm5&0xf == 0 {
			return false
		}
		size := uint32(0)
		for imm5>>size&1 == 0 {
			size++
		}
		e := esizeOf(size)
		lane := k.b.ExtractLane(k.vget(rn(insn), e), uint16(imm5>>(size+1)))
		k.vput(rd(insn), k.b.InsertLane(k.vzero(e), 0, lane), false)
		return true
	case insn&0xdf200400 == 0x5e200400:
		return k.scalar3same(insn)
	case insn&0xdf3e0c00 == 0x5e200800:
		return k.scalar2misc(insn)
	case insn&0xdf3e0c00 == 0x5e300800:
		return k.scalarPairwise(insn)
	case insn&0xdf800400 == 0x5f000400:
		return k.scalarShiftImm(insn)
	}
	return false
}

// vcmp returns all-ones lanes where x cond y holds.
func (k *blk) vcmp(x Value, cond ir.BranchCondition, y Value, esize uint8) Value {
	return k.b.MaskVector(vtype(esize), k.b.VCompare(x, cond, y))
}

func (k *blk) simd3same(insn uint32) bool {
	b := k.b
	q, u := qbit(insn), field(insn, 29, 1) != 0
	size, opcode := field(insn, 22, 2), field(insn, 11, 5)
	n, m, d := rn(insn), rm(insn), rd(insn)
	if opcode == 3 { // bitwise, size selects the operation
		x, y := k.vget(n, 64), k.vget(m, 64)
		var r Value
		switch {
		case !u && size == 0:
			r = b.And(x, y)
		case !u && size == 1:
			r = b.And(x, k.vnot(y, 64))
		case !u && size == 2:
			r = b.Or(x, y)
		case !u && size == 3:
			r = b.Or(x, k.vnot(y, 64))
		case u && size == 0:
			r = b.Xor(x, y)
		default:
			dv := k.vget(d, 64)
			switch size {
			case 1: // BSL: (d & n) | (~d & m)
				r = b.Or(b.And(dv, x), b.And(k.vnot(dv, 64), y))
			case 2: // BIT: (d & ~m) | (n & m)
				r = b.Or(b.And(dv, k.vnot(y, 64)), b.And(x, y))
			case 3: // BIF: (d & m) | (n & ~m)
				r = b.Or(b.And(dv, y), b.And(x, k.vnot(y, 64)))
			}
		}
		k.vput(d, r, q)
		return true
	}
	if size == 3 && !q {
		return false
	}
	e := esizeOf(size)
	x, y := k.vget(n, e), k.vget(m, e)
	l := 128 / int(e)
	cnt := l
	if !q {
		cnt = l / 2
	}
	var r Value
	switch opcode {
	case 0x10: // ADD, SUB
		if u {
			r = b.Sub(x, y)
		} else {
			r = b.Add(x, y)
		}
	case 0x11: // CMTST, CMEQ
		if u {
			r = k.vcmp(x, ir.BranchEqual, y, e)
		} else {
			z := k.vzero(e)
			r = k.vcmp(b.And(x, y), ir.BranchNotEqual, z, e)
		}
	case 0x06: // CMGT, CMHI
		if u {
			r = k.vcmp(x, ir.BranchAbove, y, e)
		} else {
			r = k.vcmp(x, ir.BranchGreater, y, e)
		}
	case 0x07: // CMGE, CMHS
		if u {
			r = k.vcmp(x, ir.BranchAboveEqual, y, e)
		} else {
			r = k.vcmp(x, ir.BranchGreaterEqual, y, e)
		}
	case 0x0c, 0x0d: // SMAX/UMAX, SMIN/UMIN
		if size == 3 {
			return false
		}
		r = k.minmax(x, y, u, opcode == 0x0c)
	case 0x08: // SSHL, USHL
		r = k.vshlReg(x, y, e, cnt, !u)
	case 0x13: // MUL
		if u || size == 3 {
			return false
		}
		r = b.Mul(x, y)
	case 0x12: // MLA, MLS
		if size == 3 {
			return false
		}
		acc := k.vget(d, e)
		if u {
			r = b.Sub(acc, b.Mul(x, y))
		} else {
			r = b.Add(acc, b.Mul(x, y))
		}
	case 0x14, 0x15, 0x17: // SMAXP/UMAXP, SMINP/UMINP, ADDP
		if opcode == 0x17 && u {
			return false
		}
		if opcode != 0x17 && size == 3 {
			return false
		}
		even := k.shuffle2(x, y, l, cnt, func(i int) uint16 { return concatIndex(2*i, cnt, l) })
		odd := k.shuffle2(x, y, l, cnt, func(i int) uint16 { return concatIndex(2*i+1, cnt, l) })
		if opcode == 0x17 {
			r = b.Add(even, odd)
		} else {
			r = k.minmax(even, odd, u, opcode == 0x14)
		}
	default:
		return false
	}
	k.vput(d, r, q)
	return true
}

func (k *blk) minmax(x, y Value, unsigned, max bool) Value {
	b := k.b
	switch {
	case unsigned && max:
		return b.MaxUnsigned(x, y)
	case unsigned:
		return b.MinUnsigned(x, y)
	case max:
		return b.MaxSigned(x, y)
	}
	return b.MinSigned(x, y)
}

// widen extends half of v's lanes (the upper half if high) to twice their
// width.
func (k *blk) widen(v Value, signed, high bool) Value {
	if signed {
		return k.b.WidenHalfLanesSigned(v, high)
	}
	return k.b.WidenHalfLanes(v, high)
}

func (k *blk) simd3diff(insn uint32) bool {
	b := k.b
	q, u := qbit(insn), field(insn, 29, 1) != 0
	size, opcode := field(insn, 22, 2), field(insn, 12, 4)
	if size == 3 {
		return false
	}
	e := esizeOf(size)
	n, m, d := rn(insn), rm(insn), rd(insn)
	if opcode == 4 || opcode == 6 { // ADDHN, SUBHN; RADDHN, RSUBHN (U)
		x, y := k.vget(n, 2*e), k.vget(m, 2*e)
		var r Value
		if opcode == 6 {
			r = b.Sub(x, y)
		} else {
			r = b.Add(x, y)
		}
		if u {
			r = b.Add(r, b.Splat(vtype(2*e), b.CastUnsigned(b.Const(uint64(1)<<(e-1)), 2*e)))
		}
		k.narrowTo(d, k.vshr(r, e, 2*e, false), e, q)
		return true
	}
	if opcode > 3 {
		return false
	}
	var x Value
	if opcode&1 != 0 { // ADDW, SUBW: the first operand is already wide
		x = k.vget(n, 2*e)
	} else {
		x = k.widen(k.vget(n, e), !u, q)
	}
	y := k.widen(k.vget(m, e), !u, q)
	var r Value
	if opcode&2 != 0 {
		r = b.Sub(x, y)
	} else {
		r = b.Add(x, y)
	}
	k.vput(d, r, true)
	return true
}

// byteShuffle permutes the bytes of v with idx (16 entries).
func (k *blk) byteShuffle(v Value, idx []uint16) Value {
	return k.b.ShuffleLanes(v, v, idx)
}

func (k *blk) simd2misc(insn uint32) bool {
	b := k.b
	q, u := qbit(insn), field(insn, 29, 1) != 0
	size, opcode := field(insn, 22, 2), field(insn, 12, 5)
	n, d := rn(insn), rd(insn)
	e := esizeOf(size)
	switch {
	case opcode <= 1: // REV64, REV32, REV16
		var container int
		switch {
		case opcode == 0 && !u:
			container = 8
		case opcode == 0 && u:
			container = 4
		case opcode == 1 && !u:
			container = 2
		default:
			return false
		}
		eb := int(e / 8)
		if eb >= container {
			return false
		}
		idx := make([]uint16, 16)
		for i := 0; i < 16; i++ {
			c := i / container * container
			off := i - c
			elem, within := off/eb, off%eb
			idx[i] = uint16(c + (container/eb-1-elem)*eb + within)
		}
		k.vput(d, k.byteShuffle(k.vget(n, 8), idx), q)
		return true
	case opcode == 5 && !u && size == 0: // CNT
		k.vput(d, k.bytePopcount(n), q)
		return true
	case opcode == 5 && u && size == 0: // NOT
		k.vput(d, k.vnot(k.vget(n, 64), 64), q)
		return true
	case opcode >= 8 && opcode <= 10: // compares with zero
		if size == 3 && !q {
			return false
		}
		x := k.vget(n, e)
		z := k.vzero(e)
		var cond ir.BranchCondition
		switch {
		case opcode == 8 && !u:
			cond = ir.BranchGreater
		case opcode == 8 && u:
			cond = ir.BranchGreaterEqual
		case opcode == 9 && !u:
			cond = ir.BranchEqual
		case opcode == 9 && u:
			cond = ir.BranchLessEqual
		case opcode == 10 && !u:
			cond = ir.BranchLess
		default:
			return false
		}
		k.vput(d, k.vcmp(x, cond, z, e), q)
		return true
	case opcode == 11: // ABS, NEG
		if size == 3 && !q {
			return false
		}
		x := k.vget(n, e)
		z := k.vzero(e)
		neg := b.Sub(z, x)
		if u {
			k.vput(d, neg, q)
		} else {
			k.vput(d, b.SelectLanes(b.VCompare(x, ir.BranchLess, z), neg, x), q)
		}
		return true
	case opcode == 0x0f && size >= 2: // FABS (U=0), FNEG (U=1)
		fe := uint8(32)
		if size == 3 {
			fe = 64
		}
		if size == 3 && !q {
			return false
		}
		x := k.vget(n, fe)
		sign := b.Splat(vtype(fe), b.CastUnsigned(b.Const(uint64(1)<<(fe-1)), fe))
		if u {
			k.vput(d, b.Xor(x, sign), q)
		} else {
			k.vput(d, b.And(x, k.vnot(sign, fe)), q)
		}
		return true
	case opcode == 0x12 && !u: // XTN, XTN2
		if size == 3 {
			return false
		}
		k.narrowTo(d, k.vget(n, 2*e), e, q)
		return true
	}
	return false
}

// narrowTo keeps the low half of each 2e-bit lane of wide and writes the e-bit
// result to the low half of V[d] (q=false, upper half cleared) or to its upper
// half (q=true, lower half kept).
func (k *blk) narrowTo(d int, wide Value, e uint8, q bool) {
	b := k.b
	l := 128 / int(e)
	halves := b.Reinterpret(vtype(e), wide)
	if !q {
		r := k.shuffle2(halves, halves, l, l/2, func(i int) uint16 { return uint16(2 * i) })
		k.vput(d, r, false)
		return
	}
	old := k.vget(d, e)
	// lanes 0..l/2-1 from old, l/2.. from the narrowed values (second operand)
	r := k.shuffle2(old, halves, l, l, func(i int) uint16 {
		if i < l/2 {
			return uint16(i)
		}
		return uint16(l + 2*(i-l/2))
	})
	k.vput(d, r, true)
}

// bytePopcount counts the set bits of every byte of V[n].
func (k *blk) bytePopcount(n int) Value {
	b := k.b
	pc := func(x Value) Value {
		x = b.Sub(x, b.And(b.ShiftRight(x, 1), k.lit(0x5555555555555555)))
		x = b.Add(b.And(x, k.lit(0x3333333333333333)), b.And(b.ShiftRight(x, 2), k.lit(0x3333333333333333)))
		return b.And(b.Add(x, b.ShiftRight(x, 4)), k.lit(0x0f0f0f0f0f0f0f0f))
	}
	return k.vhalves(pc(k.vlane(n, 0)), pc(k.vlane(n, 1)))
}

func (k *blk) simdAcross(insn uint32) bool {
	b := k.b
	q, u := qbit(insn), field(insn, 29, 1) != 0
	size, opcode := field(insn, 22, 2), field(insn, 12, 5)
	n, d := rn(insn), rd(insn)
	if size == 3 || (size == 2 && !q) {
		return false
	}
	e := esizeOf(size)
	cnt := 128 / int(e)
	if !q {
		cnt /= 2
	}
	v := k.vget(n, e)
	lane := func(i int) Value { return b.ExtractLane(v, uint16(i)) }
	var acc Value
	switch opcode {
	case 0x03: // SADDLV, UADDLV
		w := 2 * e
		ext := func(x Value) Value {
			if u {
				return b.CastUnsigned(x, w)
			}
			return b.CastUnsigned(b.SignExtend(x, e), w)
		}
		acc = ext(lane(0))
		for i := 1; i < cnt; i++ {
			acc = b.Add(acc, ext(lane(i)))
		}
	case 0x1b: // ADDV
		if u {
			return false
		}
		acc = lane(0)
		for i := 1; i < cnt; i++ {
			acc = b.Add(acc, lane(i))
		}
	case 0x0a, 0x1a: // MAXV, MINV
		acc = lane(0)
		for i := 1; i < cnt; i++ {
			acc = k.minmax(acc, lane(i), u, opcode == 0x0a)
		}
	default:
		return false
	}
	k.fset(d, acc)
	return true
}

func (k *blk) simdCopy(insn uint32) bool {
	b := k.b
	q, op := qbit(insn), field(insn, 29, 1)
	imm5, imm4 := field(insn, 16, 5), field(insn, 11, 4)
	n, d := rn(insn), rd(insn)
	if imm5&0xf == 0 {
		return false
	}
	size := uint32(0)
	for imm5>>size&1 == 0 {
		size++
	}
	e := esizeOf(size)
	index := uint16(imm5 >> (size + 1))
	switch {
	case op == 1: // INS (element)
		if !q {
			return false
		}
		src := b.ExtractLane(k.vget(n, e), uint16(imm4>>size))
		k.vput(d, b.InsertLane(k.vget(d, e), index, src), true)
	case imm4 == 0: // DUP (element)
		if size == 3 && !q {
			return false
		}
		k.vput(d, b.BroadcastLane(k.vget(n, e), index), q)
	case imm4 == 1: // DUP (general)
		if size == 3 && !q {
			return false
		}
		k.vput(d, b.Splat(vtype(e), b.CastUnsigned(k.x(n), e)), q)
	case imm4 == 3: // INS (general)
		if !q {
			return false
		}
		k.vput(d, b.InsertLane(k.vget(d, e), index, b.CastUnsigned(k.x(n), e)), true)
	case imm4 == 5: // SMOV
		if size >= 2 && !(size == 2 && q) {
			return false
		}
		v := b.SignExtend(b.ExtractLane(k.vget(n, e), index), e)
		k.setX(d, v, q)
	case imm4 == 7: // UMOV
		if (size == 3) != q {
			return false
		}
		k.setX(d, k.wide(b.ExtractLane(k.vget(n, e), index)), true)
	default:
		return false
	}
	return true
}

// advSIMDExpandImm implements AdvSIMDExpandImm; ok is false for unallocated
// encodings.
func advSIMDExpandImm(op, cmode, imm8 uint32) (uint64, bool) {
	i := uint64(imm8)
	rep32 := func(x uint64) uint64 { return x | x<<32 }
	rep16 := func(x uint64) uint64 { return x | x<<16 | x<<32 | x<<48 }
	switch cmode >> 1 {
	case 0:
		return rep32(i), true
	case 1:
		return rep32(i << 8), true
	case 2:
		return rep32(i << 16), true
	case 3:
		return rep32(i << 24), true
	case 4:
		return rep16(i), true
	case 5:
		return rep16(i << 8), true
	case 6:
		if cmode&1 == 0 {
			return rep32(i<<8 | 0xff), true
		}
		return rep32(i<<16 | 0xffff), true
	}
	switch {
	case cmode == 14 && op == 0:
		return i * 0x0101010101010101, true
	case cmode == 14 && op == 1:
		var r uint64
		for bit := 0; bit < 8; bit++ {
			if i>>bit&1 != 0 {
				r |= 0xff << (8 * bit)
			}
		}
		return r, true
	case cmode == 15 && op == 0:
		return rep32(vfpExpandImm(imm8, 32)), true
	case cmode == 15 && op == 1:
		return vfpExpandImm(imm8, 64), true
	}
	return 0, false
}

func (k *blk) simdModImm(insn uint32) bool {
	b := k.b
	q, op := qbit(insn), field(insn, 29, 1)
	cmode, o2 := field(insn, 12, 4), field(insn, 11, 1)
	imm8 := field(insn, 16, 3)<<5 | field(insn, 5, 5)
	d := rd(insn)
	if o2 != 0 || (cmode == 15 && op == 1 && !q) {
		return false
	}
	imm, ok := advSIMDExpandImm(op, cmode, imm8)
	if !ok {
		return false
	}
	// ORR and BIC (immediate) are the odd cmodes below 12.
	logical := cmode < 12 && cmode&1 == 1
	invert := op == 1 && cmode != 14 && cmode != 15
	if invert {
		imm = ^imm
	}
	apply := func(old Value) Value {
		switch {
		case logical && op == 0: // ORR
			return b.Or(old, k.lit(imm))
		case logical && op == 1: // BIC (imm already inverted)
			return b.And(old, k.lit(imm))
		}
		return k.lit(imm) // MOVI, MVNI, FMOV
	}
	lo := b.Const(0)
	if logical {
		lo = k.vlane(d, 0)
	}
	lo = apply(lo)
	hi := b.Const(0)
	if q {
		if logical {
			hi = k.vlane(d, 1)
		}
		hi = apply(hi)
	}
	k.setVreg(d, k.vhalves(lo, hi))
	return true
}

// shiftImmSize decodes immh into the element size, or 0 if reserved.
func shiftImmSize(immh uint32) uint8 {
	switch {
	case immh >= 8:
		return 64
	case immh >= 4:
		return 32
	case immh >= 2:
		return 16
	case immh == 1:
		return 8
	}
	return 0
}

// vshr shifts every lane right by sh (1..esize).
func (k *blk) vshr(x Value, sh uint8, e uint8, signed bool) Value {
	b := k.b
	if signed {
		if sh >= e {
			sh = e - 1
		}
		return b.ShiftRightArithmetic(x, sh)
	}
	if sh >= e {
		return k.vzero(e)
	}
	return b.ShiftRight(x, sh)
}

func (k *blk) simdShiftImm(insn uint32) bool {
	b := k.b
	q, u := qbit(insn), field(insn, 29, 1) != 0
	immh, immb := field(insn, 19, 4), field(insn, 16, 3)
	opcode := field(insn, 11, 5)
	n, d := rn(insn), rd(insn)
	e := shiftImmSize(immh)
	if e == 0 {
		return false
	}
	immhb := uint8(immh<<3 | immb)
	switch opcode {
	case 0x00, 0x02: // SSHR/USHR, SSRA/USRA
		if e == 64 && !q {
			return false
		}
		sh := 2*e - immhb
		r := k.vshr(k.vget(n, e), sh, e, !u)
		if opcode == 0x02 {
			r = b.Add(k.vget(d, e), r)
		}
		k.vput(d, r, q)
	case 0x0a: // SHL
		if u || (e == 64 && !q) {
			return false
		}
		k.vput(d, b.ShiftLeft(k.vget(n, e), immhb-e), q)
	case 0x10: // SHRN, SHRN2
		if u || e == 64 {
			return false
		}
		sh := 2*e - immhb
		k.narrowTo(d, k.vshr(k.vget(n, 2*e), sh, 2*e, false), e, q)
	case 0x14: // SSHLL/USHLL (SXTL/UXTL)
		if e == 64 {
			return false
		}
		r := k.widen(k.vget(n, e), !u, q)
		if sh := immhb - e; sh != 0 {
			r = b.ShiftLeft(r, sh)
		}
		k.vput(d, r, true)
	default:
		return false
	}
	return true
}

func (k *blk) simdPermute(insn uint32) bool {
	q := qbit(insn)
	size, opcode := field(insn, 22, 2), field(insn, 12, 3)
	if size == 3 && !q {
		return false
	}
	e := esizeOf(size)
	n, m, d := rn(insn), rm(insn), rd(insn)
	x, y := k.vget(n, e), k.vget(m, e)
	l := 128 / int(e)
	cnt := l
	if !q {
		cnt /= 2
	}
	half := cnt / 2
	var f func(i int) uint16
	switch opcode {
	case 1: // UZP1
		f = func(i int) uint16 { return concatIndex(2*i, cnt, l) }
	case 5: // UZP2
		f = func(i int) uint16 { return concatIndex(2*i+1, cnt, l) }
	case 3, 7: // ZIP1, ZIP2
		base := 0
		if opcode == 7 {
			base = half
		}
		f = func(i int) uint16 {
			if i%2 == 0 {
				return uint16(base + i/2)
			}
			return uint16(l + base + i/2)
		}
	case 2, 6: // TRN1, TRN2
		off := 0
		if opcode == 6 {
			off = 1
		}
		f = func(i int) uint16 {
			if i%2 == 0 {
				return uint16(i + off)
			}
			return uint16(l + i - 1 + off)
		}
	default:
		return false
	}
	k.vput(d, k.shuffle2(x, y, l, cnt, f), q)
	return true
}

func (k *blk) simdExt(insn uint32) bool {
	q := qbit(insn)
	imm4 := int(field(insn, 11, 4))
	if !q && imm4 >= 8 {
		return false
	}
	cnt := 16
	if !q {
		cnt = 8
	}
	x, y := k.vget(rn(insn), 8), k.vget(rm(insn), 8)
	k.vput(rd(insn), k.shuffle2(x, y, 16, cnt, func(i int) uint16 { return concatIndex(imm4+i, cnt, 16) }), q)
	return true
}

// laneAddr returns the CPU address of byte offset off within V[n].
func (k *blk) laneAddr(n int, off uint64) Value { return k.cpuAddr(offV + 16*uint64(n) + off) }

// cpuLoad and cpuStore move size bytes between CPU memory and values.
func (k *blk) cpuLoad(addr Value, size uint) Value {
	b := k.b
	switch size {
	case 1:
		return k.wide(b.Load8(addr))
	case 2:
		return k.wide(b.Load16(addr))
	case 4:
		return k.wide(b.Load32(addr))
	}
	return b.Load64(addr)
}

func (k *blk) cpuStore(addr, v Value, size uint) {
	b := k.b
	switch size {
	case 1:
		b.Store8(addr, v)
	case 2:
		b.Store16(addr, v)
	case 4:
		b.Store32(addr, v)
	default:
		b.Store64(addr, v)
	}
}

// postIndex updates the base register after a structure access.
func (k *blk) postIndex(insn uint32, n int, base Value, total uint64) {
	if insn&(1<<23) == 0 {
		return
	}
	m := rm(insn)
	var inc Value
	if m == 31 {
		inc = k.lit(total)
	} else {
		inc = k.x(m)
	}
	k.setXSP(n, k.b.Add(base, inc), true)
}

func (k *blk) simdLdStMulti(insn uint32) bool {
	q := qbit(insn)
	load := field(insn, 22, 1) != 0
	opcode, size := field(insn, 12, 4), field(insn, 10, 2)
	n, t := rn(insn), rd(insn)
	var nregs, selem int
	switch opcode {
	case 0:
		nregs, selem = 4, 4
	case 2:
		nregs, selem = 4, 1
	case 4:
		nregs, selem = 3, 3
	case 6:
		nregs, selem = 3, 1
	case 7:
		nregs, selem = 1, 1
	case 8:
		nregs, selem = 2, 2
	case 10:
		nregs, selem = 2, 1
	default:
		return false
	}
	if size == 3 && !q && selem != 1 {
		return false
	}
	regBytes := 8
	if q {
		regBytes = 16
	}
	eb := 1 << size
	if selem == 1 {
		eb = regBytes // contiguous registers: copy whole halves
		if eb > 8 {
			eb = 8
		}
	}
	total := uint64(nregs * regBytes)
	base := k.xsp(n)
	k.check(base, uint(total), !load)
	for s := 0; s < nregs; s++ {
		k.vspill((t + s) % 32)
	}
	b := k.b
	elems := regBytes / eb
	for e := 0; e < elems; e++ {
		for s := 0; s < nregs; s++ {
			var off uint64
			reg := (t + s) % 32
			if selem == 1 {
				off = uint64(s*regBytes + e*eb)
			} else {
				off = uint64((e*selem + s) * eb)
			}
			addr := b.Add(base, k.lit(off))
			lane := k.laneAddr(reg, uint64(e*eb))
			if load {
				k.cpuStore(lane, k.loadRaw(addr, uint(eb)), uint(eb))
			} else {
				k.storeRaw(addr, k.cpuLoad(lane, uint(eb)), uint(eb))
			}
		}
	}
	if load && !q {
		for s := 0; s < nregs; s++ {
			b.Store64(k.vhi((t+s)%32), k.lit(0))
		}
	}
	if load {
		for s := 0; s < nregs; s++ {
			k.vreload((t + s) % 32)
		}
	}
	k.postIndex(insn, n, base, total)
	return true
}

func (k *blk) simdLdStSingle(insn uint32) bool {
	b := k.b
	q := qbit(insn)
	load := field(insn, 22, 1) != 0
	r := field(insn, 21, 1)
	opcode, s, size := field(insn, 13, 3), field(insn, 12, 1), field(insn, 10, 2)
	n, t := rn(insn), rd(insn)
	selem := int(opcode&1<<1|r) + 1
	scale := opcode >> 1
	var eb uint
	var index uint64
	replicate := false
	qv := uint32(0)
	if q {
		qv = 1
	}
	switch scale {
	case 0:
		eb, index = 1, uint64(qv<<3|s<<2|size)
	case 1:
		if size&1 != 0 {
			return false
		}
		eb, index = 2, uint64(qv<<2|s<<1|size>>1)
	case 2:
		switch {
		case size == 0:
			eb, index = 4, uint64(qv<<1|s)
		case size == 1 && s == 0:
			eb, index = 8, uint64(qv)
		default:
			return false
		}
	case 3:
		if !load || s != 0 {
			return false
		}
		replicate = true
		eb = 1 << size
	}
	total := uint64(selem) * uint64(eb)
	base := k.xsp(n)
	k.check(base, uint(total), !load)
	if !replicate {
		for i := 0; i < selem; i++ {
			k.vspill((t + i) % 32)
		}
	}
	for i := 0; i < selem; i++ {
		reg := (t + i) % 32
		addr := b.Add(base, k.lit(uint64(i)*uint64(eb)))
		switch {
		case replicate:
			e := uint8(eb * 8)
			v := b.CastUnsigned(k.loadRaw(addr, eb), e)
			k.vput(reg, b.Splat(vtype(e), v), q)
		case load:
			k.cpuStore(k.laneAddr(reg, index*uint64(eb)), k.loadRaw(addr, eb), eb)
		default:
			k.storeRaw(addr, k.cpuLoad(k.laneAddr(reg, index*uint64(eb)), eb), eb)
		}
	}
	if load && !replicate {
		for i := 0; i < selem; i++ {
			k.vreload((t + i) % 32)
		}
	}
	k.postIndex(insn, n, base, total)
	return true
}

// ---- scalar forms on D registers ----

func (k *blk) scalar3same(insn uint32) bool {
	b := k.b
	u := field(insn, 29, 1) != 0
	size, opcode := field(insn, 22, 2), field(insn, 11, 5)
	if u && size >= 2 && opcode == 0x1a { // FABD (scalar)
		fe := uint8(32 << (size & 1))
		k.fset(rd(insn), b.FAbs(b.FSub(k.fget(rn(insn), fe), k.fget(rm(insn), fe))))
		return true
	}
	if size != 3 {
		return false
	}
	x, y := k.fget(rn(insn), 64), k.fget(rm(insn), 64)
	ones := func(p Predicate) Value { return b.Sub(k.lit(0), b.PredicateValue(p, 64)) }
	var r Value
	switch opcode {
	case 0x10:
		if u {
			r = b.Sub(x, y)
		} else {
			r = b.Add(x, y)
		}
	case 0x11:
		if u {
			r = ones(b.Compare(x, ir.BranchEqual, y))
		} else {
			r = ones(b.IsZero(b.And(x, y)).Not())
		}
	case 0x06:
		if u {
			r = ones(b.Compare(x, ir.BranchAbove, y))
		} else {
			r = ones(b.Compare(x, ir.BranchGreater, y))
		}
	case 0x07:
		if u {
			r = ones(b.Compare(x, ir.BranchAboveEqual, y))
		} else {
			r = ones(b.Compare(x, ir.BranchGreaterEqual, y))
		}
	default:
		return false
	}
	k.fset(rd(insn), r)
	return true
}

func (k *blk) scalar2misc(insn uint32) bool {
	b := k.b
	u := field(insn, 29, 1) != 0
	size, opcode := field(insn, 22, 2), field(insn, 12, 5)
	if fe := uint8(32 << (size & 1)); opcode == 0x1d && size < 2 { // SCVTF, UCVTF (scalar, integer in an FP register)
		x := k.fget(rn(insn), fe)
		if u {
			k.fset(rd(insn), b.FFromUnsigned(x, fe))
		} else {
			k.fset(rd(insn), b.FFromSigned(x, fe))
		}
		return true
	} else if opcode == 0x1b && size >= 2 { // FCVTZS, FCVTZU (scalar)
		x := k.fget(rn(insn), fe)
		if u {
			k.fset(rd(insn), b.FToUnsigned(x, fe))
		} else {
			k.fset(rd(insn), b.FToSigned(x, fe))
		}
		return true
	}
	if size != 3 {
		return false
	}
	x := k.fget(rn(insn), 64)
	ones := func(p Predicate) Value { return b.Sub(k.lit(0), b.PredicateValue(p, 64)) }
	var r Value
	switch {
	case opcode == 8 && !u:
		r = ones(b.CompareImmediate(x, ir.BranchGreater, 0))
	case opcode == 8 && u:
		r = ones(b.CompareImmediate(x, ir.BranchGreaterEqual, 0))
	case opcode == 9 && !u:
		r = ones(b.IsZero(x))
	case opcode == 9 && u:
		r = ones(b.CompareImmediate(x, ir.BranchLessEqual, 0))
	case opcode == 10 && !u:
		r = ones(b.IsNegative(x))
	case opcode == 11 && u: // NEG
		r = b.Sub(k.lit(0), x)
	case opcode == 11 && !u: // ABS
		r = b.Select(b.PredicateValue(b.IsNegative(x), 64), b.Sub(k.lit(0), x), x)
	default:
		return false
	}
	k.fset(rd(insn), r)
	return true
}

func (k *blk) scalarPairwise(insn uint32) bool {
	b := k.b
	u := field(insn, 29, 1) != 0
	size, opcode := field(insn, 22, 2), field(insn, 12, 5)
	if u || size != 3 || opcode != 0x1b { // ADDP Dd, Vn.2D
		return false
	}
	k.fset(rd(insn), b.Add(k.vlane(rn(insn), 0), k.vlane(rn(insn), 1)))
	return true
}

func (k *blk) scalarShiftImm(insn uint32) bool {
	b := k.b
	u := field(insn, 29, 1) != 0
	immh, immb := field(insn, 19, 4), field(insn, 16, 3)
	opcode := field(insn, 11, 5)
	if immh < 8 { // only the 64-bit scalar forms
		return false
	}
	immhb := uint8(immh<<3 | immb)
	x := k.fget(rn(insn), 64)
	var r Value
	switch opcode {
	case 0x00, 0x02: // SSHR/USHR, SSRA/USRA
		sh := 128 - immhb
		switch {
		case u && sh >= 64:
			r = k.lit(0)
		case u:
			r = b.ShiftRight(x, sh)
		case sh >= 64:
			r = b.ShiftRightArithmetic(x, 63)
		default:
			r = b.ShiftRightArithmetic(x, sh)
		}
		if opcode == 0x02 {
			r = b.Add(k.fget(rd(insn), 64), r)
		}
	case 0x0a: // SHL
		if u {
			return false
		}
		r = b.ShiftLeft(x, immhb-64)
	default:
		return false
	}
	k.fset(rd(insn), r)
	return true
}

// vshlReg shifts each of the first cnt lanes of x by the signed low byte of
// the same lane of y: left when positive, right (arithmetic if signed) when
// negative, with shifts of the lane width or more giving 0 (or the sign).
// Lanes are done one at a time, in 64-bit scalars.
func (k *blk) vshlReg(x, y Value, e uint8, cnt int, signed bool) Value {
	b := k.b
	r := k.vzero(e)
	for i := 0; i < cnt; i++ {
		xi := b.CastUnsigned(b.ExtractLane(x, uint16(i)), 64)
		if signed && e < 64 {
			xi = b.SignExtend(xi, e)
		}
		sh := b.SignExtend(b.CastUnsigned(b.ExtractLane(y, uint16(i)), 64), 8)
		neg := b.Sub(k.lit(0), sh)
		// Left: amounts of e or more give 0 (unsigned compare also sends
		// negative amounts there; they take the right shift below).
		left := b.Select(b.CompareValue(sh, ir.BranchBelow, k.lit(uint64(e))), b.ShiftLeftBy(xi, sh), k.lit(0))
		var right Value
		if signed {
			right = b.ShiftRightArithmeticBy(xi, b.MinUnsigned(neg, k.lit(63)))
		} else {
			right = b.Select(b.CompareValue(neg, ir.BranchBelow, k.lit(uint64(e))), b.ShiftRightBy(xi, neg), k.lit(0))
		}
		v := b.Select(b.CompareValue(sh, ir.BranchLess, k.lit(0)), right, left)
		r = b.InsertLane(r, uint16(i), b.CastUnsigned(v, e))
	}
	return r
}
