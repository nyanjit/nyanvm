package bt

import "github.com/nyanjit/nyanjit/ir"

// SIMD&FP registers are cached within a block like the general registers:
// as 128-bit vectors of two 64-bit lanes, loaded from CPU.V on first use and
// stored back when the block leaves (or faults). Instructions that move
// single lanes between memory and CPU.V spill the registers they touch.

var v2x64 = ir.Vec(2, 64)

// vreg returns V[n] as a vector of two 64-bit lanes.
func (k *blk) vreg(n int) Value {
	if !k.vhave[n] {
		if k.rg != nil && k.rg.hasVVar[n] {
			k.vcache[n] = k.b.Get(k.rg.vvars[n])
		} else {
			k.vcache[n] = k.b.VLoad(v2x64, k.vaddr(n))
		}
		k.vhave[n] = true
		if k.rg != nil {
			k.rg.used.vread[n] = true
		}
	}
	return k.vcache[n]
}

// setVreg replaces V[n] with a vector of two 64-bit lanes.
func (k *blk) setVreg(n int, v Value) {
	k.vcache[n] = v
	k.vhave[n] = true
	k.vdirty[n] = true
	if k.rg != nil {
		k.rg.used.vwritten[n] = true
	}
}

// vzero returns a zero vector of esize-bit lanes.
func (k *blk) vzero(esize uint8) Value { return k.b.ConstVector(vtype(esize), make([]byte, 16)) }

// vlane reads 64-bit lane i (0 or 1) of V[n].
func (k *blk) vlane(n int, i uint16) Value { return k.b.ExtractLane(k.vreg(n), i) }

// vhalves builds a register value from its two 64-bit halves.
func (k *blk) vhalves(lo, hi Value) Value {
	return k.b.InsertLane(k.b.InsertLane(k.vzero(64), 0, lo), 1, hi)
}

// vflush stores the changed vector registers; they stay cached.
func (k *blk) vflush() {
	for n := 0; n < 32; n++ {
		if k.vdirty[n] {
			k.b.VStore(k.vaddr(n), k.vcache[n])
			k.vdirty[n] = false
		}
	}
}

// vspill makes CPU.V[n] current and drops the cached value, before an
// instruction accesses its lanes in memory. In a region the register's
// value may live only in its Var, so that is stored too.
func (k *blk) vspill(n int) {
	switch {
	case k.vdirty[n] || (k.vhave[n] && k.rg != nil):
		k.b.VStore(k.vaddr(n), k.vcache[n])
	case k.rg != nil && k.rg.hasVVar[n]:
		k.b.VStore(k.vaddr(n), k.b.Get(k.rg.vvars[n]))
	}
	if k.rg != nil {
		k.rg.used.vread[n] = true
	}
	k.vhave[n], k.vdirty[n] = false, false
}

// vreload takes V[n] back from CPU.V after an instruction wrote its lanes
// in memory, into the region's Var (outside regions the next use loads it).
func (k *blk) vreload(n int) {
	if k.rg != nil {
		k.setVreg(n, k.b.VLoad(v2x64, k.vaddr(n)))
	}
}

// vforget drops all cached vector registers (at a region block's entry).
func (k *blk) vforget() {
	k.vhave = [32]bool{}
	k.vdirty = [32]bool{}
}
