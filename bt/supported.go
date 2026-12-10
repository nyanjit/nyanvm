package bt

// Supported reports whether the translator handles insn (at pc) itself,
// without compiling anything. Instructions it leaves to Emulate count as
// unsupported.
func Supported(insn uint32, pc uint64) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	k := newBlk(newIRB())
	k.pc = pc
	return k.one(insn)
}
