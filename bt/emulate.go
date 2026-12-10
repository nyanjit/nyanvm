package bt

import (
	"math"
	"time"
)

// Emulate runs an instruction the translator leaves to Go: rare system
// register reads and cache maintenance. It returns false for an undefined
// instruction.
func Emulate(c *CPU, insn uint32) bool {
	switch {
	case insn&0xfff00000 == 0xd5300000: // MRS
		r := insn & 31
		var v uint64
		switch (insn >> 5) & 0x7fff {
		case 0x5801: // CTR_EL0: 64-byte lines, IDC/DIC clear
			v = 0x8444c004
		case 0x5807: // DCZID_EL0: DC ZVA prohibited
			v = 1 << 4
		case 0x4000: // MIDR_EL1 (the kernel emulates it at EL0)
			v = 0x410fd490
		case 0x4005: // MPIDR_EL1
			v = 0x80000000
		case 0x4006: // REVIDR_EL1
			v = 0
		case 0x5f00: // CNTFRQ_EL0
			v = 1_000_000_000
		case 0x5f01, 0x5f02, 0x5f05, 0x5f06: // CNTPCT_EL0, CNTVCT_EL0 and self-synchronized forms
			v = uint64(time.Now().UnixNano())
		default:
			if (insn>>19)&3 == 3 && (insn>>16)&7 == 0 && (insn>>12)&15 == 0 {
				// ID registers (op0=3 op1=0 CRn=0) read as zero: no features.
				v = 0
			} else {
				return false
			}
		}
		if r != 31 {
			c.X[r] = v
		}
	case insn&0xfff80000 == 0xd5080000: // SYS: DC/IC maintenance
		// Translations are dropped on protection changes; cache maintenance
		// itself needs nothing.
	case insn&0xff207c00 == 0x1e204000 && frintOp(insn) >= 0:
		emulateFRINT(c, insn)
	case insn&0x7f20fc00 == 0x1e200000 && fcvtRounding(insn) != nil:
		emulateFCVT(c, insn)
	case insn&0x0a000000 == 0x08000000, insn&0x1c000000 == 0x14000000:
		return false // loads and stores, branches and system: not here
	default:
		// Register-only instructions the translator leaves out but the
		// interpreter implements.
		x := interp{c: c, pc: c.PC}
		if x.step(insn) != stepNext {
			return false
		}
	}
	c.PC += 4
	return true
}

// The FP rounding instructions have no IR operation (the translator leaves
// them here): FRINT{N,P,M,Z,A,X,I} and FCVT{N,P,M,A}{S,U}. FRINTX and FRINTI
// use the current rounding mode, which is round to nearest, ties to even.

// frintOp returns FRINT's opcode (insn bits 20:15), or -1 for another
// FP data-processing (1 source) instruction or an unsupported type.
func frintOp(insn uint32) int {
	if t := (insn >> 22) & 3; t > 1 {
		return -1
	}
	switch op := int((insn >> 15) & 63); op {
	case 8, 9, 10, 11, 12, 14, 15:
		return op
	}
	return -1
}

func roundBy(op int) func(float64) float64 {
	switch op {
	case 9:
		return math.Ceil
	case 10:
		return math.Floor
	case 11:
		return math.Trunc
	case 12:
		return math.Round // ties away from zero
	}
	return math.RoundToEven
}

func emulateFRINT(c *CPU, insn uint32) {
	n, d := (insn>>5)&31, insn&31
	round := roundBy(frintOp(insn))
	var bits uint64
	if (insn>>22)&3 == 0 {
		x := math.Float32frombits(uint32(c.V[n][0]))
		bits = uint64(math.Float32bits(float32(roundFloat(float64(x), round))))
	} else {
		bits = math.Float64bits(roundFloat(math.Float64frombits(c.V[n][0]), round))
	}
	c.V[d] = [2]uint64{bits, 0}
}

// roundFloat rounds x to an integral value, keeping NaNs, infinities and
// the sign of zero.
func roundFloat(x float64, round func(float64) float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	r := round(x)
	if r == 0 {
		return math.Copysign(0, x)
	}
	return r
}

// fcvtRounding returns the rounding of an FCVT{N,P,M,A}{S,U} instruction,
// or nil for another conversion or type.
func fcvtRounding(insn uint32) func(float64) float64 {
	if t := (insn >> 22) & 3; t > 1 {
		return nil
	}
	rmode, opcode := (insn>>19)&3, (insn>>16)&7
	switch {
	case (opcode == 4 || opcode == 5) && rmode == 0:
		return math.Round // FCVTA: ties away
	case opcode <= 1 && rmode == 0:
		return math.RoundToEven // FCVTN
	case opcode <= 1 && rmode == 1:
		return math.Ceil // FCVTP
	case opcode <= 1 && rmode == 2:
		return math.Floor // FCVTM
	}
	return nil
}

func emulateFCVT(c *CPU, insn uint32) {
	n, d := (insn>>5)&31, insn&31
	var x float64
	if (insn>>22)&3 == 0 {
		x = float64(math.Float32frombits(uint32(c.V[n][0])))
	} else {
		x = math.Float64frombits(c.V[n][0])
	}
	r := fcvtRounding(insn)(x)
	v := fcvtSat(r, insn>>31 != 0, (insn>>16)&1 != 0)
	if d != 31 {
		c.X[d] = v
	}
}

// fcvtSat converts an integral (already rounded) r to a 32- or 64-bit
// integer as FCVT* do: NaN gives 0, out-of-range values saturate.
func fcvtSat(r float64, is64, unsigned bool) uint64 {
	var v uint64
	switch {
	case math.IsNaN(r):
		v = 0
	case unsigned:
		max := float64(math.MaxUint32)
		if is64 {
			max = math.MaxUint64
		}
		switch {
		case r <= 0:
			v = 0
		case r >= max:
			v = uint64(max)
			if is64 {
				v = math.MaxUint64
			}
		default:
			v = uint64(r)
		}
	default:
		lo, hi := float64(math.MinInt32), float64(math.MaxInt32)
		if is64 {
			lo, hi = math.MinInt64, math.MaxInt64
		}
		switch {
		case r <= lo:
			v = uint64(int64(lo))
		case r >= hi:
			v = uint64(int64(math.MaxInt64))
			if !is64 {
				v = math.MaxInt32
			}
		default:
			v = uint64(int64(r))
		}
		if !is64 {
			v &= 0xffffffff
		}
	}
	return v
}
