package bt

import (
	"github.com/nyanjit/nyanjit/ir"

	"github.com/nyanjit/nyanvm/mm"
)

// flag state kinds
const (
	flagsInCPU  = iota // CPU.NZCV holds the flags
	flagsPacked        // packed holds them (NZCV in bits 31:28)
	flagsSub           // flags of a - b (CMP/SUBS), not computed yet
	flagsAdd           // flags of a + b (CMN/ADDS)
	flagsLogic         // flags of a logical result: N, Z from res, C = V = 0
	flagsInVar         // the region's flags Var holds them
	flagsCond          // CCMP/CCMN: cond on prev ? the compare's flags : imm
)

type flags struct {
	kind   int
	is64   bool
	a, b   Value  // operands (sub/add), zero-extended to 64 bits
	bImm   uint64 // b's value when it is a small constant
	bIsImm bool
	res    Value // result, zero-extended to 64 bits
	packed Value
	dirty  bool

	// flagsCond: the flags before the conditional compare, its condition,
	// the compare's kind (flagsSub or flagsAdd, on a, b and res) and the
	// NZCV it sets when the condition fails.
	prev    *flags
	cond    uint32
	cmpKind int
	imm     uint64
}

// blk is the state of one block under translation.
type blk struct {
	b        *irb
	cpu, mem Value
	regs     [32]Value
	have     [32]bool
	dirty    [32]bool
	vcache   [32]Value // SIMD&FP registers (two 64-bit lanes)
	vhave    [32]bool
	vdirty   [32]bool
	fl       flags
	pc       uint64 // address of the instruction being translated
	ended    bool   // the last instruction ended the block (returned on every path)

	fetch Fetch      // reads guest code, for look-ahead
	deps  []codeWord // guest code read by look-ahead, which the translation depends on
	rg    *region    // non-nil when translating a region
	chain bool       // exits chain through the jump table (second tier)

	clean  map[Value]bool // values known to have their upper 32 bits clear
	consts [8]litConst    // the latest literals made by lit (a ring)
	nconst int

	perm     Value // permission table base, loaded on first use
	havePerm bool
	colds    []func() // fault paths, emitted after the block body

	// guard is the fault path of the current instruction's accesses when
	// the hardware checks them (hwFaults): checkAt prepares it, and each
	// access names it (guarded). Reset per instruction.
	guard     *guard
	softCheck bool // the instruction's accesses are atomics: check in software
}

// newBlk starts a function on b: an unbound Builder for passes that are not
// compiled, or one bound to the translator's target.
func newBlk(b *irb) *blk {
	k := &blk{b: b, clean: map[Value]bool{}}
	k.cpu = k.b.ParamBits(64)
	k.mem = k.b.ParamBits(64)
	return k
}

func (k *blk) lit(v uint64) Value {
	l := k.b.Literal(v)
	k.consts[k.nconst%len(k.consts)] = litConst{l, v}
	k.nconst++
	return l
}

// litConst is a literal and its value.
type litConst struct {
	v Value
	c uint64
}

// constOf returns v's value when v is one of the latest literals made by
// lit. The callers that use it (immediate operands, branch targets) look a
// literal up right after making it, so a short ring suffices; a miss only
// costs a less specialized translation.
func (k *blk) constOf(v Value) (uint64, bool) {
	for i := range min(k.nconst, len(k.consts)) {
		if k.consts[i].v == v {
			return k.consts[i].c, true
		}
	}
	return 0, false
}

func (k *blk) cst(v uint64) Value { return k.b.Const(v) }

func (k *blk) cpuAddr(off uint64) Value {
	if off == 0 {
		return k.cpu
	}
	return k.b.Add(k.cpu, k.lit(off))
}

// slot reads register slot r (31 = SP).
func (k *blk) slot(r int) Value {
	if !k.have[r] {
		if v, ok := k.regionVarValue(r); ok {
			k.regs[r] = v
		} else {
			k.regs[r] = k.b.Load64(k.cpuAddr(offX + 8*uint64(r)))
		}
		k.have[r] = true
		if k.rg != nil {
			k.rg.used.read[r] = true
		}
	}
	return k.regs[r]
}

func (k *blk) setSlot(r int, v Value) {
	k.regs[r] = v
	k.have[r] = true
	k.dirty[r] = true
	if k.rg != nil {
		k.rg.used.written[r] = true
	}
}

// x reads Xr with 31 = XZR.
func (k *blk) x(r int) Value {
	if r == 31 {
		return k.lit(0)
	}
	return k.slot(r)
}

// xsp reads Xr with 31 = SP.
func (k *blk) xsp(r int) Value { return k.slot(r) }

// rd reads a register operand of the given width (31 = ZR), zero-extended.
func (k *blk) rd(r int, is64 bool) Value {
	v := k.x(r)
	if !is64 && r != 31 {
		v = k.trunc32(v)
	}
	return v
}

// rdsp reads a register operand where 31 is SP.
func (k *blk) rdsp(r int, is64 bool) Value {
	v := k.xsp(r)
	if !is64 {
		v = k.trunc32(v)
	}
	return v
}

// setX writes Xr with 31 = XZR (discarded). 32-bit results are zero-extended.
func (k *blk) setX(r int, v Value, is64 bool) {
	if r == 31 {
		return
	}
	if !is64 {
		v = k.trunc32(v)
	}
	k.setSlot(r, v)
}

// setXSP writes Xr with 31 = SP.
func (k *blk) setXSP(r int, v Value, is64 bool) {
	if !is64 {
		v = k.trunc32(v)
	}
	k.setSlot(r, v)
}

// trunc32 clears the upper 32 bits, unless v is known to have them clear.
func (k *blk) trunc32(v Value) Value {
	if k.clean[v] {
		return v
	}
	r := k.b.And(v, k.lit(0xffffffff))
	k.clean[r] = true
	return r
}

// markClean records that v has its upper 32 bits clear.
func (k *blk) markClean(v Value) Value {
	k.clean[v] = true
	return v
}

// host turns a guest address into a host address inside the window.
func (k *blk) host(addr Value) Value {
	return k.b.Add(k.mem, k.b.And(addr, k.lit(mm.Mask)))
}

// writeback stores every changed register and the flags.
func (k *blk) writeback() { k.writebackTo() }

// writebackTo stores every changed register, and the flags unless they are
// dead at all of the given successors (none given: they are live).
func (k *blk) writebackTo(succs ...uint64) {
	k.vflush()
	for r := 0; r < 32; r++ {
		if k.dirty[r] {
			k.b.Store64(k.cpuAddr(offX+8*uint64(r)), k.regs[r])
		}
	}
	if k.fl.dirty && (len(succs) == 0 || !k.flagsDeadAfter(succs...)) {
		k.b.Store64(k.cpuAddr(offNZCV), k.packedFlags())
	}
}

// exitWith ends the block with a reason and next PC; the caller has written
// back. A plain transfer chains to the translation of next when the jump
// table has one and the chain budget allows, and returns to Go otherwise.
func (k *blk) exitWith(reason uint64, next Value) {
	b := k.b
	if reason != ExitNone {
		b.Store64(k.cpuAddr(offExit), k.lit(reason))
		b.Return(next)
		return
	}
	if !k.chain {
		b.Return(next)
		return
	}
	miss := b.NewLabel()
	tab := b.Load64(k.cpuAddr(offJmpT))
	var slot Value
	if c, ok := k.constOf(next); ok {
		slot = b.Add(tab, k.lit(uint64(tableIndex(c))*8))
	} else {
		slot = b.Add(tab, b.ShiftLeft(b.And(b.ShiftRight(next, 2), k.lit(jumpTableSize-1)), 4))
	}
	b.Branch(b.Compare(b.Load64(slot), ir.BranchNotEqual, next), miss)
	left := b.Sub(b.Load64(k.cpuAddr(offChain)), b.Const(1))
	b.Store64(k.cpuAddr(offChain), left)
	b.Branch(b.CompareImmediate(left, ir.BranchLessEqual, 0), miss)
	b.TailCallC(b.Load64(b.Add(slot, k.lit(8))), k.cpu, k.mem)
	b.Bind(miss)
	b.Return(next)
}

func (k *blk) exitInsn(reason uint64, insn uint32, pc uint64) {
	k.flushAll()
	k.b.Store64(k.cpuAddr(offInsn), k.lit(uint64(insn)))
	k.exitWith(reason, k.lit(pc))
}

// ---- flags ----

func (k *blk) setFlags(f flags) {
	f.dirty = true
	k.fl = f
	if k.rg != nil {
		k.rg.used.flagsWritten = true
	}
}

func (k *blk) setFlagsSub(a, b, res Value, is64 bool) {
	k.setFlags(flags{kind: flagsSub, is64: is64, a: a, b: b, res: res})
}

func (k *blk) setFlagsAdd(a, b, res Value, is64 bool) {
	k.setFlags(flags{kind: flagsAdd, is64: is64, a: a, b: b, res: res})
}

func (k *blk) setFlagsLogic(res Value, is64 bool) {
	k.setFlags(flags{kind: flagsLogic, is64: is64, res: res})
}

func (k *blk) setFlagsPacked(p Value) {
	k.setFlags(flags{kind: flagsPacked, packed: p})
}

func (k *blk) bit(v Value, n uint8) Value {
	return k.b.And(k.b.ShiftRight(v, n), k.lit(1))
}

// nzcv packs four 0/1 values.
func (k *blk) nzcv(n, z, c, v Value) Value {
	b := k.b
	return b.Or(b.Or(b.ShiftLeft(n, 31), b.ShiftLeft(z, 30)), b.Or(b.ShiftLeft(c, 29), b.ShiftLeft(v, 28)))
}

func (k *blk) isZero01(res Value) Value {
	return k.b.CompareValue(res, ir.BranchEqual, k.lit(0))
}

// packedFlags materializes the flags as an NZCV word and keeps it.
func (k *blk) packedFlags() Value {
	f := &k.fl
	if f.kind != flagsPacked {
		f.packed = k.computeFlags(*f)
		f.kind = flagsPacked
	}
	return f.packed
}

// computeFlags materializes flags without changing the block state, for
// paths that leave the block.
func (k *blk) computeFlags(f flags) Value {
	switch f.kind {
	case flagsInCPU:
		if k.rg != nil {
			k.rg.used.flagsRead = true
		}
		return k.b.Load64(k.cpuAddr(offNZCV))
	case flagsInVar:
		k.rg.used.flagsRead = true
		return k.b.Get(k.rg.flagsVar)
	case flagsLogic:
		top := uint8(31)
		if f.is64 {
			top = 63
		}
		return k.nzcv(k.bit(f.res, top), k.isZero01(f.res), k.lit(0), k.lit(0))
	case flagsSub:
		return k.addFlags(f.a, f.b, f.res, f.is64, true)
	case flagsAdd:
		return k.addFlags(f.a, f.b, f.res, f.is64, false)
	case flagsCond:
		cv := k.condValueOf(f.prev, f.cond)
		then := k.addFlags(f.a, f.b, f.res, f.is64, f.cmpKind == flagsSub)
		return k.b.Select(cv, then, k.lit(f.imm))
	}
	return f.packed
}

// check branches to a fault exit unless [addr, addr+size) is accessible.
// It must run before the instruction changes any register, so the exit
// can report the state before the instruction.
func (k *blk) check(addr Value, size uint, write bool) { k.checkAt(addr, size, write, size == 1) }

// checkAt is check for an access known (onePage) not to cross a page.
func (k *blk) checkAt(addr Value, size uint, write, onePage bool) {
	if hwFaults && !k.softCheck {
		k.guardAccesses(addr, write)
		return
	}
	k.checkPerm(addr, size, write, onePage)
}

// checkAtomic is check for atomic accesses, which nyanjit's fault maps do
// not cover yet: they keep the permission-table check.
func (k *blk) checkAtomic(addr Value, size uint, write bool) {
	k.checkPerm(addr, size, write, size == 1)
}

// checkPerm checks an access against the page permission table.
func (k *blk) checkPerm(addr Value, size uint, write, onePage bool) {
	b := k.b
	if !k.havePerm {
		k.perm = b.Load64(k.cpuAddr(offPerm))
		k.havePerm = true
	}
	need := uint64(PermRead)
	if write {
		need = PermWrite
	}
	pageMask := uint64(mm.Mask >> mm.PageShift)
	page := func(a Value) Value {
		p := b.And(b.ShiftRight(a, mm.PageShift), k.lit(pageMask))
		return b.And(k.wide(b.Load8(b.Add(k.perm, p))), k.lit(need))
	}
	firstBad := b.IsZero(page(addr))
	bad := firstBad
	// faultAddr is the first inaccessible byte: addr itself, or the start
	// of the second page of an access that crosses a page boundary.
	faultAddr := func() Value { return addr }
	if !onePage {
		last := b.Add(addr, k.lit(uint64(size-1)))
		bad = bad.Or(b.IsZero(page(last)))
		faultAddr = func() Value {
			second := b.And(last, k.lit(^uint64(mm.PageSize-1)))
			return b.Select(b.PredicateValue(firstBad, 64), addr, second)
		}
	}
	cold := b.NewLabel()
	b.Branch(bad, cold)
	k.colds = append(k.colds, k.faultPath(write, faultAddr)(cold))
}

// guard is a fault path that the instruction's accesses share.
type guard struct {
	emit  func(Label) func() // faultPath's result
	label Label
	made  bool
}

// guardAccesses prepares the fault path of the instruction's accesses at
// addr; the hardware checks them. The handler reads the host fault address
// (the first inaccessible byte) and maps it back to the guest: host
// addresses are mem + (a & Mask), so the guest address is the access's high
// bits plus the offset in the window.
func (k *blk) guardAccesses(addr Value, write bool) {
	b := k.b
	k.guard = &guard{emit: k.faultPath(write, func() Value {
		host := b.CastUnsigned(b.FaultAddress(), 64)
		return b.Add(b.And(addr, k.lit(^mm.Mask)), b.Sub(host, k.mem))
	})}
}

// guarded names the instruction's fault path, if any, as the handler of
// the access just emitted.
func (k *blk) guarded() {
	g := k.guard
	if g == nil {
		return
	}
	if !g.made {
		g.label, g.made = k.b.NewLabel(), true
		k.colds = append(k.colds, g.emit(g.label))
	}
	k.b.OnFault(g.label)
}

// faultPath snapshots the state before the instruction and returns a
// function that, given the path's label, returns the cold path: it binds
// the label, reports a fault at faultAddr() (evaluated first, as a fault
// handler must read the fault address first) and leaves with the state.
func (k *blk) faultPath(write bool, faultAddr func() Value) func(Label) func() {
	b := k.b
	// The snapshot keeps only what the exit stores: the dirty registers.
	type saved struct {
		n int
		v Value
	}
	var gprs, vecs []saved
	for r := 0; r < 32; r++ {
		if k.dirty[r] {
			gprs = append(gprs, saved{r, k.regs[r]})
		}
	}
	for n := 0; n < 32; n++ {
		if k.vdirty[n] {
			vecs = append(vecs, saved{n, k.vcache[n]})
		}
	}
	var fl *flags
	if k.fl.dirty {
		f := k.fl
		fl = &f
	}
	pc, rg := k.pc, k.rg
	w := uint64(0)
	if write {
		w = 1
	}
	if rg != nil {
		// Regions: move the block's state into the Vars and share one
		// fault exit.
		return func(cold Label) func() {
			return func() {
				b.Bind(cold)
				fa := faultAddr()
				for _, s := range vecs {
					b.Set(rg.vvars[s.n], s.v)
				}
				for _, s := range gprs {
					b.Set(rg.vars[s.n], s.v)
				}
				if fl != nil {
					b.Set(rg.flagsVar, k.computeFlags(*fl))
				}
				b.Set(rg.faultA, fa)
				b.Set(rg.faultWr, b.Const(w))
				b.Set(rg.faultPC, b.Const(pc))
				b.Jump(rg.fault)
			}
		}
	}
	return func(cold Label) func() {
		return func() {
			b.Bind(cold)
			fa := faultAddr()
			for _, s := range vecs {
				b.VStore(k.vaddr(s.n), s.v)
			}
			for _, s := range gprs {
				b.Store64(k.cpuAddr(offX+8*uint64(s.n)), s.v)
			}
			if fl != nil {
				b.Store64(k.cpuAddr(offNZCV), k.computeFlags(*fl))
			}
			b.Store64(k.cpuAddr(offFltA), fa)
			b.Store64(k.cpuAddr(offFltW), k.lit(w))
			b.Store64(k.cpuAddr(offExit), k.lit(ExitFault))
			b.Return(k.lit(pc))
		}
	}
}

// addFlags computes NZCV for res = a + b (sub=false) or res = a - b
// (sub=true), operands and result zero-extended to 64 bits.
func (k *blk) addFlags(a, bb, res Value, is64, sub bool) Value {
	b := k.b
	if is64 {
		var c, v Value
		if sub {
			c = b.CompareValue(a, ir.BranchAboveEqual, bb)
			v = b.ShiftRight(b.And(b.Xor(a, bb), b.Xor(a, res)), 63)
		} else {
			c = b.CompareValue(res, ir.BranchBelow, a)
			v = b.ShiftRight(b.And(b.Xor(a, res), b.Xor(bb, res)), 63)
		}
		return k.nzcv(b.ShiftRight(res, 63), k.isZero01(res), c, v)
	}
	var c, v Value
	if sub {
		c = b.CompareValue(a, ir.BranchAboveEqual, bb)
		v = k.bit(b.And(b.Xor(a, bb), b.Xor(a, res)), 31)
	} else {
		c = k.bit(b.Add(a, bb), 32)
		v = k.bit(b.And(b.Xor(a, res), b.Xor(bb, res)), 31)
	}
	return k.nzcv(k.bit(res, 31), k.isZero01(res), c, v)
}

// carryIn returns PSTATE.C as 0/1.
func (k *blk) carryIn() Value { return k.bit(k.packedFlags(), 29) }

// condValueOf and condPredOf evaluate a condition on the flag state f
// rather than the current one.
func (k *blk) condValueOf(f *flags, cond uint32) Value {
	saved := k.fl
	k.fl = *f
	v := k.condValue(cond)
	k.fl = saved
	return v
}

func (k *blk) condPredOf(f *flags, cond uint32) Predicate {
	saved := k.fl
	k.fl = *f
	p := k.condPred(cond)
	k.fl = saved
	return p
}

// condValue evaluates an arm64 condition to a 0/1 64-bit value.
func (k *blk) condValue(cond uint32) Value {
	if p, ok := k.condFast(cond); ok {
		return k.b.PredicateValue(p, 64)
	}
	return k.condFromPacked(cond)
}

// condPred evaluates a condition as a branch predicate.
func (k *blk) condPred(cond uint32) Predicate {
	if p, ok := k.condFast(cond); ok {
		return p
	}
	return k.b.Compare(k.condFromPacked(cond), ir.BranchNotEqual, k.lit(0))
}

// compareFlags builds the predicate for a CMP/SUBS condition. Operands of
// 32-bit compares are zero-extended in their 64-bit values, so equality and
// unsigned conditions compare those directly; only signed conditions need
// the 32-bit view. Constant right operands become immediates.
func (k *blk) compareFlags(f *flags, c ir.BranchCondition) Predicate {
	b := k.b
	signed := c == ir.BranchLess || c == ir.BranchLessEqual || c == ir.BranchGreater || c == ir.BranchGreaterEqual
	x, y := f.a, f.b
	if !f.is64 && signed {
		x, y = k.narrow(x, false), k.narrow(y, false)
	}
	if imm, ok := f.bImm, f.bIsImm; ok && (f.is64 || !signed) && cmpImmediate(imm) {
		return b.CompareImmediate(x, c, int64(imm))
	}
	return b.Compare(x, c, y)
}

func (k *blk) narrow(v Value, is64 bool) Value {
	if is64 {
		return v
	}
	return k.b.CastUnsigned(v, 32)
}

// condFast handles conditions on unmaterialized compare and logic flags.
func (k *blk) condFast(cond uint32) (Predicate, bool) {
	b := k.b
	f := &k.fl
	var c ir.BranchCondition
	switch f.kind {
	case flagsSub:
		switch cond {
		case 0:
			c = ir.BranchEqual
		case 1:
			c = ir.BranchNotEqual
		case 2:
			c = ir.BranchAboveEqual
		case 3:
			c = ir.BranchBelow
		case 8:
			c = ir.BranchAbove
		case 9:
			c = ir.BranchBelowEqual
		case 10:
			c = ir.BranchGreaterEqual
		case 11:
			c = ir.BranchLess
		case 12:
			c = ir.BranchGreater
		case 13:
			c = ir.BranchLessEqual
		default:
			return Predicate{}, false
		}
		return k.compareFlags(f, c), true
	case flagsCond:
		// cond holds when the CCMP's condition held on the old flags and
		// on the compare, or when it failed and holds on the constant.
		then := *f
		then.kind = f.cmpKind
		pThen, ok := k.condFastOf(&then, cond)
		if !ok {
			return Predicate{}, false
		}
		prev := k.condPredOf(f.prev, f.cond)
		if condHolds(cond, f.imm) {
			return prev.Not().Or(pThen), true
		}
		return prev.And(pThen), true
	case flagsLogic, flagsAdd:
		res := k.narrow(f.res, f.is64)
		switch cond {
		case 0:
			return b.IsZero(res), true
		case 1:
			return b.IsZero(res).Not(), true
		}
		if f.kind != flagsLogic {
			return Predicate{}, false
		}
		switch cond {
		case 4, 11: // MI, LT (V = 0)
			return b.IsNegative(res), true
		case 5, 10: // PL, GE
			return b.IsNegative(res).Not(), true
		case 12: // GT: !Z && N == V
			return b.CompareImmediate(res, ir.BranchGreater, 0), true
		case 13: // LE
			return b.CompareImmediate(res, ir.BranchLessEqual, 0), true
		}
	}
	return Predicate{}, false
}

func (k *blk) condFastOf(f *flags, cond uint32) (Predicate, bool) {
	saved := k.fl
	k.fl = *f
	p, ok := k.condFast(cond)
	k.fl = saved
	return p, ok
}

func (k *blk) condFromPacked(cond uint32) Value {
	b := k.b
	p := k.packedFlags()
	n, z, c, v := k.bit(p, 31), k.bit(p, 30), k.bit(p, 29), k.bit(p, 28)
	one := k.lit(1)
	var r Value
	switch cond >> 1 {
	case 0:
		r = z
	case 1:
		r = c
	case 2:
		r = n
	case 3:
		r = v
	case 4: // HI: C && !Z
		r = b.And(c, b.Xor(z, one))
	case 5: // GE: N == V
		r = b.Xor(b.Xor(n, v), one)
	case 6: // GT: !Z && N == V
		r = b.And(b.Xor(z, one), b.Xor(b.Xor(n, v), one))
	case 7:
		return one // AL and NV
	}
	if cond&1 != 0 {
		r = b.Xor(r, one)
	}
	return r
}

// cmpImmediate reports whether a compare's constant fits an arm64 CMP
// immediate (12 bits, optionally shifted by 12). The constant can come from a
// register known to hold it, and the backend rejects other immediates
// ("invalid instruction operand"): libc's malloc compares with 1<<63.
func cmpImmediate(imm uint64) bool {
	return imm < 1<<12 || imm&0xfff == 0 && imm < 1<<24
}
