package bt

import (
	"github.com/nyanjit/nyanjit/ir"
)

// Region translation compiles several guest blocks connected by direct
// branches into one host function. Guest registers and flags live in
// nyanjit Vars across the region's blocks, so a loop inside a region runs
// without returning to the dispatcher or touching the CPU structure.
// Indirect branches, calls, system calls and edges to blocks outside the
// region leave it, storing back what it changed.

const (
	maxRegionBlocks = 16
	maxRegionInsns  = 512
	// regionBudget bounds the back edges a region takes before it returns
	// to the dispatcher, so that a guest loop cannot keep the thread from
	// the Go scheduler, the garbage collector or Sentry interrupts.
	regionBudget = 1 << 14
)

// rblock is a guest basic block found by scanning.
type rblock struct {
	start, end uint64   // [start, end)
	succs      []uint64 // direct successors a region may include
}

// scanBlock finds the extent of the guest block at pc without translating
// it. Its idea of where blocks end matches translation: at a branch, an
// exception-generating instruction or a store-exclusive.
func scanBlock(fetch Fetch, pc uint64) rblock {
	start := pc
	for i := 0; i < MaxBlockInsns; i++ {
		insn, ok := fetch(pc)
		if !ok {
			return rblock{start: start, end: pc}
		}
		next := pc + 4
		switch {
		case insn&0xfc000000 == 0x14000000: // B
			return rblock{start, next, []uint64{pc + uint64(sext(field(insn, 0, 26), 26)<<2)}}
		case insn&0xff000010 == 0x54000000: // B.cond
			return rblock{start, next, []uint64{pc + uint64(sext(field(insn, 5, 19), 19)<<2), next}}
		case insn&0x7e000000 == 0x34000000: // CBZ, CBNZ
			return rblock{start, next, []uint64{pc + uint64(sext(field(insn, 5, 19), 19)<<2), next}}
		case insn&0x7e000000 == 0x36000000: // TBZ, TBNZ
			return rblock{start, next, []uint64{pc + uint64(sext(field(insn, 5, 14), 14)<<2), next}}
		case insn&0xfc000000 == 0x94000000: // BL: the callee and the return site
			return rblock{start, next, []uint64{pc + uint64(sext(field(insn, 0, 26), 26)<<2), next}}
		case insn&0xfe000000 == 0xd6000000, // BR, BLR, RET and friends
			insn&0xff000000 == 0xd4000000: // SVC, BRK, ...
			return rblock{start: start, end: next}
		case insn&0x3fe00000 == 0x08000000: // STXR family (o2 = L = o1 = 0)
			return rblock{start: start, end: next}
		}
		pc = next
	}
	return rblock{start, pc, []uint64{pc}}
}

// discoverRegion collects the blocks reachable from start through direct
// branches, within the region limits. The first block is start's.
//
// regs, when not nil, are the guest registers at the moment the region is
// made. A BLR's target register's value there is taken as a guess at its
// callee: the callee joins the region like a BL's, and the call goes to it
// when the target matches (guesses, by BLR address). Loops that call
// through a function pointer (qsort's comparator) then stay in the region.
func discoverRegion(fetch Fetch, start uint64, regs *[32]uint64) (blocks []rblock, guesses map[uint64]uint64) {
	guesses = map[uint64]uint64{}
	seen := map[uint64]bool{start: true}
	queue := []uint64{start}
	insns := 0
	for len(queue) > 0 && len(blocks) < maxRegionBlocks {
		pc := queue[0]
		queue = queue[1:]
		rb := scanBlock(fetch, pc)
		if rb.end == rb.start {
			continue // not executable; edges to it leave the region
		}
		if insn, _ := fetch(rb.end - 4); regs != nil && isBLR(insn) {
			if g := regs[rn(insn)]; g != 0 && g%4 == 0 {
				if _, ok := fetch(g); ok {
					guesses[rb.end-4] = g
					rb.succs = []uint64{g, rb.end}
				}
			}
		}
		n := int(rb.end-rb.start) / 4
		if len(blocks) > 0 && insns+n > maxRegionInsns {
			continue
		}
		insns += n
		blocks = append(blocks, rb)
		for _, s := range rb.succs {
			if !seen[s] {
				seen[s] = true
				queue = append(queue, s)
			}
		}
	}
	return blocks, guesses
}

func isBLR(insn uint32) bool { return insn&0xfffffc1f == 0xd63f0000 }

// regionUsage is what a translation pass observed: which register slots the
// region reads before writing them and which it writes, and the same for the
// flags.
type regionUsage struct {
	read, written           [32]bool
	vread, vwritten         [32]bool // SIMD&FP registers
	flagsRead, flagsWritten bool
}

type region struct {
	labels   map[uint64]Label
	vars     [32]Var
	hasVar   [32]bool
	flagsVar Var
	hasFlags bool
	vvars    [32]Var // SIMD&FP registers, two 64-bit lanes
	hasVVar  [32]bool

	// plan is the usage the previous pass found (all true in the first
	// pass): exits store the slots and flags it says are written.
	plan regionUsage
	// used records this pass's usage.
	used regionUsage

	curStart uint64
	retSites []uint64          // return addresses of the BLs in the region, inside it
	guesses  map[uint64]uint64 // guessed BLR callees, by BLR address
	budget   Var
	exits    map[uint64]Label
	backs    map[uint64]Label
	headers  map[uint64]bool // blocks that count the budget on entry

	// The shared fault exit: fault paths store the fault into these Vars
	// and jump to fault, which flushes the region and returns.
	fault                    Label
	faultPC, faultA, faultWr Var
	probe                    bool // first pass: no cold paths are emitted
}

func allUsage() regionUsage {
	var u regionUsage
	for i := range u.read {
		u.read[i], u.written[i] = true, true
		u.vread[i], u.vwritten[i] = true, true
	}
	u.flagsRead, u.flagsWritten = true, true
	return u
}

// emitRegion translates blocks as one function. plan says which registers
// need Vars and which the exits must store; a probe pass only records usage.
func emitRegion(b0 *irb, fetch Fetch, blocks []rblock, guesses map[uint64]uint64, plan regionUsage, probe bool) *blk {
	k := newBlk(b0)
	k.fetch = fetch
	k.chain = Chaining
	b := k.b
	rg := &region{
		labels:  map[uint64]Label{},
		plan:    plan,
		exits:   map[uint64]Label{},
		backs:   map[uint64]Label{},
		probe:   probe,
		guesses: guesses,
	}
	k.rg = rg

	// Entry: everything every block may use, so it dominates them all.
	k.perm = b.Load64(k.cpuAddr(offPerm))
	k.havePerm = true
	for r := 0; r < 32; r++ {
		if plan.read[r] || plan.written[r] {
			rg.vars[r] = b.Var(b.Load64(k.cpuAddr(offX + 8*uint64(r))))
			rg.hasVar[r] = true
		}
	}
	for n := 0; n < 32; n++ {
		if plan.vread[n] || plan.vwritten[n] {
			rg.vvars[n] = b.Var(b.VLoad(v2x64, k.vaddr(n)))
			rg.hasVVar[n] = true
		}
	}
	if plan.flagsRead || plan.flagsWritten {
		rg.flagsVar = b.Var(b.Load64(k.cpuAddr(offNZCV)))
		rg.hasFlags = true
	}
	rg.budget = b.Var(b.Const(regionBudget))
	rg.faultPC = b.Var(b.Const(0))
	rg.faultA = b.Var(b.Const(0))
	rg.faultWr = b.Var(b.Const(0))
	rg.fault = b.NewLabel()
	for _, rb := range blocks {
		rg.labels[rb.start] = b.NewLabel()
	}
	for _, rb := range blocks {
		insn, ok := fetch(rb.end - 4)
		if _, guessed := guesses[rb.end-4]; ok && (insn&0xfc000000 == 0x94000000 || guessed) {
			if _, in := rg.labels[rb.end]; in {
				rg.retSites = append(rg.retSites, rb.end)
			}
		}
	}
	// Loop headers, the targets of direct branches from blocks at or after
	// them, count the budget on entry, so that back edges to them jump
	// straight there rather than through a stub of their own: one
	// decrement per iteration, inline. Other back edges (indirect ones)
	// keep counting in a stub (edge).
	rg.headers = map[uint64]bool{}
	for _, rb := range blocks {
		for _, s := range rb.succs {
			if _, in := rg.labels[s]; in && s <= rb.start {
				rg.headers[s] = true
			}
		}
	}
	b.Jump(rg.labels[blocks[0].start])

	for _, rb := range blocks {
		b.Bind(rg.labels[rb.start])
		k.resetBlock()
		rg.curStart = rb.start
		if rg.headers[rb.start] {
			k.countBudget(rb.start)
		}
		pc := rb.start
		for ; pc < rb.end; pc += 4 {
			insn, _ := fetch(pc)
			k.pc = pc
			if !k.one(insn) {
				k.exitInsn(ExitEmulate, insn, pc)
				k.ended = true
			}
			if k.ended {
				break
			}
		}
		if !k.ended {
			k.endJump(rb.end)
		}
	}
	if probe {
		return k
	}
	for i := 0; i < len(k.colds); i++ { // colds may add colds
		k.colds[i]()
	}
	b.Bind(rg.fault)
	k.flushVars()
	b.Store64(k.cpuAddr(offFltA), b.Get(rg.faultA))
	b.Store64(k.cpuAddr(offFltW), b.Get(rg.faultWr))
	b.Store64(k.cpuAddr(offExit), k.lit(ExitFault))
	b.Return(b.Get(rg.faultPC))
	return k
}

// resetBlock clears the per-block state at a region block's entry.
func (k *blk) resetBlock() {
	k.regs = [32]Value{}
	k.have = [32]bool{}
	k.dirty = [32]bool{}
	k.vforget()
	k.ended = false
	if k.rg.hasFlags {
		k.fl = flags{kind: flagsInVar}
	} else {
		k.fl = flags{kind: flagsInCPU}
	}
}

// syncVars copies the block's changed registers, and the flags unless they
// are dead at every successor, into the region's Vars.
func (k *blk) syncVars(succs ...uint64) {
	b := k.b
	rg := k.rg
	for n := 0; n < 32; n++ {
		if k.vdirty[n] {
			b.Set(rg.vvars[n], k.vcache[n])
			k.vdirty[n] = false
		}
	}
	for r := 0; r < 32; r++ {
		if k.dirty[r] {
			b.Set(rg.vars[r], k.regs[r])
			k.dirty[r] = false
		}
	}
	if k.fl.dirty {
		if len(succs) == 0 || !k.flagsDeadAfter(succs...) {
			b.Set(rg.flagsVar, k.packedFlags())
		}
		k.fl.dirty = false
	}
}

// flushVars stores the registers and flags the region writes from its Vars
// to the CPU structure; the flags are skipped when dead at every successor.
func (k *blk) flushVars(succs ...uint64) {
	b := k.b
	rg := k.rg
	for r := 0; r < 32; r++ {
		if rg.plan.written[r] && rg.hasVar[r] {
			b.Store64(k.cpuAddr(offX+8*uint64(r)), b.Get(rg.vars[r]))
		}
	}
	for n := 0; n < 32; n++ {
		if rg.plan.vwritten[n] && rg.hasVVar[n] {
			b.VStore(k.vaddr(n), b.Get(rg.vvars[n]))
		}
	}
	if rg.plan.flagsWritten && rg.hasFlags && (len(succs) == 0 || !k.flagsDeadAfter(succs...)) {
		b.Store64(k.cpuAddr(offNZCV), b.Get(rg.flagsVar))
	}
}

// flushAll makes the CPU structure current, in either mode.
func (k *blk) flushAll(succs ...uint64) {
	if k.rg == nil {
		k.writebackTo(succs...)
		return
	}
	k.syncVars(succs...)
	k.flushVars(succs...)
}

// leave exits the function with a reason and next PC.
func (k *blk) leave(reason uint64, next Value, succs ...uint64) {
	k.flushAll(succs...)
	k.exitWith(reason, next)
}

// edge returns the label control goes to for a branch to target: a region
// block, through the budget check for back edges, or an exit.
func (k *blk) edge(target uint64) Label {
	rg := k.rg
	b := k.b
	l, in := rg.labels[target]
	if !in {
		if x, ok := rg.exits[target]; ok {
			return x
		}
		x := b.NewLabel()
		rg.exits[target] = x
		k.colds = append(k.colds, func() {
			b.Bind(x)
			k.flushVars(target)
			k.exitWith(ExitNone, k.lit(target))
		})
		return x
	}
	if target > rg.curStart || rg.headers[target] {
		return l
	}
	if x, ok := rg.backs[target]; ok {
		return x
	}
	x := b.NewLabel()
	rg.backs[target] = x
	k.colds = append(k.colds, func() {
		b.Bind(x)
		k.countBudget(target)
		b.Jump(l)
	})
	return x
}

// countBudget takes one from the region's budget of back edges and leaves
// the region for target when it runs out.
func (k *blk) countBudget(target uint64) {
	rg, b := k.rg, k.b
	n := b.Sub(b.Get(rg.budget), b.Const(1))
	b.Set(rg.budget, n)
	out := b.NewLabel()
	b.Branch(b.IsZero(n), out)
	k.colds = append(k.colds, func() {
		b.Bind(out)
		k.flushVars(target)
		k.exitWith(ExitNone, k.lit(target))
	})
}

// endJump ends the block with a jump to target.
func (k *blk) endJump(target uint64) {
	if k.rg == nil {
		k.writebackTo(target)
		k.exitWith(ExitNone, k.lit(target))
		return
	}
	k.syncVars(target)
	k.b.Jump(k.edge(target))
}

// endReturn ends the block with RET to target: inside a region, a return
// to the return site of one of its own calls stays in the region.
func (k *blk) endReturn(target Value) {
	if k.rg == nil || len(k.rg.retSites) == 0 {
		k.leave(ExitNone, target)
		return
	}
	k.endIndirect(target, k.rg.retSites...)
}

// endIndirect ends a region block with a branch to target: to the region
// block of whichever of sites it equals, or out of the region.
func (k *blk) endIndirect(target Value, sites ...uint64) {
	b := k.b
	k.syncVars()
	for _, s := range sites {
		b.Branch(b.Compare(target, ir.BranchEqual, b.Const(s)), k.edge(s))
	}
	k.flushVars()
	k.exitWith(ExitNone, target)
}

// endCall ends a block with BLR to target. In a region with a guess for
// this call whose callee is in the region, a matching target stays in it.
func (k *blk) endCall(target Value) {
	k.setX(30, k.lit(k.pc+4), true)
	if k.rg != nil {
		if g, ok := k.rg.guesses[k.pc]; ok {
			if _, in := k.rg.labels[g]; in {
				k.endIndirect(target, g)
				return
			}
		}
	}
	k.leave(ExitNone, target)
}

// endCond ends the block with a two-way branch.
func (k *blk) endCond(p Predicate, taken uint64) {
	fall := k.pc + 4
	if k.rg == nil {
		k.condBranch(p, taken)
		return
	}
	b := k.b
	k.syncVars(taken, fall)
	b.Branch(p, k.edge(taken))
	b.Jump(k.edge(fall))
}

// regionVarValue reads register slot r's value at region scope for a path
// that leaves the region (the block has not loaded or changed it).
func (k *blk) regionVarValue(r int) (Value, bool) {
	if k.rg == nil || !k.rg.hasVar[r] {
		return Value{}, false
	}
	return k.b.Get(k.rg.vars[r]), true
}
