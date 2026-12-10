package bt

func sext(v uint32, bitsN uint) int64 {
	return int64(v) << (64 - bitsN) >> (64 - bitsN)
}

// branch translates a control-transfer or exception instruction. It returns
// handled=false for other instructions. A handled instruction always ends
// the block.
func (k *blk) branch(insn uint32) (handled bool) {
	handled = k.branch1(insn)
	if handled {
		k.ended = true
	}
	return handled
}

func (k *blk) branch1(insn uint32) bool {
	b := k.b
	pc := k.pc
	switch {
	case insn&0x7c000000 == 0x14000000: // B, BL
		target := pc + uint64(sext(field(insn, 0, 26), 26)<<2)
		if insn>>31 != 0 { // BL: a jump that sets the link register
			k.setX(30, k.lit(pc+4), true)
		}
		k.endJump(target)
		return true
	case insn&0xff000010 == 0x54000000: // B.cond
		target := pc + uint64(sext(field(insn, 5, 19), 19)<<2)
		k.endCond(k.condPred(field(insn, 0, 4)), target)
		return true
	case insn&0x7e000000 == 0x34000000: // CBZ, CBNZ
		target := pc + uint64(sext(field(insn, 5, 19), 19)<<2)
		v := k.narrow(k.rd(rd(insn), sf(insn)), sf(insn))
		p := b.IsZero(v)
		if field(insn, 24, 1) != 0 {
			p = p.Not()
		}
		k.endCond(p, target)
		return true
	case insn&0x7e000000 == 0x36000000: // TBZ, TBNZ
		target := pc + uint64(sext(field(insn, 5, 14), 14)<<2)
		bit := uint8(field(insn, 31, 1)<<5 | field(insn, 19, 5))
		v := b.And(k.x(rd(insn)), k.lit(1<<bit))
		p := b.IsZero(v)
		if field(insn, 24, 1) != 0 {
			p = p.Not()
		}
		k.endCond(p, target)
		return true
	case insn&0xffdffc1f == 0xd61f0000: // BR, BLR (bit 21)
		target := k.x(rn(insn))
		if field(insn, 21, 1) != 0 {
			k.endCall(target)
			return true
		}
		k.leave(ExitNone, target)
		return true
	case insn&0xfffffc1f == 0xd65f0000: // RET
		k.endReturn(k.x(rn(insn)))
		return true
	case insn&0xffe0001f == 0xd4000001: // SVC (Linux ignores the immediate)
		k.leave(ExitSyscall, k.lit(pc+4))
		return true
	case insn&0xffe0001f == 0xd4200000: // BRK
		k.exitInsn(ExitBreak, insn, pc)
		return true
	}
	return false
}

// condBranch ends the block with a two-way branch.
func (k *blk) condBranch(p Predicate, target uint64) {
	b := k.b
	k.writebackTo(k.pc+4, target)
	taken := b.NewLabel()
	b.Branch(p, taken)
	k.exitWith(ExitNone, k.lit(k.pc+4))
	b.Bind(taken)
	k.exitWith(ExitNone, k.lit(target))
}

// system translates hints, barriers and system register moves. ok=false for
// instructions it leaves to the emulator or that are undefined.
func (k *blk) system(insn uint32) (ok bool) {
	b := k.b
	switch {
	case insn&0xfffff01f == 0xd503201f: // HINT (NOP, YIELD, BTI, PAC hints, ...)
		return true
	case insn&0xfffff0ff == 0xd503309f, insn&0xfffff0ff == 0xd50330bf: // DSB, DMB
		b.Fence()
		return true
	case insn&0xfffff0ff == 0xd50330df: // ISB
		return true
	case insn&0xfffff0ff == 0xd503305f: // CLREX
		b.Store64(k.cpuAddr(offExclA), k.lit(^uint64(0)))
		return true
	case insn&0xfff00000 == 0xd5300000 || insn&0xfff00000 == 0xd5100000: // MRS, MSR (register)
		read := field(insn, 21, 1) != 0
		sysreg := field(insn, 5, 15) // o0:op1:CRn:CRm:op2
		t := rd(insn)
		var off uint64
		switch sysreg {
		case 0x5e82: // TPIDR_EL0: op0=3 op1=3 CRn=13 CRm=0 op2=2
			off = offTPIDR
		case 0x5a10: // NZCV
			if read {
				k.setX(t, k.packedFlags(), true)
			} else {
				k.setFlagsPacked(b.And(k.x(t), k.lit(0xf0000000)))
			}
			return true
		case 0x5a20: // FPCR
			off = offFPCR
		case 0x5a21: // FPSR
			off = offFPSR
		default:
			return false
		}
		if read {
			k.setX(t, b.Load64(k.cpuAddr(off)), true)
		} else {
			b.Store64(k.cpuAddr(off), k.x(t))
		}
		return true
	}
	return false
}
