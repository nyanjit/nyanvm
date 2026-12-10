package bt

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Sequences check flag state carried between instructions inside one
// translated block, which single-instruction patterns never exercise: a
// compare's lazy flags read by a conditional compare, whose lazy flags are
// read by a conditional select or left for the exit to materialize.

var flagSetters = []pattern{
	{name: "subs", bits: "x 1 1 01011 00 0 0mmmm 000000 0nnnn 0dddd"},
	{name: "adds", bits: "x 0 1 01011 00 0 0mmmm 000000 0nnnn 0dddd"},
	{name: "subs-imm", bits: "x 1 1 100010 0 0000000xxxxx 0nnnn 0dddd"},
	{name: "ands", bits: "x 11 01010 00 0 0mmmm 000000 0nnnn 0dddd"},
	{name: "ccmp-reg", bits: "x x 1 11010010 0mmmm xxxx 0 0 0nnnn 0 xxxx"},
}

var condCompares = []pattern{
	{name: "ccmp-reg", bits: "x x 1 11010010 0mmmm xxxx 0 0 0nnnn 0 xxxx"},
	{name: "ccmp-imm", bits: "x x 1 11010010 xxxxx xxxx 1 0 0nnnn 0 xxxx"},
}

var condUsers = []pattern{
	{name: "csel", bits: "x x 0 11010100 0mmmm xxxx 0 x 0nnnn 0dddd"},
	{name: "ccmp-imm", bits: "x x 1 11010010 xxxxx xxxx 1 0 0nnnn 0 xxxx"},
	{name: "adc", bits: "x 0 0 11010000 0mmmm 000000 0nnnn 0dddd"},
}

func nativeSeqRun(t *testing.T, seqs [][]uint32, states []nstate) {
	t.Helper()
	const slot = 32 // up to seven instructions and a ret
	size := (len(seqs)*slot + 4095) &^ 4095
	mem, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(mem)
	for i, seq := range seqs {
		for j, insn := range seq {
			binary.LittleEndian.PutUint32(mem[i*slot+4*j:], insn)
		}
		binary.LittleEndian.PutUint32(mem[i*slot+4*len(seq):], 0xd65f03c0)
	}
	if err := unix.Mprotect(mem, unix.PROT_READ|unix.PROT_EXEC); err != nil {
		t.Fatal(err)
	}
	base := uintptr(unsafe.Pointer(&mem[0]))
	for i := range seqs {
		callNative(base+uintptr(i*slot), &states[i])
	}
}

func translatedSeqRun(tr *Translator, seq []uint32, st *nstate) error {
	const pc = 0x1000
	fetch := func(a uint64) (uint32, bool) {
		if a < pc || a >= pc+4*uint64(len(seq)) || a&3 != 0 {
			return 0, false
		}
		return seq[(a-pc)/4], true
	}
	var cpu CPU
	cpu.PermBase = uint64(uintptr(unsafe.Pointer(&scratchPerm[0])))
	cpu.JumpTable = uint64(testCache.TableBase())
	copy(cpu.X[:16], st.X[:])
	cpu.NZCV = st.NZCV
	// The translator may split the sequence (a translation the backend
	// refuses is narrowed down): run blocks until its end.
	end := uint64(pc + 4*len(seq))
	for next := uint64(pc); next != end; {
		if next < pc || next > end {
			return fmt.Errorf("next pc %#x, want %#x", next, end)
		}
		blk, err := tr.Translate(fetch, next)
		if err != nil {
			return err
		}
		next = Enter(blk, &cpu, 0)
		if cpu.Exit != ExitNone {
			return fmt.Errorf("exit %d", cpu.Exit)
		}
	}
	copy(st.X[:], cpu.X[:16])
	st.NZCV = cpu.NZCV
	return nil
}

func TestDiffFlagSequences(t *testing.T) {
	tr, err := NewTranslator()
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(2))
	pick := func(ps []pattern) uint32 { return ps[r.Intn(len(ps))].gen(r) }
	const n = 2000
	var seqs [][]uint32
	var before []nstate
	for len(seqs) < n {
		var seq []uint32
		seq = append(seq, pick(flagSetters), pick(condCompares))
		if r.Intn(2) == 0 {
			seq = append(seq, pick(condCompares))
		}
		if r.Intn(3) != 0 {
			seq = append(seq, pick(condUsers))
		}
		seqs = append(seqs, seq)
		before = append(before, randState(r))
	}
	native := append([]nstate(nil), before...)
	nativeSeqRun(t, seqs, native)
	fails := 0
	for i, seq := range seqs {
		got := before[i]
		if err := translatedSeqRun(tr, seq, &got); err != nil {
			t.Errorf("%s: %v", seqString(seq), err)
		} else if d := diffState(&native[i], &got); d != "" {
			t.Errorf("%s:%s", seqString(seq), d)
		} else {
			continue
		}
		if fails++; fails > 10 {
			t.Fatal("too many failures")
		}
	}
}

func seqString(seq []uint32) string {
	s := ""
	for i, insn := range seq {
		if i > 0 {
			s += "; "
		}
		s += disasm(insn)
	}
	return s
}

// TestDiffCompareConstant compares with constants the translator knows from
// a preceding MOVZ, which must not become unencodable immediates (libc's
// malloc compares with 1<<63).
func TestDiffCompareConstant(t *testing.T) {
	tr, err := NewTranslator()
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(3))
	var seqs [][]uint32
	var before []nstate
	for i := 0; i < 400; i++ {
		hw, imm := uint32(r.Intn(4)), uint32(r.Intn(1<<16))
		if i%4 == 0 {
			hw, imm = 3, 0x8000
		}
		movz := 0xd2800000 | hw<<21 | imm<<5 | 1        // movz x1, #imm, lsl #16*hw
		cmp := uint32(0xeb01001f)                       // cmp x0, x1
		cset := 0x9a9f07e2 | (uint32(r.Intn(14))^1)<<12 // cset x2, cond
		seqs = append(seqs, []uint32{movz, cmp, cset})
		before = append(before, randState(r))
	}
	native := append([]nstate(nil), before...)
	nativeSeqRun(t, seqs, native)
	for i, seq := range seqs {
		got := before[i]
		if err := translatedSeqRun(tr, seq, &got); err != nil {
			t.Fatalf("#%d %x %s: %v", i, seq, seqString(seq), err)
		} else if d := diffState(&native[i], &got); d != "" {
			t.Fatalf("%s:%s", seqString(seq), d)
		}
	}
}
