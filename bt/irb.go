package bt

import (
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/nyanjit/nyanjit/backend/abi"
	"github.com/nyanjit/nyanjit/compile"
	"github.com/nyanjit/nyanjit/ir"
)

// irb emits nyanjit raw IR (an ir.Program) directly, with the method set of
// the nyanjit Builder that the translator was written against, so the
// translator keeps its shape.
//
// Unlike the Builder, which defers pure expressions and materializes them at
// each use (again in every block that a materialization does not dominate),
// irb appends every operation where it is called: a value is computed once
// and used wherever its definition dominates. Lowering carries it across
// blocks. It also skips the Builder's per-expression bookkeeping, which made
// translation allocate heavily.
//
// Code is laid out in emission order. A block is open from Bind (or the
// entry) to its terminator: Jump, Branch (whose fall-through opens a fresh
// block), OnFault, Return or TailCallC. Values must dominate their uses, as
// in the IR; Seal (finish) checks that.
type irb struct {
	ins      []ir.Instruction
	steps    []ir.ControlStep
	labels   int    // labels allocated
	bound    []bool // by label
	vars     []ir.Variable
	open     bool // a block is open at the end of steps
	segStart int  // its first instruction
	params   int  // entry parameters
	sig      abi.Signature
	err      error
	vectors  bool // some instruction has a vector or mask type

	// fuse is the step index of a TermBranch whose fall-through block was
	// just opened and is still empty, or -1: a Jump there retargets the
	// branch's false edge instead of emitting a block that only jumps.
	fuse     int
	fuseFall Label
}

// Value is an IR value: its instruction index and type.
type Value struct {
	id int32
	t  ir.Type
}

// Bits returns the value's width (all lanes, for a vector).
func (v Value) Bits() uint16 { return v.t.Bits() }

func (v Value) width() uint8 { return v.t.LaneBits }

// Label names a block.
type Label int32

// Var is a mutable variable (a root-scope IR Var).
type Var struct {
	n int32
	t ir.Type
}

// VMask is a lane mask from VCompare.
type VMask struct{ v Value }

// Predicate is a branch condition tree.
type Predicate struct{ e *ir.PredicateExpr }

// Or is the short-circuit disjunction.
func (p Predicate) Or(q Predicate) Predicate {
	return Predicate{&ir.PredicateExpr{Kind: ir.PredicateOr, Left: p.e, Right: q.e}}
}

// And is the short-circuit conjunction.
func (p Predicate) And(q Predicate) Predicate {
	return Predicate{&ir.PredicateExpr{Kind: ir.PredicateAnd, Left: p.e, Right: q.e}}
}

// Not negates p.
func (p Predicate) Not() Predicate {
	return Predicate{&ir.PredicateExpr{Kind: ir.PredicateNot, Left: p.e}}
}

// errUnsupportedOp marks an operation irb does not emit (the Builder's
// software math expansions); the translator leaves such instructions to Go.
var errUnsupportedOp = errors.New("bt: operation not supported in raw IR")

// irbPool recycles builders: an ir.Instruction is wide, and growing fresh
// slices of them for every translation made translation allocate heavily.
var irbPool = sync.Pool{New: func() any { return new(irb) }}

func newIRB() *irb {
	b := irbPool.Get().(*irb)
	b.fuse = -1
	b.Bind(b.NewLabel())
	return b
}

// release returns b to the pool. Nothing may use b, its program or the
// sealed program made from it afterwards.
func (b *irb) release() {
	clear(b.ins) // drop references held by Data and Args
	clear(b.steps)
	*b = irb{ins: b.ins[:0], steps: b.steps[:0], bound: b.bound[:0], vars: b.vars[:0], sig: abi.Signature{Params: b.sig.Params[:0]}}
	irbPool.Put(b)
}

func (b *irb) fail(format string, args ...any) {
	if b.err == nil {
		b.err = fmt.Errorf("bt: raw IR: "+format, args...)
	}
}

// emit appends an instruction to the open block (opening an unreachable
// one after a terminator) and returns its value.
func (b *irb) emit(ins ir.Instruction, t ir.Type) Value {
	if !b.open {
		b.Bind(b.NewLabel())
	}
	b.fuse = -1
	if k := ins.Type.Kind; k == ir.VectorKind || k == ir.MaskKind {
		b.vectors = true
	}
	b.ins = append(b.ins, ins)
	return Value{int32(len(b.ins) - 1), t}
}

func scalar(bits uint8) ir.Type { return ir.Scalar(bits) }

// NewLabel allocates a label.
func (b *irb) NewLabel() Label {
	b.labels++
	b.bound = append(b.bound, false)
	return Label(b.labels - 1)
}

// Bind starts the block l, falling through to it from an open block.
func (b *irb) Bind(l Label) {
	if b.open {
		if b.segStart == len(b.ins) && b.fuse < 0 {
			// An empty block: l names it too.
			b.label(l)
			return
		}
		b.Jump(l)
	}
	b.label(l)
	b.open, b.segStart = true, len(b.ins)
}

func (b *irb) label(l Label) {
	if b.bound[l] {
		b.fail("label %d bound twice", l)
		return
	}
	b.bound[l] = true
	b.steps = append(b.steps, ir.ControlStep{IsLabel: true, Label: int(l), To: -1, Other: -1})
}

// terminate ends the open block with step.
func (b *irb) terminate(step ir.ControlStep) int {
	step.Start, step.End = b.segStart, len(b.ins)
	if len(b.steps) > 0 && b.steps[0].IsLabel && b.segStart == 0 {
		step.Arity = b.params
	}
	b.steps = append(b.steps, step)
	b.open = false
	b.fuse = -1
	return len(b.steps) - 1
}

// Jump ends the block with a jump to l.
func (b *irb) Jump(l Label) {
	if !b.open {
		return
	}
	if b.fuse >= 0 && b.segStart == len(b.ins) {
		// Branch then Jump: one TermBranch. Drop the fall-through label.
		s := b.fuse
		b.steps[s].Other = int(l)
		b.steps = b.steps[:len(b.steps)-1]
		b.bound[b.fuseFall] = false
		b.open, b.fuse = false, -1
		return
	}
	b.terminate(ir.ControlStep{Term: ir.TermJump, To: int(l), Other: -1})
}

// Branch goes to l when p holds and falls through to a new block otherwise.
func (b *irb) Branch(p Predicate, l Label) {
	if !b.open {
		b.Bind(b.NewLabel())
	}
	values := predicateValues(p.e)
	fall := b.NewLabel()
	s := b.terminate(ir.ControlStep{Term: ir.TermBranch, To: int(l), Other: int(fall),
		Predicate: p.e, Values: values, Result: values[0]})
	b.label(fall)
	b.open, b.segStart = true, len(b.ins)
	b.fuse, b.fuseFall = s, fall
}

// OnFault makes the last instruction, a load or store, a faulting access
// whose fault edge goes to handler; code continues in a new block.
func (b *irb) OnFault(handler Label) {
	if !b.open || b.segStart == len(b.ins) {
		b.fail("OnFault without an access")
		return
	}
	switch b.ins[len(b.ins)-1].Op {
	case ir.OpLoad8, ir.OpLoad16, ir.OpLoad32, ir.OpLoad64, ir.OpStore8, ir.OpStore16, ir.OpStore32, ir.OpStore64, ir.OpVLoad, ir.OpVStore:
	default:
		b.fail("OnFault after %v", b.ins[len(b.ins)-1].Op)
		return
	}
	next := b.NewLabel()
	b.terminate(ir.ControlStep{Term: ir.TermAccess, To: int(next), Other: int(handler), Result: -1})
	b.label(next)
	b.open, b.segStart = true, len(b.ins)
}

// FaultAddress is the fault address in a fault handler block.
func (b *irb) FaultAddress() Value {
	return b.emit(ir.Instruction{Op: ir.OpFaultAddress, Bits: 64}, scalar(64))
}

// Return ends the block by returning values.
func (b *irb) Return(values ...Value) {
	if !b.open {
		return
	}
	step := ir.ControlStep{Term: ir.TermReturn, Result: int(values[0].id), To: -1, Other: -1}
	if len(values) > 1 {
		for _, v := range values {
			step.ResultParts = append(step.ResultParts, int(v.id))
		}
	}
	b.terminate(step)
}

// TailCallC ends the block with a C tail call.
func (b *irb) TailCallC(target Value, args ...Value) {
	if !b.open {
		return
	}
	a := []int{int(target.id)}
	for _, v := range args {
		a = append(a, int(v.id))
	}
	b.terminate(ir.ControlStep{Term: ir.TermTailCall, Args: a, Result: -1, To: -1, Other: -1})
}

// ParamBits declares the next entry parameter.
func (b *irb) ParamBits(bits uint8) Value {
	b.params++
	b.sig.Params = append(b.sig.Params, abi.Word{Bits: bits})
	return b.emit(ir.Instruction{Op: ir.OpParam, Bits: bits}, scalar(bits))
}

// Var declares a mutable variable set to initial; it must be declared in
// the entry block.
func (b *irb) Var(initial Value) Var {
	v := Var{int32(len(b.vars)), initial.t}
	set := b.emit(ir.Instruction{Op: ir.OpSet, Variable: int(v.n), A: int(initial.id), Type: initial.t, Bits: initial.t.LaneBits}, ir.Type{})
	b.vars = append(b.vars, ir.Variable{Type: initial.t, Declaration: int(set.id), Initial: []int{int(initial.id)}})
	return v
}

// Get reads a snapshot of v.
func (b *irb) Get(v Var) Value {
	return b.emit(ir.Instruction{Op: ir.OpGet, Variable: int(v.n), Type: v.t, Bits: v.t.LaneBits}, v.t)
}

// Set assigns v.
func (b *irb) Set(v Var, x Value) {
	b.emit(ir.Instruction{Op: ir.OpSet, Variable: int(v.n), A: int(x.id), Type: v.t, Bits: v.t.LaneBits}, ir.Type{})
}

// Constants.

func (b *irb) ConstBits(bits uint8, value uint64) Value {
	if bits < 64 {
		value &= 1<<bits - 1
	}
	return b.emit(ir.Instruction{Op: ir.OpConst, Bits: bits, Imm: value}, scalar(bits))
}
func (b *irb) Const(value uint64) Value   { return b.ConstBits(64, value) }
func (b *irb) Literal(value uint64) Value { return b.ConstBits(64, value) }
func (b *irb) Float32(value float32) Value {
	return b.ConstBits(32, uint64(math.Float32bits(value)))
}
func (b *irb) Float64(value float64) Value { return b.ConstBits(64, math.Float64bits(value)) }

func (b *irb) ConstVector(t ir.Type, data []byte) Value {
	return b.emit(ir.Instruction{Op: ir.OpVConst, Type: t, Bits: t.LaneBits, Data: append([]byte(nil), data...)}, t)
}

// Arithmetic: scalar operands of one width, or vectors of one type.

func (b *irb) binary(op ir.Opcode, x, y Value) Value {
	if x.t != y.t {
		b.fail("%v of %v and %v", op, x.t, y.t)
	}
	if x.t.Kind == ir.VectorKind {
		return b.emit(ir.Instruction{Op: op, Type: x.t, Bits: x.t.LaneBits, A: int(x.id), B: int(y.id)}, x.t)
	}
	return b.emit(ir.Instruction{Op: op, Bits: x.t.LaneBits, A: int(x.id), B: int(y.id)}, x.t)
}

func (b *irb) Add(x, y Value) Value           { return b.binary(ir.OpAdd, x, y) }
func (b *irb) Sub(x, y Value) Value           { return b.binary(ir.OpSub, x, y) }
func (b *irb) Mul(x, y Value) Value           { return b.binary(ir.OpMul, x, y) }
func (b *irb) And(x, y Value) Value           { return b.binary(ir.OpAnd, x, y) }
func (b *irb) Or(x, y Value) Value            { return b.binary(ir.OpOr, x, y) }
func (b *irb) Xor(x, y Value) Value           { return b.binary(ir.OpXor, x, y) }
func (b *irb) MulHigh(x, y Value) Value       { return b.binary(ir.OpMulHigh, x, y) }
func (b *irb) MulHighSigned(x, y Value) Value { return b.binary(ir.OpMulHighSigned, x, y) }
func (b *irb) MinSigned(x, y Value) Value     { return b.binary(ir.OpMinSigned, x, y) }
func (b *irb) MinUnsigned(x, y Value) Value   { return b.binary(ir.OpMinUnsigned, x, y) }
func (b *irb) MaxSigned(x, y Value) Value     { return b.binary(ir.OpMaxSigned, x, y) }
func (b *irb) MaxUnsigned(x, y Value) Value   { return b.binary(ir.OpMaxUnsigned, x, y) }

// Div and DivSigned use DivisionZero semantics (arm64's), the Builder's
// default.
func (b *irb) Div(x, y Value) Value       { return b.binary(ir.OpDiv, x, y) }
func (b *irb) DivSigned(x, y Value) Value { return b.binary(ir.OpDivSigned, x, y) }

func (b *irb) Select(cond, ifTrue, ifFalse Value) Value {
	if ifTrue.t != ifFalse.t {
		b.fail("Select of %v and %v", ifTrue.t, ifFalse.t)
	}
	return b.emit(ir.Instruction{Op: ir.OpSelect, Bits: ifTrue.t.LaneBits, A: int(cond.id), B: int(ifTrue.id), C: int(ifFalse.id)}, ifTrue.t)
}

func (b *irb) unary(op ir.Opcode, x Value) Value {
	if x.t.Kind == ir.VectorKind {
		return b.emit(ir.Instruction{Op: op, Type: x.t, Bits: x.t.LaneBits, A: int(x.id)}, x.t)
	}
	return b.emit(ir.Instruction{Op: op, Bits: x.t.LaneBits, A: int(x.id)}, x.t)
}

func (b *irb) LeadingZeros(x Value) Value { return b.unary(ir.OpLeadingZeros, x) }
func (b *irb) ReverseBytes(x Value) Value { return b.unary(ir.OpReverseBytes, x) }

// Shifts and rotations by an immediate fold counts of the width or more as
// the Builder does: zero for logical shifts, w-1 for arithmetic ones, count
// mod w for rotations. Vector counts pass through (the IR defines them).
func (b *irb) shift(op ir.Opcode, x Value, count uint8) Value {
	if x.t.Kind == ir.VectorKind {
		return b.emit(ir.Instruction{Op: op, Type: x.t, Bits: x.t.LaneBits, A: int(x.id), Imm: uint64(count)}, x.t)
	}
	w := x.t.LaneBits
	switch {
	case op == ir.OpRotateLeft || op == ir.OpRotateRight:
		count %= w
	case count >= w && op == ir.OpShiftRightArithmetic:
		count = w - 1
	case count >= w:
		return b.ConstBits(w, 0)
	}
	return b.emit(ir.Instruction{Op: op, Bits: w, A: int(x.id), Imm: uint64(count)}, x.t)
}

func (b *irb) ShiftLeft(x Value, n uint8) Value  { return b.shift(ir.OpShiftLeft, x, n) }
func (b *irb) ShiftRight(x Value, n uint8) Value { return b.shift(ir.OpShiftRight, x, n) }
func (b *irb) ShiftRightArithmetic(x Value, n uint8) Value {
	return b.shift(ir.OpShiftRightArithmetic, x, n)
}
func (b *irb) RotateRight(x Value, n uint8) Value { return b.shift(ir.OpRotateRight, x, n) }

func (b *irb) shiftBy(op ir.Opcode, x, count Value) Value {
	if x.t.Kind == ir.VectorKind {
		return b.emit(ir.Instruction{Op: op, Type: x.t, Bits: x.t.LaneBits, A: int(x.id), B: int(count.id)}, x.t)
	}
	return b.emit(ir.Instruction{Op: op, Bits: x.t.LaneBits, A: int(x.id), B: int(count.id)}, x.t)
}

func (b *irb) ShiftLeftBy(x, n Value) Value  { return b.shiftBy(ir.OpShiftLeftBy, x, n) }
func (b *irb) ShiftRightBy(x, n Value) Value { return b.shiftBy(ir.OpShiftRightBy, x, n) }
func (b *irb) ShiftRightArithmeticBy(x, n Value) Value {
	return b.shiftBy(ir.OpShiftRightArithmeticBy, x, n)
}
func (b *irb) RotateRightBy(x, n Value) Value { return b.shiftBy(ir.OpRotateRightBy, x, n) }

// CastUnsigned truncates or zero-extends to bits; a value of that width is
// returned as is.
func (b *irb) CastUnsigned(x Value, bits uint8) Value {
	if x.t.LaneBits == bits {
		return x
	}
	return b.emit(ir.Instruction{Op: ir.OpCastUnsigned, Bits: bits, A: int(x.id)}, scalar(bits))
}

// SignExtend sign-extends the low width bits of x to 64 bits.
func (b *irb) SignExtend(x Value, width uint8) Value {
	return b.emit(ir.Instruction{Op: ir.OpSignExtend, Bits: 64, A: int(x.id), Imm: uint64(width)}, scalar(64))
}

// Comparisons. Signed conditions on operands narrower than 64 bits compare
// sign-extended operands, since predicates read the register image.

func signedCondition(c ir.BranchCondition) bool {
	return c == ir.BranchLess || c == ir.BranchGreaterEqual || c == ir.BranchLessEqual || c == ir.BranchGreater
}

func (b *irb) Compare(x Value, c ir.BranchCondition, y Value) Predicate {
	if x.t != y.t {
		b.fail("Compare of %v and %v", x.t, y.t)
	}
	if x.t.LaneBits < 64 && signedCondition(c) {
		x, y = b.SignExtend(x, x.t.LaneBits), b.SignExtend(y, y.t.LaneBits)
	}
	return Predicate{&ir.PredicateExpr{Kind: ir.PredicateCompare, Condition: c, Value: int(x.id), Other: int(y.id), WithValue: true}}
}

func (b *irb) CompareImmediate(x Value, c ir.BranchCondition, imm int64) Predicate {
	if w := x.t.LaneBits; w < 64 {
		if signedCondition(c) {
			x = b.SignExtend(x, w)
		} else {
			imm = int64(uint64(imm) & (1<<w - 1))
			if imm > 4095 {
				return b.Compare(x, c, b.ConstBits(w, uint64(imm)))
			}
		}
	}
	return Predicate{&ir.PredicateExpr{Kind: ir.PredicateCompare, Condition: c, Value: int(x.id), Immediate: imm}}
}

func (b *irb) IsZero(x Value) Predicate     { return b.CompareImmediate(x, ir.BranchEqual, 0) }
func (b *irb) IsNegative(x Value) Predicate { return b.CompareImmediate(x, ir.BranchLess, 0) }

// CompareValue is 1 when x c y holds and 0 otherwise, at the operands' width.
func (b *irb) CompareValue(x Value, c ir.BranchCondition, y Value) Value {
	if x.t != y.t {
		b.fail("CompareValue of %v and %v", x.t, y.t)
	}
	return b.emit(ir.Instruction{Op: ir.OpCompare, Bits: x.t.LaneBits, A: int(x.id), B: int(y.id), Imm: uint64(c)}, x.t)
}

// PredicateValue is 1 when p holds and 0 otherwise, as a bits-wide scalar.
func (b *irb) PredicateValue(p Predicate, bits uint8) Value {
	memo := map[*ir.PredicateExpr]Value{}
	var eval func(e *ir.PredicateExpr) Value
	eval = func(e *ir.PredicateExpr) Value {
		if v, ok := memo[e]; ok {
			return v
		}
		var v Value
		switch e.Kind {
		case ir.PredicateCompare:
			x := b.valueAt(e.Value)
			var y Value
			if e.WithValue {
				y = b.valueAt(e.Other)
			} else {
				y = b.ConstBits(x.t.LaneBits, uint64(e.Immediate))
			}
			v = b.CastUnsigned(b.CompareValue(x, e.Condition, y), bits)
		case ir.PredicateNot:
			v = b.Xor(eval(e.Left), b.ConstBits(bits, 1))
		case ir.PredicateAnd:
			v = b.And(eval(e.Left), eval(e.Right))
		case ir.PredicateOr:
			v = b.Or(eval(e.Left), eval(e.Right))
		}
		memo[e] = v
		return v
	}
	return eval(p.e)
}

// valueAt returns the value of instruction id.
func (b *irb) valueAt(id int) Value {
	ins := &b.ins[id]
	if ins.Type.Kind != ir.ScalarKind && ins.Type.Valid() {
		return Value{int32(id), ins.Type}
	}
	w := ins.Bits
	if w == 0 {
		w = 64
	}
	return Value{int32(id), scalar(w)}
}

// Memory.

func (b *irb) load(op ir.Opcode, bits uint8, addr Value) Value {
	return b.emit(ir.Instruction{Op: op, Bits: bits, A: int(addr.id)}, scalar(bits))
}

// Load8 returns the byte zero-extended to 64 bits, as the Builder's does.
func (b *irb) Load8(a Value) Value  { return b.load(ir.OpLoad8, 64, a) }
func (b *irb) Load16(a Value) Value { return b.load(ir.OpLoad16, 16, a) }
func (b *irb) Load32(a Value) Value { return b.load(ir.OpLoad32, 32, a) }
func (b *irb) Load64(a Value) Value { return b.load(ir.OpLoad64, 64, a) }

func (b *irb) store(op ir.Opcode, bits uint8, addr, v Value) {
	b.emit(ir.Instruction{Op: op, Bits: bits, A: int(addr.id), B: int(v.id)}, ir.Type{})
}

func (b *irb) Store8(a, v Value)  { b.store(ir.OpStore8, 8, a, v) }
func (b *irb) Store16(a, v Value) { b.store(ir.OpStore16, 16, a, v) }
func (b *irb) Store32(a, v Value) { b.store(ir.OpStore32, 32, a, v) }
func (b *irb) Store64(a, v Value) { b.store(ir.OpStore64, 0, a, v) }

func (b *irb) VLoad(t ir.Type, a Value) Value {
	return b.emit(ir.Instruction{Op: ir.OpVLoad, Type: t, Bits: t.LaneBits, A: int(a.id)}, t)
}

func (b *irb) VStore(a, v Value) {
	b.emit(ir.Instruction{Op: ir.OpVStore, Type: v.t, Bits: v.t.LaneBits, A: int(a.id), B: int(v.id)}, ir.Type{})
}

// Atomics (sequentially consistent).

func (b *irb) AtomicLoad(a Value, bits uint8) Value {
	return b.emit(ir.Instruction{Op: ir.OpAtomicLoad, Bits: bits, A: int(a.id)}, scalar(bits))
}

func (b *irb) AtomicStore(a, v Value) {
	b.emit(ir.Instruction{Op: ir.OpAtomicStore, Bits: v.t.LaneBits, A: int(a.id), B: int(v.id)}, ir.Type{})
}

func (b *irb) atomic(op ir.Opcode, a, v Value) Value {
	return b.emit(ir.Instruction{Op: op, Bits: v.t.LaneBits, A: int(a.id), B: int(v.id)}, v.t)
}

func (b *irb) AtomicAdd(a, v Value) Value  { return b.atomic(ir.OpAtomicAdd, a, v) }
func (b *irb) AtomicAnd(a, v Value) Value  { return b.atomic(ir.OpAtomicAnd, a, v) }
func (b *irb) AtomicOr(a, v Value) Value   { return b.atomic(ir.OpAtomicOr, a, v) }
func (b *irb) AtomicXor(a, v Value) Value  { return b.atomic(ir.OpAtomicXor, a, v) }
func (b *irb) AtomicSwap(a, v Value) Value { return b.atomic(ir.OpAtomicSwap, a, v) }

func (b *irb) AtomicCompareSwap(a, expected, replacement Value) Value {
	return b.emit(ir.Instruction{Op: ir.OpAtomicCompareSwap, Bits: expected.t.LaneBits, A: int(a.id), B: int(expected.id), C: int(replacement.id)}, expected.t)
}

func (b *irb) Fence() { b.emit(ir.Instruction{Op: ir.OpFence}, ir.Type{}) }

// Floating point (32- or 64-bit bit patterns, or float-lane vectors).

func (b *irb) FAdd(x, y Value) Value { return b.binary(ir.OpFAdd, x, y) }
func (b *irb) FSub(x, y Value) Value { return b.binary(ir.OpFSub, x, y) }
func (b *irb) FMul(x, y Value) Value { return b.binary(ir.OpFMul, x, y) }
func (b *irb) FDiv(x, y Value) Value { return b.binary(ir.OpFDiv, x, y) }
func (b *irb) FMin(x, y Value) Value { return b.binary(ir.OpFMin, x, y) }
func (b *irb) FMax(x, y Value) Value { return b.binary(ir.OpFMax, x, y) }
func (b *irb) FSqrt(x Value) Value   { return b.unary(ir.OpFSqrt, x) }

func (b *irb) FMA(x, y, addend Value) Value {
	return b.emit(ir.Instruction{Op: ir.OpFMA, Bits: x.t.LaneBits, A: int(x.id), B: int(y.id), C: int(addend.id)}, x.t)
}

// FNeg and FAbs flip or clear the sign bit, as the Builder expands them.
func (b *irb) FNeg(x Value) Value {
	w := x.t.LaneBits
	return b.Xor(x, b.ConstBits(w, 1<<(w-1)))
}

func (b *irb) FAbs(x Value) Value {
	w := x.t.LaneBits
	return b.And(x, b.ConstBits(w, 1<<(w-1)-1))
}

func (b *irb) FConvert(x Value, bits uint8) Value {
	return b.emit(ir.Instruction{Op: ir.OpFConvert, Bits: bits, A: int(x.id)}, scalar(bits))
}

func (b *irb) convert(op ir.Opcode, x Value, bits uint8) Value {
	if x.t.Kind == ir.VectorKind {
		return b.emit(ir.Instruction{Op: op, Type: x.t, Bits: bits, A: int(x.id)}, x.t)
	}
	return b.emit(ir.Instruction{Op: op, Bits: bits, A: int(x.id)}, scalar(bits))
}

func (b *irb) FFromSigned(x Value, bits uint8) Value   { return b.convert(ir.OpFFromSigned, x, bits) }
func (b *irb) FFromUnsigned(x Value, bits uint8) Value { return b.convert(ir.OpFFromUnsigned, x, bits) }

// FToSigned and FToUnsigned saturate (ConversionSaturate, the Builder's
// default), as arm64's FCVTZ{S,U} do.
func (b *irb) FToSigned(x Value, bits uint8) Value   { return b.convert(ir.OpFToSigned, x, bits) }
func (b *irb) FToUnsigned(x Value, bits uint8) Value { return b.convert(ir.OpFToUnsigned, x, bits) }

func (b *irb) FCompare(x Value, c ir.FloatCondition, y Value) Value {
	return b.emit(ir.Instruction{Op: ir.OpFCompare, Bits: x.t.LaneBits, A: int(x.id), B: int(y.id), Imm: uint64(c)}, x.t)
}

// The rounding functions are software expansions in the Builder, with no IR
// operation: instructions that need them are emulated in Go.
func (b *irb) unsupported(name string) Value {
	if b.err == nil {
		b.err = fmt.Errorf("%s: %w", name, errUnsupportedOp)
	}
	return Value{}
}

func (b *irb) FFloor(Value) Value       { return b.unsupported("FFloor") }
func (b *irb) FCeil(Value) Value        { return b.unsupported("FCeil") }
func (b *irb) FTrunc(Value) Value       { return b.unsupported("FTrunc") }
func (b *irb) FRound(Value) Value       { return b.unsupported("FRound") }
func (b *irb) FRoundToEven(Value) Value { return b.unsupported("FRoundToEven") }

// Vectors.

func (b *irb) Splat(t ir.Type, s Value) Value {
	return b.emit(ir.Instruction{Op: ir.OpVSplat, Type: t, Bits: t.LaneBits, A: int(s.id)}, t)
}

func (b *irb) ExtractLane(v Value, i uint16) Value {
	t := scalar(v.t.LaneBits)
	return b.emit(ir.Instruction{Op: ir.OpVExtract, Type: t, Bits: v.t.LaneBits, A: int(v.id), Imm: uint64(i)}, t)
}

func (b *irb) InsertLane(v Value, i uint16, s Value) Value {
	return b.emit(ir.Instruction{Op: ir.OpVInsert, Type: v.t, Bits: v.t.LaneBits, A: int(v.id), B: int(s.id), Imm: uint64(i)}, v.t)
}

func (b *irb) ShuffleLanes(x, y Value, lanes []uint16) Value {
	data := make([]byte, len(lanes))
	for i, l := range lanes {
		data[i] = byte(l)
	}
	return b.emit(ir.Instruction{Op: ir.OpVShuffle, Type: x.t, Bits: x.t.LaneBits, A: int(x.id), B: int(y.id), Data: data}, x.t)
}

func (b *irb) BroadcastLane(v Value, i uint16) Value {
	lanes := make([]uint16, v.t.Lanes)
	for j := range lanes {
		lanes[j] = i
	}
	return b.ShuffleLanes(v, v, lanes)
}

func (b *irb) Reinterpret(t ir.Type, v Value) Value {
	return b.emit(ir.Instruction{Op: ir.OpVReinterpret, Type: t, Bits: t.LaneBits, A: int(v.id)}, t)
}

func (b *irb) VCompare(x Value, c ir.BranchCondition, y Value) VMask {
	t := ir.Mask(x.t.Lanes)
	return VMask{b.emit(ir.Instruction{Op: ir.OpVCompare, Type: t, Bits: x.t.LaneBits, A: int(x.id), B: int(y.id), Imm: uint64(c)}, t)}
}

func (b *irb) SelectLanes(m VMask, ifTrue, ifFalse Value) Value {
	t := ifTrue.t
	return b.emit(ir.Instruction{Op: ir.OpSelect, Type: t, Bits: t.LaneBits, A: int(m.v.id), B: int(ifTrue.id), C: int(ifFalse.id)}, t)
}

func (b *irb) MaskVector(t ir.Type, m VMask) Value {
	return b.emit(ir.Instruction{Op: ir.OpVMaskVector, Type: t, Bits: t.LaneBits, A: int(m.v.id)}, t)
}

func (b *irb) widenHalf(op ir.Opcode, v Value, high bool) Value {
	t := ir.Vec(v.t.Lanes/2, v.t.LaneBits*2)
	half := uint64(0)
	if high {
		half = 1
	}
	return b.emit(ir.Instruction{Op: op, Type: t, Bits: t.LaneBits, A: int(v.id), Imm: half}, t)
}

func (b *irb) WidenHalfLanes(v Value, high bool) Value {
	return b.widenHalf(ir.OpVExtendUnsigned, v, high)
}
func (b *irb) WidenHalfLanesSigned(v Value, high bool) Value {
	return b.widenHalf(ir.OpVExtendSigned, v, high)
}

// program finishes the function: it binds labels nothing bound (no edge
// reaches them) to unreachable stubs and assembles the ir.Program.
func (b *irb) program() (*ir.Program, error) {
	if b.open {
		b.fail("function ends in an open block")
	}
	for l, done := range b.bound {
		if !done {
			b.Bind(Label(l))
			b.Return(b.Const(0))
		}
	}
	if b.err != nil {
		return nil, b.err
	}
	n := b.labels
	control := &ir.Control{
		Labels:      make([]bool, n),
		LabelScopes: make([]int, n),
		Params:      make([]int, n),
		ParamBits:   make([][]uint8, n),
		Steps:       b.steps,
	}
	for i := range control.Labels {
		control.Labels[i] = true
	}
	return &ir.Program{
		Instructions: b.ins,
		Control:      control,
		Variables:    b.vars,
		Result:       -1,
		Signature:    b.sig,
	}, nil
}

// predicateValues lists a predicate's operands in first-use order, without
// duplicates, as a TermBranch step's Values.
func predicateValues(root *ir.PredicateExpr) []int {
	var values []int
	seen := map[int]bool{}
	work := []*ir.PredicateExpr{root}
	visited := map[*ir.PredicateExpr]bool{}
	for len(work) != 0 {
		e := work[len(work)-1]
		work = work[:len(work)-1]
		if visited[e] {
			continue
		}
		visited[e] = true
		switch e.Kind {
		case ir.PredicateCompare:
			for i, id := range [3]int{e.Value, e.Other, e.Anchor} {
				if i == 1 && !e.WithValue || i == 2 && !e.HasAnchor || seen[id] {
					continue
				}
				seen[id] = true
				values = append(values, id)
			}
		case ir.PredicateNot:
			work = append(work, e.Left)
		default:
			work = append(work, e.Right, e.Left)
		}
	}
	return values
}

// Type returns the value's IR type.
func (v Value) Type() ir.Type { return v.t }

// stream lowers p, which b built, through s one segment at a time, in
// layout order. It skips the whole-program validation of ir.Seal; with
// Func.CheckSegments the Stream checks every rule as the segments arrive.
func (b *irb) stream(s *compile.Stream, p *ir.Program) (*compile.Unit, error) {
	var seg ir.Segment
	var labels []ir.Label
	first, nextVar := true, 0
	for _, step := range p.Control.Steps {
		if step.IsLabel {
			labels = append(labels, ir.Label(step.Label))
			continue
		}
		// The entry segment binds no label, so the stream's labels are
		// the program's less the entry's (label 0, which no edge enters).
		switch step.Term {
		case ir.TermJump, ir.TermBranch, ir.TermAccess, ir.TermSwitch:
			if step.To >= 0 {
				step.To--
			}
			if step.Other >= 0 {
				step.Other--
			}
			if len(step.Cases) != 0 {
				cases := make([]int, len(step.Cases))
				for i, c := range step.Cases {
					cases[i] = c - 1
				}
				step.Cases = cases
			}
		}
		seg = ir.Segment{Base: step.Start, Code: p.Instructions[step.Start:step.End], Step: step}
		if first {
			seg.Signature, labels, first = p.Signature, labels[:0], false
		}
		for i := range labels {
			labels[i]--
		}
		seg.Labels = labels
		start := nextVar
		for nextVar < len(p.Variables) && p.Variables[nextVar].Declaration < step.End {
			nextVar++
		}
		seg.Variables = p.Variables[start:nextVar]
		if err := s.Segment(&seg); err != nil {
			return nil, err
		}
		labels = labels[:0]
	}
	return s.Unit()
}
