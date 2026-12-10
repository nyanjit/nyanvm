package bt

import (
	"math"
	"math/bits"
	"unsafe"
)

// The interpreter's integer SIMD and scalar FP subset: what glibc's string
// and memory functions and the occasional floating-point formatting run
// when they are still cold. Everything else in these groups is declined
// (and compiled).

// vec is a SIMD&FP register as 16 bytes, lane 0 first.
type vec [16]byte

func (x *interp) vget(n int) vec { return *(*vec)(unsafe.Pointer(&x.c.V[n])) }

func (x *interp) vput(n int, v vec, q bool) {
	if !q {
		clear(v[8:])
	}
	*(*vec)(unsafe.Pointer(&x.c.V[n])) = v
}

func (v *vec) lane(i, size uint) uint64 { return load(unsafe.Pointer(&v[i*size]), uint64(size)) }

func (v *vec) setLane(i, size uint, e uint64) { store(unsafe.Pointer(&v[i*size]), uint64(size), e) }

func sx(e uint64, size uint) int64 { return int64(signExtend(e, uint64(size))) }

// simd dispatches the AdvSIMD vector groups the interpreter implements.
func (x *interp) simd(insn uint32) stepResult {
	switch {
	case insn&0x9f200400 == 0x0e200400 && field(insn, 11, 5) >= 0x18:
		return x.simdFP3(insn)
	case insn&0x9f200400 == 0x0e200400:
		return x.simd3Same(insn)
	case insn&0x9f3e0c00 == 0x0e200800:
		return x.simd2Misc(insn)
	case insn&0x9f3e0c00 == 0x0e300800:
		return x.simdAcross(insn)
	case insn&0x9f800400 == 0x0f000400 && field(insn, 19, 4) != 0:
		return x.simdShiftImm(insn)
	case insn&0xbfe08400 == 0x2e000000:
		return x.simdExt(insn)
	case insn&0xbf80f400 == 0x0f809000:
		return x.simdFMulElem(insn)
	case insn&0x9f200c00 == 0x0e200000:
		return x.simd3Diff(insn)
	case insn&0x9f000400 == 0x0f000000 && (field(insn, 12, 4) == 2 || field(insn, 12, 4) == 6 || field(insn, 12, 4) == 10):
		return x.simdLongElem(insn)
	case insn&0xdfe0fc00 == 0x5ee04400: // SSHL, USHL (scalar, 64-bit)
		x.c.V[rd(insn)] = [2]uint64{shlReg(x.c.V[rn(insn)][0], x.c.V[rm(insn)][0], 64, field(insn, 29, 1) == 0), 0}
		return stepNext
	case insn&0xbf208c00 == 0x0e000800:
		return x.simdPermute(insn)
	}
	return stepUnsupported
}

func lanesOf(q bool, size uint) uint {
	if q {
		return 16 / size
	}
	return 8 / size
}

func (x *interp) simd3Same(insn uint32) stepResult {
	q, u := field(insn, 30, 1) != 0, field(insn, 29, 1) != 0
	sz, opcode := field(insn, 22, 2), field(insn, 11, 5)
	a, b := x.vget(rn(insn)), x.vget(rm(insn))
	d := rd(insn)
	if opcode == 3 { // logical: size selects the operation
		dst := x.vget(d)
		var r vec
		for i := range r {
			switch {
			case !u && sz == 0:
				r[i] = a[i] & b[i]
			case !u && sz == 1:
				r[i] = a[i] &^ b[i]
			case !u && sz == 2:
				r[i] = a[i] | b[i]
			case !u:
				r[i] = a[i] | ^b[i]
			case sz == 0:
				r[i] = a[i] ^ b[i]
			case sz == 1: // BSL
				r[i] = dst[i]&a[i] | ^dst[i]&b[i]
			case sz == 2: // BIT
				r[i] = b[i]&a[i] | ^b[i]&dst[i]
			default: // BIF
				r[i] = ^b[i]&a[i] | b[i]&dst[i]
			}
		}
		x.vput(d, r, q)
		return stepNext
	}
	size := uint(1) << sz
	if size == 8 && !q {
		return stepUnsupported
	}
	n := lanesOf(q, size)
	mask := ones(size * 8)
	var r vec
	pairwise := opcode == 0x14 || opcode == 0x15 || opcode == 0x17
	for i := uint(0); i < n; i++ {
		ea, eb := a.lane(i, size), b.lane(i, size)
		if pairwise {
			// Pairs of adjacent lanes of a, then of b.
			src, j := &a, 2*i
			if j >= n {
				src, j = &b, j-n
			}
			ea, eb = src.lane(j, size), src.lane(j+1, size)
		}
		var e uint64
		switch opcode {
		case 0x10: // ADD, SUB
			if u {
				e = ea - eb
			} else {
				e = ea + eb
			}
		case 0x11: // CMTST, CMEQ
			if !u && ea&eb != 0 || u && ea == eb {
				e = mask
			}
		case 0x06, 0x07: // CMGT, CMHI, CMGE, CMHS
			var t bool
			if u {
				t = ea > eb || opcode == 0x07 && ea == eb
			} else {
				t = sx(ea, size) > sx(eb, size) || opcode == 0x07 && ea == eb
			}
			if t {
				e = mask
			}
		case 0x0c, 0x0d, 0x14, 0x15: // [SU]MAX, [SU]MIN, and pairwise
			isMax := opcode&1 == 0
			var aWins bool
			if u {
				aWins = ea > eb == isMax || ea == eb
			} else {
				aWins = sx(ea, size) > sx(eb, size) == isMax || ea == eb
			}
			if aWins {
				e = ea
			} else {
				e = eb
			}
		case 0x17: // ADDP
			if u {
				return stepUnsupported
			}
			e = ea + eb
		default:
			return stepUnsupported
		}
		r.setLane(i, size, e&mask)
	}
	x.vput(d, r, q)
	return stepNext
}

func (x *interp) simd2Misc(insn uint32) stepResult {
	q, u := field(insn, 30, 1) != 0, field(insn, 29, 1) != 0
	sz, opcode := field(insn, 22, 2), field(insn, 12, 5)
	size := uint(1) << sz
	if size == 8 && !q {
		return stepUnsupported
	}
	a := x.vget(rn(insn))
	var r vec
	switch {
	case opcode == 5 && sz == 1 && u: // RBIT
		for i := range r {
			r[i] = bits.Reverse8(a[i])
		}
		x.vput(rd(insn), r, q)
		return stepNext
	case opcode == 5 && sz == 0: // CNT, NOT
		for i := range r {
			if u {
				r[i] = ^a[i]
			} else {
				r[i] = byte(bits.OnesCount8(a[i]))
			}
		}
	case opcode >= 8 && opcode <= 11: // compare with zero, ABS, NEG
		mask := ones(size * 8)
		for i := uint(0); i < lanesOf(q, size); i++ {
			s := sx(a.lane(i, size), size)
			var t bool
			switch {
			case opcode == 8 && !u:
				t = s > 0
			case opcode == 8:
				t = s >= 0
			case opcode == 9 && !u:
				t = s == 0
			case opcode == 9:
				t = s <= 0
			case opcode == 10 && !u:
				t = s < 0
			case opcode == 11 && !u: // ABS
				if s < 0 {
					s = -s
				}
				r.setLane(i, size, uint64(s)&mask)
				continue
			case opcode == 11: // NEG
				r.setLane(i, size, uint64(-s)&mask)
				continue
			default:
				return stepUnsupported
			}
			if t {
				r.setLane(i, size, mask)
			}
		}
	default:
		return stepUnsupported
	}
	x.vput(rd(insn), r, q)
	return stepNext
}

func (x *interp) simdAcross(insn uint32) stepResult {
	q, u := field(insn, 30, 1) != 0, field(insn, 29, 1) != 0
	sz, opcode := field(insn, 22, 2), field(insn, 12, 5)
	size := uint(1) << sz
	if size == 8 || size == 4 && !q {
		return stepUnsupported
	}
	a := x.vget(rn(insn))
	n := lanesOf(q, size)
	acc := a.lane(0, size)
	for i := uint(1); i < n; i++ {
		e := a.lane(i, size)
		switch opcode {
		case 0x1b: // ADDV
			if u {
				return stepUnsupported
			}
			acc += e
		case 0x0a, 0x1a: // [SU]MAXV, [SU]MINV
			isMax := opcode == 0x0a
			var eWins bool
			if u {
				eWins = e > acc == isMax && e != acc
			} else {
				eWins = sx(e, size) > sx(acc, size) == isMax && e != acc
			}
			if eWins {
				acc = e
			}
		default:
			return stepUnsupported
		}
	}
	var r vec
	r.setLane(0, size, acc&ones(size*8))
	x.vput(rd(insn), r, false)
	return stepNext
}

func (x *interp) simdShiftImm(insn uint32) stepResult {
	q, u := field(insn, 30, 1) != 0, field(insn, 29, 1) != 0
	immh, immb, opcode := field(insn, 19, 4), field(insn, 16, 3), field(insn, 11, 5)
	if u && (opcode == 0x08 || opcode == 0x0a) {
		return x.simdShiftInsert(insn)
	}
	var size uint
	switch {
	case immh >= 8:
		size = 8
	case immh >= 4:
		size = 4
	case immh >= 2:
		size = 2
	default:
		size = 1
	}
	immhb := uint(immh<<3 | immb)
	a := x.vget(rn(insn))
	d := rd(insn)
	var r vec
	switch opcode {
	case 0x00, 0x0a: // SSHR, USHR; SHL
		if size == 8 && !q || opcode == 0x0a && u {
			return stepUnsupported
		}
		for i := uint(0); i < lanesOf(q, size); i++ {
			e := a.lane(i, size)
			var v uint64
			if opcode == 0x0a {
				v = e << (immhb - size*8)
			} else {
				shift := size*16 - immhb
				if u {
					if shift < 64 {
						v = e >> shift
					}
				} else {
					v = uint64(sx(e, size) >> min(shift, 63))
				}
			}
			r.setLane(i, size, v&ones(size*8))
		}
		x.vput(d, r, q)
	case 0x10: // SHRN, SHRN2
		if u || size == 8 {
			return stepUnsupported
		}
		shift := size*16 - immhb
		r = x.vget(d)
		base := uint(0)
		if q {
			base = 8 / size
		}
		for i := uint(0); i < 8/size; i++ {
			r.setLane(base+i, size, a.lane(i, 2*size)>>shift)
		}
		x.vput(d, r, true)
		if !q {
			x.c.V[d][1] = 0
		}
	case 0x14: // SSHLL, USHLL (and with them SXTL, UXTL), and the 2 forms
		if size == 8 {
			return stepUnsupported
		}
		shift := immhb - size*8
		base := uint(0)
		if q {
			base = 8 / size
		}
		for i := uint(0); i < 8/size; i++ {
			e := a.lane(base+i, size)
			if !u {
				e = uint64(sx(e, size))
			}
			r.setLane(i, 2*size, e<<shift&ones(size*16))
		}
		x.vput(d, r, true)
	default:
		return stepUnsupported
	}
	return stepNext
}

func (x *interp) simdExt(insn uint32) stepResult {
	q := field(insn, 30, 1) != 0
	pos := uint(field(insn, 11, 4))
	if !q && pos >= 8 {
		return stepUnsupported
	}
	a, b := x.vget(rn(insn)), x.vget(rm(insn))
	var cat [32]byte
	n := uint(16)
	if !q {
		n = 8
	}
	copy(cat[:n], a[:n])
	copy(cat[n:2*n], b[:n])
	var r vec
	copy(r[:n], cat[pos:pos+n])
	x.vput(rd(insn), r, q)
	return stepNext
}

func (x *interp) simdPermute(insn uint32) stepResult {
	q := field(insn, 30, 1) != 0
	size := uint(1) << field(insn, 22, 2)
	op := field(insn, 12, 3)
	if size == 8 && !q || op == 0 || op == 4 {
		return stepUnsupported
	}
	a, b := x.vget(rn(insn)), x.vget(rm(insn))
	n := lanesOf(q, size)
	part := uint(op >> 2) // 0: the first forms, 1: the second
	var r vec
	for i := uint(0); i < n; i++ {
		var e uint64
		switch op & 3 {
		case 1: // UZP: even (or odd) lanes of a, then of b
			j := 2*i + part
			if j < n {
				e = a.lane(j, size)
			} else {
				e = b.lane(j-n, size)
			}
		case 2: // TRN
			if i%2 == 0 {
				e = a.lane(i+part, size)
			} else {
				e = b.lane(i-1+part, size)
			}
		case 3: // ZIP
			j := i/2 + part*n/2
			if i%2 == 0 {
				e = a.lane(j, size)
			} else {
				e = b.lane(j, size)
			}
		}
		r.setLane(i, size, e)
	}
	x.vput(rd(insn), r, q)
	return stepNext
}

// Scalar floating point, single and double precision. Arithmetic runs on
// Go's float operations, which are the host's FP instructions, so results
// (NaN propagation included) are the guest's as long as its FPCR is the
// default (round to nearest, no flush to zero, no default NaN); otherwise
// the instruction is declined and compiled.

func (x *interp) fp(insn uint32) stepResult {
	typ := field(insn, 22, 2)
	if typ > 1 {
		return stepUnsupported // half precision
	}
	dbl := typ == 1
	n, m, d := rn(insn), rm(insn), rd(insn)
	get := func(r int) uint64 {
		if dbl {
			return x.c.V[r][0]
		}
		return uint64(uint32(x.c.V[r][0]))
	}
	put := func(r int, v uint64) { x.c.V[r] = [2]uint64{v, 0} }
	sign := uint64(1) << 63
	if !dbl {
		sign = 1 << 31
	}
	switch {
	case insn&0xff3f7c00 == 0x1e204000 && field(insn, 15, 2) != 3: // FMOV, FABS, FNEG (register)
		v := get(n)
		switch field(insn, 15, 2) {
		case 1:
			v &^= sign
		case 2:
			v ^= sign
		}
		put(d, v)
	case insn&0xff201fe0 == 0x1e201000: // FMOV (immediate)
		if field(insn, 5, 5) != 0 {
			return stepUnsupported
		}
		w := uint8(32)
		if dbl {
			w = 64
		}
		put(d, vfpExpandImm(field(insn, 13, 8), w))
	case insn&0xff20fc07 == 0x1e202000: // FCMP, FCMPE
		var b uint64
		if field(insn, 3, 1) == 0 {
			b = get(m)
		}
		x.c.NZCV = fcmpFlags(get(n), b, dbl)
	case insn&0xff200c00 == 0x1e200c00: // FCSEL
		if condHolds(field(insn, 12, 4), x.c.NZCV) {
			put(d, get(n))
		} else {
			put(d, get(m))
		}
	case insn&0xff200c00 == 0x1e200800: // FMUL, FDIV, FADD, FSUB, FNMUL
		if x.c.FPCR != 0 {
			return stepUnsupported
		}
		op := field(insn, 12, 4)
		if op > 3 && op != 8 {
			return stepUnsupported
		}
		put(d, fpArith(op, get(n), get(m), dbl))
	case insn&0x7f3ffc00 == 0x1e220000, insn&0x7f3ffc00 == 0x1e230000: // SCVTF, UCVTF (scalar, integer)
		if x.c.FPCR != 0 {
			return stepUnsupported
		}
		v := x.r(n)
		unsigned := field(insn, 16, 1) != 0
		if !sf(insn) {
			v = uint64(uint32(v))
			if !unsigned {
				v = uint64(int64(int32(v)))
			}
		}
		var f float64
		var f32 float32
		switch {
		case unsigned && dbl:
			f = float64(v)
		case dbl:
			f = float64(int64(v))
		case unsigned:
			f32 = float32(v)
		default:
			f32 = float32(int64(v))
		}
		if dbl {
			put(d, math.Float64bits(f))
		} else {
			put(d, uint64(math.Float32bits(f32)))
		}
	default:
		return stepUnsupported
	}
	return stepNext
}

func fcmpFlags(a, b uint64, dbl bool) uint64 {
	var lt, eq, un bool
	if dbl {
		fa, fb := math.Float64frombits(a), math.Float64frombits(b)
		un, lt, eq = math.IsNaN(fa) || math.IsNaN(fb), fa < fb, fa == fb
	} else {
		fa, fb := math.Float32frombits(uint32(a)), math.Float32frombits(uint32(b))
		un, lt, eq = fa != fa || fb != fb, fa < fb, fa == fb
	}
	switch {
	case un:
		return flagC | flagV
	case eq:
		return flagZ | flagC
	case lt:
		return flagN
	}
	return flagC
}

func fpArith(op uint32, a, b uint64, dbl bool) uint64 {
	if op <= 3 {
		// ARM picks the NaN by operand order (signalling first, then
		// first operand), which Go's compiler may not keep for x*y and
		// x+y: process NaN operands here.
		if r, ok := fpNaNs(a, b, dbl); ok {
			return r
		}
	}
	if dbl {
		fa, fb := math.Float64frombits(a), math.Float64frombits(b)
		var r float64
		switch op {
		case 0:
			r = fa * fb
		case 1:
			r = fa / fb
		case 2:
			r = fa + fb
		case 3:
			r = fa - fb
		case 8:
			r = -(fa * fb)
		}
		return math.Float64bits(r)
	}
	fa, fb := math.Float32frombits(uint32(a)), math.Float32frombits(uint32(b))
	var r float32
	switch op {
	case 0:
		r = fa * fb
	case 1:
		r = fa / fb
	case 2:
		r = fa + fb
	case 3:
		r = fa - fb
	case 8:
		r = -(fa * fb)
	}
	return uint64(math.Float32bits(r))
}

// simdTable implements TBL and TBX with one to four table registers.
func (x *interp) simdTable(insn uint32) stepResult {
	q, tbx := field(insn, 30, 1) != 0, field(insn, 12, 1) != 0
	regs := int(field(insn, 13, 2)) + 1
	n := rn(insn)
	var table [64]byte
	for i := 0; i < regs; i++ {
		v := x.vget((n + i) % 32)
		copy(table[16*i:], v[:])
	}
	idx := x.vget(rm(insn))
	d := rd(insn)
	r := x.vget(d)
	if !tbx {
		r = vec{}
	}
	for i := range idx {
		if j := int(idx[i]); j < 16*regs {
			r[i] = table[j]
		}
	}
	x.vput(d, r, q)
	return stepNext
}

// simdFP3 implements FADD, FSUB, FMUL and FDIV (vector) on single and
// double lanes, while the FPCR is the default.
func (x *interp) simdFP3(insn uint32) stepResult {
	q, u := field(insn, 30, 1) != 0, field(insn, 29, 1) != 0
	a, dbl, opcode := field(insn, 23, 1), field(insn, 22, 1) != 0, field(insn, 11, 5)
	if x.c.FPCR != 0 || dbl && !q {
		return stepUnsupported
	}
	var op uint32
	switch {
	case !u && a == 0 && opcode == 0x1a:
		op = 2 // FADD
	case !u && a == 1 && opcode == 0x1a:
		op = 3 // FSUB
	case u && a == 0 && opcode == 0x1b:
		op = 0 // FMUL
	case u && a == 0 && opcode == 0x1f:
		op = 1 // FDIV
	default:
		return stepUnsupported
	}
	x.fpLanes(rd(insn), q, dbl, func(i uint) uint64 {
		return fpArith(op, x.fpLane(rn(insn), i, dbl), x.fpLane(rm(insn), i, dbl), dbl)
	})
	return stepNext
}

// simdFMulElem implements FMUL (by element) on single and double lanes.
func (x *interp) simdFMulElem(insn uint32) stepResult {
	q, dbl := field(insn, 30, 1) != 0, field(insn, 22, 1) != 0
	l, h := field(insn, 21, 1), field(insn, 11, 1)
	if x.c.FPCR != 0 || dbl && (!q || l != 0) {
		return stepUnsupported
	}
	m, idx := int(field(insn, 16, 4)), uint(h)
	if dbl {
		m |= int(field(insn, 20, 1)) << 4
	} else {
		m |= int(field(insn, 20, 1)) << 4
		idx = uint(h<<1 | l)
	}
	e := x.fpLane(m, idx, dbl)
	x.fpLanes(rd(insn), q, dbl, func(i uint) uint64 {
		return fpArith(0, x.fpLane(rn(insn), i, dbl), e, dbl)
	})
	return stepNext
}

func (x *interp) fpLane(n int, i uint, dbl bool) uint64 {
	if dbl {
		return x.vlane(n, i, 8)
	}
	return x.vlane(n, i, 4)
}

// fpLanes computes every lane before writing d, which may be a source.
func (x *interp) fpLanes(d int, q, dbl bool, f func(i uint) uint64) {
	size := uint(4)
	if dbl {
		size = 8
	}
	cnt := lanesOf(q, size)
	var out [4]uint64
	for i := uint(0); i < cnt; i++ {
		out[i] = f(i)
	}
	x.c.V[d] = [2]uint64{}
	for i := uint(0); i < cnt; i++ {
		x.setVlane(d, i, size, out[i])
	}
}

// fpFixed implements SCVTF, UCVTF, FCVTZS and FCVTZU between general
// registers and fixed-point values with 1 to 64 fraction bits.
func (x *interp) fpFixed(insn uint32) stepResult {
	typ, scale := field(insn, 22, 2), field(insn, 10, 6)
	is64 := sf(insn)
	if typ > 1 || !is64 && scale < 32 || x.c.FPCR != 0 {
		return stepUnsupported
	}
	dbl := typ == 1
	fbits := 64 - int(scale)
	unsigned := field(insn, 16, 1) != 0
	n, d := rn(insn), rd(insn)
	if field(insn, 19, 1) == 0 { // [SU]CVTF: integer / 2^fbits, rounded once
		v := x.r(n)
		if !is64 {
			v = uint64(uint32(v))
			if !unsigned {
				v = uint64(int64(int32(v)))
			}
		}
		var f float64
		var f32 float32
		switch {
		case dbl && unsigned:
			f = math.Ldexp(float64(v), -fbits)
		case dbl:
			f = math.Ldexp(float64(int64(v)), -fbits)
		case unsigned:
			f32 = float32(math.Ldexp(float64(v), -fbits))
		default:
			f32 = float32(math.Ldexp(float64(int64(v)), -fbits))
		}
		if !dbl && (unsigned && v>>53 != 0 || !unsigned && int64(v) != int64(float64(int64(v)))) {
			return stepUnsupported // float64 would round before float32 does
		}
		if dbl {
			x.c.V[d] = [2]uint64{math.Float64bits(f), 0}
		} else {
			x.c.V[d] = [2]uint64{uint64(math.Float32bits(f32)), 0}
		}
		return stepNext
	}
	var f float64
	if dbl {
		f = math.Float64frombits(x.c.V[n][0])
	} else {
		f = float64(math.Float32frombits(uint32(x.c.V[n][0])))
	}
	x.set(d, fcvtSat(math.Trunc(math.Ldexp(f, fbits)), is64, unsigned), true)
	return stepNext
}

// simdShiftInsert implements SRI and SLI: the shifted source replaces the
// destination's bits it covers, the others are kept.
func (x *interp) simdShiftInsert(insn uint32) stepResult {
	q, left := field(insn, 30, 1) != 0, field(insn, 11, 5) == 0x0a
	immh := field(insn, 19, 4)
	if immh == 0 {
		return stepUnsupported
	}
	size := uint(8)
	for immh&8 == 0 {
		immh <<= 1
		size >>= 1
	}
	if size == 8 && !q {
		return stepUnsupported
	}
	immhb := uint(field(insn, 16, 7))
	esize := size * 8
	a, r := x.vget(rn(insn)), x.vget(rd(insn))
	for i := uint(0); i < lanesOf(q, size); i++ {
		e, old := a.lane(i, size), r.lane(i, size)
		var v, mask uint64
		if left {
			sh := immhb - esize
			v, mask = e<<sh, ones(esize)<<sh
		} else {
			sh := 2*esize - immhb
			if sh < 64 {
				v, mask = e>>sh, ones(esize)>>sh
			}
		}
		mask &= ones(esize)
		r.setLane(i, size, (old&^mask|v&mask)&ones(esize))
	}
	x.vput(rd(insn), r, q)
	return stepNext
}

// shlReg is SSHL/USHL on one lane of esize bits: the signed low byte of y
// shifts left when positive and right (arithmetic if signed) when negative.
func shlReg(v, y uint64, esize uint, signed bool) uint64 {
	sh := int64(int8(y))
	if signed {
		v = uint64(sx(v, esize/8))
	}
	var r uint64
	switch {
	case sh >= 0:
		if sh < int64(esize) {
			r = v << sh
		}
	case signed:
		r = uint64(int64(v) >> min(-sh, 63))
	case -sh < int64(esize):
		r = v >> -sh
	}
	return r & ones(esize)
}

// simd3Diff implements the long multiplies: [SU]MULL, [SU]MLAL and [SU]MLSL
// (and their second-half forms).
func (x *interp) simd3Diff(insn uint32) stepResult {
	q, u := field(insn, 30, 1) != 0, field(insn, 29, 1) != 0
	sz, opcode := field(insn, 22, 2), field(insn, 12, 4)
	if sz == 3 || opcode != 8 && opcode != 10 && opcode != 12 {
		return stepUnsupported
	}
	size := uint(1) << sz
	a, b := x.vget(rn(insn)), x.vget(rm(insn))
	x.longMul(insn, opcode, size, u, func(i uint) (uint64, uint64) {
		base := uint(0)
		if q {
			base = 8 / size
		}
		return a.lane(base+i, size), b.lane(base+i, size)
	})
	return stepNext
}

// simdLongElem implements [SU]MULL, [SU]MLAL and [SU]MLSL (by element).
func (x *interp) simdLongElem(insn uint32) stepResult {
	q, u := field(insn, 30, 1) != 0, field(insn, 29, 1) != 0
	sz, opcode := field(insn, 22, 2), field(insn, 12, 4)
	l, m, h := field(insn, 21, 1), field(insn, 20, 1), field(insn, 11, 1)
	var size uint
	var idx uint
	rmr := int(field(insn, 16, 4))
	switch sz {
	case 1:
		size, idx = 2, uint(h<<2|l<<1|m)
	case 2:
		size, idx = 4, uint(h<<1|l)
		rmr |= int(m) << 4
	default:
		return stepUnsupported
	}
	a := x.vget(rn(insn))
	ev := x.vget(rmr)
	e := ev.lane(idx, size)
	op := map[uint32]uint32{2: 8, 6: 10, 10: 12}[opcode]
	x.longMul(insn, op, size, u, func(i uint) (uint64, uint64) {
		base := uint(0)
		if q {
			base = 8 / size
		}
		return a.lane(base+i, size), e
	})
	return stepNext
}

// longMul computes 8/size lanes of twice the width: opcode 8 accumulates,
// 10 subtracts from the accumulator, 12 just multiplies.
func (x *interp) longMul(insn uint32, opcode uint32, size uint, u bool, ops func(i uint) (uint64, uint64)) {
	d := rd(insn)
	acc := x.vget(d)
	var r vec
	w := 2 * size
	for i := uint(0); i < 8/size; i++ {
		p, q := ops(i)
		var prod uint64
		if u {
			prod = p * q
		} else {
			prod = uint64(sx(p, size) * sx(q, size))
		}
		switch opcode {
		case 8:
			prod += acc.lane(i, w)
		case 10:
			prod = acc.lane(i, w) - prod
		}
		r.setLane(i, w, prod&ones(w*8))
	}
	x.vput(d, r, true)
}

// fcvtPrecision implements FCVT between half, single and double precision,
// with the default FPCR (round to nearest even, IEEE half precision).
func (x *interp) fcvtPrecision(insn uint32) stepResult {
	src, dst := field(insn, 22, 2), field(insn, 15, 2)
	if src == dst || src == 2 || dst == 2 || x.c.FPCR != 0 {
		return stepUnsupported
	}
	n, d := rn(insn), rd(insn)
	raw := x.c.V[n][0]
	var f float64
	switch src {
	case 0:
		f = float64(math.Float32frombits(uint32(raw)))
	case 1:
		f = math.Float64frombits(raw)
	case 3:
		f = f16to64(uint16(raw))
	}
	var out uint64
	switch dst {
	case 0: // from double: the host's rounding; from half: exact
		out = uint64(math.Float32bits(float32(f)))
	case 1:
		out = math.Float64bits(f)
	case 3:
		if f != f {
			out = uint64(nanTo16(raw, src == 1))
		} else {
			out = uint64(f64to16(f))
		}
	}
	x.c.V[d] = [2]uint64{out, 0}
	return stepNext
}

func f16to64(h uint16) float64 {
	sign := 1.0
	if h&0x8000 != 0 {
		sign = -1
	}
	exp, frac := int(h>>10&0x1f), float64(h&0x3ff)
	switch exp {
	case 0:
		return sign * math.Ldexp(frac, -24)
	case 31:
		if frac == 0 {
			return math.Inf(int(sign))
		}
		// Quietened NaN with the payload moved to the top.
		bits64 := uint64(h&0x8000)<<48 | 0x7ff8000000000000 | uint64(h&0x1ff)<<42
		return math.Float64frombits(bits64)
	}
	return sign * math.Ldexp(1024+frac, exp-25)
}

// nanTo16 converts a single or double NaN to half precision, quietened, with
// the top payload bits kept.
func nanTo16(raw uint64, dbl bool) uint16 {
	if dbl {
		return uint16(raw>>48&0x8000) | 0x7e00 | uint16(raw>>42&0x1ff)
	}
	return uint16(raw>>16&0x8000) | 0x7e00 | uint16(raw>>13&0x1ff)
}

// f64to16 rounds f to half precision, to nearest with ties to even.
func f64to16(f float64) uint16 {
	b := math.Float64bits(f)
	sign := uint16(b >> 48 & 0x8000)
	a := math.Abs(f)
	if math.IsInf(f, 0) {
		return sign | 0x7c00
	}
	if a == 0 {
		return sign
	}
	// Scale to units of the smallest subnormal (2^-24), then round to an
	// integer number of units at the exponent's granularity.
	exp := math.Ilogb(a)
	if exp < -14 {
		exp = -14
	}
	ulp := math.Ldexp(1, exp-10)
	m := math.RoundToEven(a / ulp) // integer, exact divide by power of two
	if m >= 2048 {
		m /= 2
		exp++
	}
	if exp > 15 {
		return sign | 0x7c00
	}
	if m < 1024 { // subnormal
		return sign | uint16(m)
	}
	return sign | uint16(exp+15)<<10 | uint16(m-1024)
}

// fpNaNs returns the result ARM's FPProcessNaNs gives when a or b is a NaN:
// the first signalling NaN, quietened, else the first quiet NaN.
func fpNaNs(a, b uint64, dbl bool) (uint64, bool) {
	expMask, quiet := uint64(0x7f800000), uint64(1)<<22
	fracMask := uint64(1)<<23 - 1
	if dbl {
		expMask, quiet, fracMask = 0x7ff0000000000000, 1<<51, 1<<52-1
	}
	isNaN := func(v uint64) bool { return v&expMask == expMask && v&fracMask != 0 }
	isSNaN := func(v uint64) bool { return isNaN(v) && v&quiet == 0 }
	switch {
	case isSNaN(a):
		return a | quiet, true
	case isSNaN(b):
		return b | quiet, true
	case isNaN(a):
		return a, true
	case isNaN(b):
		return b, true
	}
	return 0, false
}
