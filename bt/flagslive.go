package bt

// Flag liveness at block exits. A block that sets NZCV and ends in a branch
// would otherwise materialize and store the flags at every exit; when every
// successor overwrites the flags before reading them, that work is dead.

const (
	flagUse     = iota // reads NZCV (or cannot be classified: assume it does)
	flagDef            // writes NZCV without reading it
	flagNeither        // neither reads nor writes NZCV
)

// flagEffect classifies an instruction's use of NZCV.
func flagEffect(insn uint32) int {
	switch {
	// Data processing, immediate.
	case insn&0x1f000000 == 0x11000000: // add/sub immediate
		if insn&(1<<29) != 0 {
			return flagDef
		}
		return flagNeither
	case insn&0x1f800000 == 0x12000000: // logical immediate
		if field(insn, 29, 2) == 3 {
			return flagDef
		}
		return flagNeither
	case insn&0x1f000000 == 0x10000000, // ADR/ADRP
		insn&0x1f800000 == 0x12800000, // move wide
		insn&0x1f800000 == 0x13000000, // bitfield
		insn&0x1f800000 == 0x13800000: // EXTR
		return flagNeither
	// Data processing, register.
	case insn&0x1f000000 == 0x0a000000: // logical shifted
		if field(insn, 29, 2) == 3 {
			return flagDef
		}
		return flagNeither
	case insn&0x1f000000 == 0x0b000000: // add/sub shifted or extended
		if insn&(1<<29) != 0 {
			return flagDef
		}
		return flagNeither
	case insn&0x1fe00000 == 0x1a000000, // ADC/SBC
		insn&0x1fe00000 == 0x1a400000, // CCMP/CCMN
		insn&0x1fe00000 == 0x1a800000: // conditional select
		return flagUse
	case insn&0x5fe00000 == 0x1ac00000, // data processing 1/2 source
		insn&0x1f000000 == 0x1b000000: // 3 source
		return flagNeither
	// Loads and stores never touch the flags.
	case insn&0x0a000000 == 0x08000000:
		return flagNeither
	// Floating point and SIMD: only compares and conditional ops use flags.
	case insn&0x7f20fc07 == 0x1e202000: // FCMP
		return flagDef
	case insn&0x7f200c00 == 0x1e200400, insn&0x7f200c00 == 0x1e200c00: // FCCMP, FCSEL
		return flagUse
	case insn&0x0e000000 == 0x0e000000:
		return flagNeither
	case insn&0xfffff01f == 0xd503201f: // hints
		return flagNeither
	// Calls and returns: AAPCS64 neither preserves NZCV across a call nor
	// passes values in it, so a call or return ends its liveness.
	case insn&0xfc000000 == 0x94000000, // BL
		insn&0xfffffc1f == 0xd63f0000, // BLR
		insn&0xfffffc1f == 0xd65f0000: // RET
		return flagDef
	}
	return flagUse // branches, system instructions, svc: stop
}

// flagsDeadFrom reports whether NZCV is overwritten before it is read on
// every path starting at pc. It follows unconditional branches and both
// ways of CBZ, CBNZ, TBZ and TBNZ (which do not read the flags), within a
// budget of instructions; anything else that ends the scan counts as a use.
// Every word read is appended to deps: the translation depends on it.
func flagsDeadFrom(fetch Fetch, pc uint64, deps *[]codeWord) bool {
	budget := 32
	return flagsDeadScan(fetch, pc, &budget, 3, deps)
}

func flagsDeadScan(fetch Fetch, pc uint64, budget *int, depth int, deps *[]codeWord) bool {
	for ; *budget > 0; *budget-- {
		insn, ok := fetch(pc)
		if !ok {
			return false
		}
		*deps = append(*deps, codeWord{pc, insn})
		switch {
		case insn&0xfc000000 == 0x14000000: // B
			pc += uint64(sext(field(insn, 0, 26), 26) << 2)
			continue
		case insn&0x7e000000 == 0x34000000, insn&0x7e000000 == 0x36000000: // CB(N)Z, TB(N)Z
			if depth == 0 {
				return false
			}
			var target uint64
			if insn&0x7e000000 == 0x34000000 {
				target = pc + uint64(sext(field(insn, 5, 19), 19)<<2)
			} else {
				target = pc + uint64(sext(field(insn, 5, 14), 14)<<2)
			}
			*budget--
			if !flagsDeadScan(fetch, target, budget, depth-1, deps) {
				return false
			}
			pc += 4
			continue
		}
		switch flagEffect(insn) {
		case flagDef:
			return true
		case flagUse:
			return false
		}
		pc += 4
	}
	return false
}

// flagsDeadAfter reports whether the flags are dead at every one of succs.
func (k *blk) flagsDeadAfter(succs ...uint64) bool {
	if k.fetch == nil {
		return false
	}
	for _, s := range succs {
		if !flagsDeadFrom(k.fetch, s, &k.deps) {
			return false
		}
	}
	return true
}
