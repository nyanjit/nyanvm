package bt

import (
	"sync/atomic"
	"unsafe"
)

// The interpreter's SIMD data movement and LSE atomics: the instruction
// families the decline log (NYANVM_INTERPLOG) ranked highest in shell
// workloads. SIMD arithmetic stays with the compiled tiers.

// simdModImm implements MOVI, MVNI, ORR, BIC (vector, immediate) and FMOV
// (vector, immediate).
func (x *interp) simdModImm(insn uint32) stepResult {
	q, op := field(insn, 30, 1) != 0, field(insn, 29, 1)
	cmode := field(insn, 12, 4)
	if field(insn, 11, 1) != 0 || cmode == 15 && op == 1 && !q {
		return stepUnsupported
	}
	imm, ok := advSIMDExpandImm(op, cmode, field(insn, 16, 3)<<5|field(insn, 5, 5))
	if !ok {
		return stepUnsupported
	}
	logical := cmode < 12 && cmode&1 == 1
	if op == 1 && cmode != 14 && cmode != 15 {
		imm = ^imm
	}
	d := rd(insn)
	v := [2]uint64{imm, imm}
	if logical {
		v = x.c.V[d]
		if op == 0 {
			v[0], v[1] = v[0]|imm, v[1]|imm
		} else {
			v[0], v[1] = v[0]&imm, v[1]&imm
		}
	}
	if !q {
		v[1] = 0
	}
	x.c.V[d] = v
	return stepNext
}

// vlane reads lane i of size bytes of V[n] (little-endian lanes).
func (x *interp) vlane(n int, i, size uint) uint64 {
	p := unsafe.Pointer(&x.c.V[n])
	return load(unsafe.Add(p, i*size), uint64(size))
}

func (x *interp) setVlane(n int, i, size uint, v uint64) {
	p := unsafe.Pointer(&x.c.V[n])
	store(unsafe.Add(p, i*size), uint64(size), v)
}

// simdCopy implements DUP (element, general), INS (element, general),
// UMOV and SMOV.
func (x *interp) simdCopy(insn uint32) stepResult {
	q, op := field(insn, 30, 1) != 0, field(insn, 29, 1)
	imm5, imm4 := field(insn, 16, 5), field(insn, 11, 4)
	if imm5&0xf == 0 {
		return stepUnsupported
	}
	var size uint
	for size = 1; imm5&uint32(size) == 0; size <<= 1 {
	}
	index := uint(imm5) >> (bitsLen(size) + 1)
	n, d := rn(insn), rd(insn)
	switch {
	case op == 0 && imm4 == 0, op == 0 && imm4 == 1: // DUP (element), DUP (general)
		if size == 8 && !q {
			return stepUnsupported
		}
		var e uint64
		if imm4 == 0 {
			e = x.vlane(n, index, size)
		} else {
			e = x.r(n)
		}
		var v [2]uint64
		x.c.V[d] = v
		for i := uint(0); i < 16/size; i++ {
			x.setVlane(d, i, size, e)
		}
		if !q {
			x.c.V[d][1] = 0
		}
	case op == 0 && imm4 == 3: // INS (general)
		x.setVlane(d, index, size, x.r(n))
	case op == 0 && (imm4 == 5 || imm4 == 7): // SMOV, UMOV
		e := x.vlane(n, index, size)
		if imm4 == 7 { // UMOV: Wd for 1-4 bytes (Q=0), Xd for 8 (Q=1)
			if q != (size == 8) {
				return stepUnsupported
			}
			x.set(d, e, q)
		} else { // SMOV: Q selects Xd
			if size >= 8 || size == 4 && !q {
				return stepUnsupported
			}
			x.set(d, signExtend(e, uint64(size)), q)
		}
	case op == 1: // INS (element)
		if !q {
			return stepUnsupported
		}
		src := uint(imm4) >> bitsLen(size)
		x.setVlane(d, index, size, x.vlane(n, src, size))
	default:
		return stepUnsupported
	}
	return stepNext
}

// bitsLen is log2 of a power of two.
func bitsLen(size uint) uint {
	n := uint(0)
	for size > 1 {
		size >>= 1
		n++
	}
	return n
}

// ldstMult implements LD1 and ST1 (multiple structures) of one to four
// registers, with no offset or post-index: with one element per structure
// they are contiguous copies of the registers' bytes.
func (x *interp) ldstMult(insn uint32) stepResult {
	q, isLoad := field(insn, 30, 1) != 0, field(insn, 22, 1) != 0
	post := field(insn, 23, 1) != 0
	var regs int
	switch field(insn, 12, 4) {
	case 7:
		regs = 1
	case 10:
		regs = 2
	case 6:
		regs = 3
	case 2:
		regs = 4
	default:
		return stepUnsupported // LD2, LD3, LD4 and their stores
	}
	if !post && field(insn, 16, 5) != 0 {
		return stepUnsupported
	}
	per := uint64(8)
	if q {
		per = 16
	}
	n, t := rn(insn), rd(insn)
	addr := x.rsp(n)
	total := per * uint64(regs)
	p, ok := x.access(addr, total, !isLoad)
	if !ok {
		return stepExit
	}
	for i := 0; i < regs; i++ {
		r := (t + i) % 32
		e := unsafe.Add(p, uint64(i)*per)
		if isLoad {
			v := [2]uint64{*(*uint64)(e), 0}
			if q {
				v[1] = *(*uint64)(unsafe.Add(e, 8))
			}
			x.c.V[r] = v
		} else {
			*(*uint64)(e) = x.c.V[r][0]
			if q {
				*(*uint64)(unsafe.Add(e, 8)) = x.c.V[r][1]
			}
		}
	}
	if post {
		if m := rm(insn); m == 31 {
			x.c.X[n] = addr + total
		} else {
			x.c.X[n] = addr + x.r(m)
		}
	}
	return stepNext
}

// lseAtomic implements LDADD, LDCLR, LDEOR, LDSET and SWP (with their
// acquire/release variants, which Go's sequentially consistent atomics
// satisfy) on 32- and 64-bit words.
func (x *interp) lseAtomic(insn uint32) stepResult {
	size, o3, opc := field(insn, 30, 2), field(insn, 15, 1), field(insn, 12, 3)
	if size < 2 || o3 == 1 && opc != 0 || o3 == 0 && opc > 3 {
		return stepUnsupported // bytes, halfwords, LD[SU]{MAX,MIN}, LDAPR
	}
	bytes := uint64(1) << size
	s, n, t := rm(insn), rn(insn), rd(insn)
	addr := x.rsp(n)
	if addr&(bytes-1) != 0 {
		return stepUnsupported
	}
	p, ok := x.access(addr, bytes, true)
	if !ok {
		return stepExit
	}
	v := x.r(s)
	var old uint64
	if bytes == 4 {
		w, v32 := (*uint32)(p), uint32(v)
		switch {
		case o3 == 1:
			old = uint64(atomic.SwapUint32(w, v32))
		case opc == 0:
			old = uint64(atomic.AddUint32(w, v32) - v32)
		case opc == 1:
			old = uint64(atomic.AndUint32(w, ^v32))
		case opc == 2:
			for {
				o := atomic.LoadUint32(w)
				if atomic.CompareAndSwapUint32(w, o, o^v32) {
					old = uint64(o)
					break
				}
			}
		case opc == 3:
			old = uint64(atomic.OrUint32(w, v32))
		}
	} else {
		w := (*uint64)(p)
		switch {
		case o3 == 1:
			old = atomic.SwapUint64(w, v)
		case opc == 0:
			old = atomic.AddUint64(w, v) - v
		case opc == 1:
			old = atomic.AndUint64(w, ^v)
		case opc == 2:
			for {
				o := atomic.LoadUint64(w)
				if atomic.CompareAndSwapUint64(w, o, o^v) {
					old = o
					break
				}
			}
		case opc == 3:
			old = atomic.OrUint64(w, v)
		}
	}
	x.set(t, old, true)
	return stepNext
}

// cas implements CAS, CASA, CASL and CASAL on 32- and 64-bit words: Xs is
// compared with memory, Xt stored if they are equal, and Xs receives the
// old value.
func (x *interp) cas(insn uint32) stepResult {
	size := field(insn, 30, 2)
	if size < 2 {
		return stepUnsupported
	}
	bytes := uint64(1) << size
	s, n, t := rm(insn), rn(insn), rd(insn)
	addr := x.rsp(n)
	if addr&(bytes-1) != 0 {
		return stepUnsupported
	}
	p, ok := x.access(addr, bytes, true)
	if !ok {
		return stepExit
	}
	expect, repl := x.r(s), x.r(t)
	var old uint64
	if bytes == 4 {
		w := (*uint32)(p)
		for {
			o := atomic.LoadUint32(w)
			if o != uint32(expect) || atomic.CompareAndSwapUint32(w, o, uint32(repl)) {
				old = uint64(o)
				break
			}
		}
	} else {
		w := (*uint64)(p)
		for {
			o := atomic.LoadUint64(w)
			if o != expect || atomic.CompareAndSwapUint64(w, o, repl) {
				old = o
				break
			}
		}
	}
	x.set(s, old, true)
	return stepNext
}
