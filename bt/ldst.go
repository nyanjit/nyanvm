package bt

import "github.com/nyanjit/nyanjit/ir"

// onePage reports whether an access of size bytes at SP+off stays within one
// page: Linux enforces 16-byte stack pointer alignment (SCTLR_EL1.SA0), so an
// access of at most 16 bytes at an offset that is a multiple of its size is
// naturally aligned.
func onePage(base int, off int64, known bool, size uint) bool {
	return size == 1 || (base == SP && known && size <= 16 && off%int64(size) == 0)
}

// load checks and reads size bytes (1, 2, 4, 8), zero-extended to 64 bits.
func (k *blk) load(addr Value, size uint) Value {
	k.check(addr, size, false)
	return k.loadRaw(addr, size)
}

func (k *blk) loadRaw(addr Value, size uint) Value { return k.loadHost(k.host(addr), size) }

// loadHost is loadRaw at host address h.
func (k *blk) loadHost(h Value, size uint) Value {
	var v Value
	switch size {
	case 1:
		v = k.b.Load8(h)
	case 2:
		v = k.b.Load16(h)
	case 4:
		v = k.b.Load32(h)
	default:
		v = k.b.Load64(h)
		k.guarded()
		return v
	}
	k.guarded()
	return k.markClean(k.wide(v))
}

// wide zero-extends a narrow value to 64 bits; values of 32 bits or fewer
// are then known to be clean.
func (k *blk) wide(v Value) Value {
	if v.Bits() == 64 {
		return v
	}
	return k.markClean(k.b.CastUnsigned(v, 64))
}

func (k *blk) store(addr, v Value, size uint) {
	k.check(addr, size, true)
	k.storeRaw(addr, v, size)
}

func (k *blk) storeRaw(addr, v Value, size uint) { k.storeHost(k.host(addr), v, size) }

// storeHost is storeRaw at host address h.
func (k *blk) storeHost(h, v Value, size uint) {
	switch size {
	case 1:
		k.b.Store8(h, v)
	case 2:
		k.b.Store16(h, v)
	case 4:
		k.b.Store32(h, v)
	default:
		k.b.Store64(h, v)
	}
	k.guarded()
}

// vaddr returns the CPU address of the low half of V[n].
func (k *blk) vaddr(n int) Value { return k.cpuAddr(offV + 16*uint64(n)) }

// loadV loads a SIMD&FP register of size bytes (1..16), zeroing the rest.
// The caller has checked the access.
func (k *blk) loadV(addr Value, n int, size uint) { k.loadVHost(k.host(addr), n, size) }

// loadVHost is loadV at host address h.
func (k *blk) loadVHost(h Value, n int, size uint) {
	if size == 16 {
		v := k.b.VLoad(v2x64, h)
		k.guarded()
		k.setVreg(n, v)
		return
	}
	k.fset(n, k.loadHost(h, size))
}

// storeV stores a SIMD&FP register; the caller has checked the access.
func (k *blk) storeV(addr Value, n int, size uint) { k.storeVHost(k.host(addr), n, size) }

// storeVHost is storeV at host address h.
func (k *blk) storeVHost(h Value, n int, size uint) {
	if size == 16 {
		k.b.VStore(h, k.vreg(n))
		k.guarded()
		return
	}
	k.storeHost(h, k.vlane(n, 0), size)
}

// ldst translates loads and stores.
func (k *blk) ldst(insn uint32) bool {
	switch {
	case insn&0xbfbf0000 == 0x0c000000, insn&0xbfa00000 == 0x0c800000:
		return k.simdLdStMulti(insn)
	case insn&0xbf9f0000 == 0x0d000000, insn&0xbf800000 == 0x0d800000:
		return k.simdLdStSingle(insn)
	case insn&0x3b000000 == 0x18000000:
		return k.ldrLiteral(insn)
	case insn&0x3f000000 == 0x08000000:
		return k.exclusive(insn)
	case insn&0x3a000000 == 0x28000000:
		return k.pair(insn)
	case insn&0x3b000000 == 0x39000000:
		return k.single(insn, true)
	case insn&0x3b200000 == 0x38000000:
		return k.single(insn, false)
	case insn&0x3b200c00 == 0x38200800:
		return k.single(insn, false)
	case insn&0x3f200c00 == 0x38200000:
		return k.atomicOp(insn)
	}
	return false
}

// atomicOp handles the LSE atomic memory operations (LDADD, LDCLR, LDEOR,
// LDSET, SWP and their acquire/release forms) and LDAPR. nyanjit's atomics
// are sequentially consistent, which satisfies every ordering variant.
func (k *blk) atomicOp(insn uint32) bool {
	b := k.b
	bytes := uint(1) << field(insn, 30, 2)
	w := uint8(bytes * 8)
	o3, opc := field(insn, 15, 1), field(insn, 12, 3)
	s, n, t := rm(insn), rn(insn), rd(insn)
	addr := k.xsp(n)
	if o3 == 1 && opc == 4 { // LDAPR
		if field(insn, 23, 2) != 2 || s != 31 {
			return false
		}
		k.checkAtomic(addr, bytes, false)
		k.setX(t, k.wide(b.AtomicLoad(k.host(addr), w)), true)
		return true
	}
	v := k.x(s)
	if w < 64 {
		v = b.CastUnsigned(v, w)
	}
	var old Value
	switch {
	case o3 == 1 && opc == 0: // SWP
		k.checkAtomic(addr, bytes, true)
		old = b.AtomicSwap(k.host(addr), v)
	case o3 == 0 && opc == 0: // LDADD
		k.checkAtomic(addr, bytes, true)
		old = b.AtomicAdd(k.host(addr), v)
	case o3 == 0 && opc == 1: // LDCLR: mem &^= Xs
		k.checkAtomic(addr, bytes, true)
		old = b.AtomicAnd(k.host(addr), b.Xor(v, b.CastUnsigned(k.b.Const(^uint64(0)), w)))
	case o3 == 0 && opc == 2: // LDEOR
		k.checkAtomic(addr, bytes, true)
		old = b.AtomicXor(k.host(addr), v)
	case o3 == 0 && opc == 3: // LDSET
		k.checkAtomic(addr, bytes, true)
		old = b.AtomicOr(k.host(addr), v)
	default: // LDSMAX, LDSMIN, LDUMAX, LDUMIN
		return false
	}
	k.setX(t, k.wide(old), true)
	return true
}

func (k *blk) ldrLiteral(insn uint32) bool {
	addr := k.lit(k.pc + uint64(sext(field(insn, 5, 19), 19)<<2))
	t := rd(insn)
	opc := field(insn, 30, 2)
	if field(insn, 26, 1) != 0 {
		size := map[uint32]uint{0: 4, 1: 8, 2: 16}[opc]
		if size == 0 {
			return false
		}
		k.check(addr, size, false)
		k.loadV(addr, t, size)
		return true
	}
	switch opc {
	case 0:
		k.setX(t, k.load(addr, 4), true)
	case 1:
		k.setX(t, k.load(addr, 8), true)
	case 2:
		k.setX(t, k.b.SignExtend(k.load(addr, 4), 32), true)
	case 3: // PRFM
	}
	return true
}

// single handles LDR/STR and friends: unsigned offset (uimm), unscaled,
// pre/post-index and register offset.
func (k *blk) single(insn uint32, uimm bool) bool {
	b := k.b
	size := field(insn, 30, 2)
	vec := field(insn, 26, 1) != 0
	opc := field(insn, 22, 2)
	n, t := rn(insn), rd(insn)

	// Access size and kind.
	var bytes uint
	isLoad, signed, to64 := false, false, true
	if vec {
		bytes = 1 << size
		if opc&2 != 0 {
			if size != 0 {
				return false
			}
			bytes = 16
		}
		isLoad = opc&1 != 0
	} else {
		bytes = 1 << size
		switch opc {
		case 0:
		case 1:
			isLoad = true
		case 2:
			if size == 3 {
				return uimm || field(insn, 21, 1) != 0 || field(insn, 10, 2) == 0 // PRFM, PRFUM: no-op
			}
			isLoad, signed = true, true
		case 3:
			if size >= 2 {
				return false
			}
			isLoad, signed, to64 = true, true, false
		}
	}

	base := k.xsp(n)
	var addr Value
	writeback, post := false, false
	off, offKnown := int64(0), true // the offset from base, when constant
	switch {
	case uimm:
		off = int64(field(insn, 10, 12)) * int64(bytes)
		addr = b.Add(base, k.lit(uint64(off)))
	case field(insn, 21, 1) != 0: // register offset
		option := field(insn, 13, 3)
		if option&2 == 0 {
			return false
		}
		var shift uint8
		if field(insn, 12, 1) != 0 {
			shift = uint8(len64(bytes))
		}
		addr = b.Add(base, k.extended(k.x(rm(insn)), option, shift))
		offKnown = false
	default:
		imm := uint64(sext(field(insn, 12, 9), 9))
		off = int64(imm)
		switch field(insn, 10, 2) {
		case 0, 2: // unscaled; unprivileged behaves the same at EL0
			addr = b.Add(base, k.lit(imm))
		case 1: // post-index
			addr = base
			off = 0
			writeback, post = true, true
			_ = post
			defer k.setXSP(n, b.Add(base, k.lit(imm)), true)
		case 3: // pre-index
			addr = b.Add(base, k.lit(imm))
			writeback = true
			defer k.setXSP(n, addr, true)
		}
	}
	_ = writeback

	k.checkAt(addr, bytes, !isLoad, onePage(n, off, offKnown, bytes))
	if vec {
		if isLoad {
			k.loadV(addr, t, bytes)
		} else {
			k.storeV(addr, t, bytes)
		}
		return true
	}
	if !isLoad {
		k.storeRaw(addr, k.x(t), bytes)
		return true
	}
	v := k.loadRaw(addr, bytes)
	if signed && bytes < 8 {
		v = b.SignExtend(v, uint8(bytes*8))
		if !to64 {
			v = k.trunc32(v)
		}
	}
	k.setX(t, v, true)
	return true
}

func len64(bytes uint) uint {
	switch bytes {
	case 2:
		return 1
	case 4:
		return 2
	case 8:
		return 3
	case 16:
		return 4
	}
	return 0
}

// pair handles LDP/STP/LDPSW/LDNP/STNP.
func (k *blk) pair(insn uint32) bool {
	b := k.b
	opc := field(insn, 30, 2)
	vec := field(insn, 26, 1) != 0
	mode := field(insn, 23, 2)
	isLoad := field(insn, 22, 1) != 0
	n, t, t2 := rn(insn), rd(insn), int(field(insn, 10, 5))
	var bytes uint
	signed := false
	if vec {
		switch opc {
		case 0:
			bytes = 4
		case 1:
			bytes = 8
		case 2:
			bytes = 16
		default:
			return false
		}
	} else {
		switch opc {
		case 0:
			bytes = 4
		case 1:
			if !isLoad {
				return false // STGP
			}
			bytes, signed = 4, true
		case 2:
			bytes = 8
		default:
			return false
		}
	}
	imm := uint64(sext(field(insn, 15, 7), 7)) * uint64(bytes)
	base := k.xsp(n)
	var addr Value
	off := int64(imm)
	switch mode {
	case 0, 2: // no-allocate, signed offset
		addr = b.Add(base, k.lit(imm))
	case 1: // post-index
		off = 0
		addr = base
		defer k.setXSP(n, b.Add(base, k.lit(imm)), true)
	case 3: // pre-index
		addr = b.Add(base, k.lit(imm))
		defer k.setXSP(n, addr, true)
	}
	k.checkAt(addr, 2*bytes, !isLoad, onePage(n, off, true, 2*bytes))
	// The second element's host address. With hardware checks it is the
	// first's plus the element size: an access that runs off the end of
	// the window lands in the guard after it and faults with the address
	// the guest would see. The table check covers the masked addresses.
	h := k.host(addr)
	var h2 Value
	if k.guard != nil {
		h2 = b.Add(h, k.lit(uint64(bytes)))
	} else {
		h2 = k.host(b.Add(addr, k.lit(uint64(bytes))))
	}
	if vec {
		if isLoad {
			k.loadVHost(h, t, bytes)
			k.loadVHost(h2, t2, bytes)
		} else {
			k.storeVHost(h, t, bytes)
			k.storeVHost(h2, t2, bytes)
		}
		return true
	}
	if !isLoad {
		k.storeHost(h, k.x(t), bytes)
		k.storeHost(h2, k.x(t2), bytes)
		return true
	}
	v1, v2 := k.loadHost(h, bytes), k.loadHost(h2, bytes)
	if signed {
		v1, v2 = b.SignExtend(v1, 32), b.SignExtend(v2, 32)
	}
	k.setX(t, v1, true)
	k.setX(t2, v2, true)
	return true
}

// exclusive handles LDXR/STXR/LDAXR/STLXR, LDAR/STLR and their byte and
// halfword forms. Exclusives are emulated with a compare-and-swap against
// the value the load-exclusive saw.
func (k *blk) exclusive(insn uint32) bool {
	b := k.b
	size := field(insn, 30, 2)
	o2, l, o1, o0 := field(insn, 23, 1), field(insn, 22, 1), field(insn, 21, 1), field(insn, 15, 1)
	bytes := uint(1) << size
	n, t, s := rn(insn), rd(insn), rm(insn)
	if o1 != 0 {
		if o2 == 1 && field(insn, 10, 5) == 31 { // CAS, CASA, CASL, CASAL
			return k.cas(insn)
		}
		return false // LDXP/STXP, CASP
	}
	addr := k.xsp(n)
	k.checkAtomic(addr, bytes, l == 0)
	switch {
	case o2 == 1 && l == 1: // LDAR, LDLAR (o0=0)
		v := b.AtomicLoad(k.host(addr), uint8(bytes*8))
		k.setX(t, k.wide(v), true)
		return true
	case o2 == 1 && l == 0: // STLR, STLLR
		k.atomicStore(addr, k.x(t), bytes)
		return true
	case o2 == 0 && l == 1: // LDXR, LDAXR
		v := k.loadRaw(addr, bytes)
		if o0 != 0 {
			b.Fence()
		}
		b.Store64(k.cpuAddr(offExclA), addr)
		b.Store64(k.cpuAddr(offExclV), v)
		k.setX(t, v, true)
		return true
	case o2 == 0 && l == 0: // STXR, STLXR: ends the block
		ea := b.Load64(k.cpuAddr(offExclA))
		ev := b.Load64(k.cpuAddr(offExclV))
		w := uint8(bytes * 8)
		newv := k.x(t)
		k.flushAll()
		b.Store64(k.cpuAddr(offExclA), k.lit(^uint64(0)))
		next := k.lit(k.pc + 4)
		slot := offX + 8*uint64(s)
		fail := b.NewLabel()
		b.Branch(b.Compare(ea, ir.BranchNotEqual, addr), fail)
		expect, repl := ev, newv
		if w < 64 {
			expect, repl = b.CastUnsigned(ev, w), b.CastUnsigned(newv, w)
		}
		old := k.wide(b.AtomicCompareSwap(k.host(addr), expect, repl))
		if w < 64 {
			old = b.And(old, k.lit(ones(uint(w))))
		}
		if s != 31 {
			b.Store64(k.cpuAddr(slot), b.CastUnsigned(b.CompareValue(old, ir.BranchNotEqual, ev), 64))
		}
		k.exitWith(ExitNone, next)
		b.Bind(fail)
		if s != 31 {
			b.Store64(k.cpuAddr(slot), k.lit(1))
		}
		k.exitWith(ExitNone, next)
		k.ended = true
		return true
	}
	return false
}

// cas: compare Xs with memory, store Xt if equal; Xs receives the old value.
func (k *blk) cas(insn uint32) bool {
	b := k.b
	bytes := uint(1) << field(insn, 30, 2)
	w := uint8(bytes * 8)
	s, n, t := rm(insn), rn(insn), rd(insn)
	addr := k.xsp(n)
	k.checkAtomic(addr, bytes, true)
	expect, repl := k.x(s), k.x(t)
	if w < 64 {
		expect, repl = b.CastUnsigned(expect, w), b.CastUnsigned(repl, w)
	}
	old := b.AtomicCompareSwap(k.host(addr), expect, repl)
	k.setX(s, k.wide(old), true)
	return true
}

func (k *blk) atomicStore(addr, v Value, bytes uint) {
	b := k.b
	if bytes < 8 {
		v = b.CastUnsigned(v, uint8(bytes*8))
	}
	b.AtomicStore(k.host(addr), v)
}
