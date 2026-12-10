package bt

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/arch/arm64/arm64asm"
	"golang.org/x/sys/unix"
)

// nstate is the register state the native trampoline loads and stores.
type nstate struct {
	X    [16]uint64
	NZCV uint64
	_    uint64
	V    [32][2]uint64
}

func callNative(code uintptr, st *nstate)

// pattern is an encoding in ARM ARM notation, most significant bit first,
// 32 characters after removing spaces:
//
//	0, 1   fixed bits
//	d n m a  a GPR field limited to x0-x15 (the top bit of the 5 is 0)
//	D N M A  a SIMD&FP register field, any of v0-v31
//	other  random bits
type pattern struct {
	mem bool // x0 points at scratch memory, reset before each run
	// raw skips the arm64asm decode filter, for encodings it does not know
	// (LSE); valid must then exclude everything unallocated.
	raw  bool
	name string
	bits string
	// valid filters encodings the pattern over-generates; nil accepts all
	// that arm64asm decodes.
	valid func(insn uint32) bool
}

func (p pattern) gen(r *rand.Rand) uint32 {
	bits := strings.ReplaceAll(p.bits, " ", "")
	if len(bits) != 32 {
		panic(fmt.Sprintf("%s: pattern has %d bits", p.name, len(bits)))
	}
	var insn uint32
	for i, c := range bits {
		pos := 31 - i
		var bit uint32
		switch c {
		case '0':
		case '1':
			bit = 1
		default:
			bit = uint32(r.Intn(2))
		}
		insn |= bit << pos
	}
	// GPR fields: clear the top bit of each 5-bit field.
	for _, f := range []byte("dnma") {
		if idx := strings.IndexByte(bits, f); idx >= 0 {
			insn &^= 1 << (31 - idx)
		}
	}
	return insn
}

var specials = []uint64{
	0, 1, 2, 0x7f, 0x80, 0xff, 0x7fff, 0x8000, 0xffff, 0x7fffffff, 0x80000000, 0xffffffff,
	0x7fffffffffffffff, 0x8000000000000000, 0xffffffffffffffff,
	math.Float64bits(1.0), math.Float64bits(-2.5), math.Float64bits(math.Inf(1)), math.Float64bits(math.NaN()),
	math.Float64bits(1e-310), uint64(math.Float32bits(1.5)), uint64(math.Float32bits(float32(math.Inf(-1)))),
	uint64(math.Float32bits(float32(math.NaN()))), uint64(math.Float32bits(3e-40)),
	uint64(math.Float32bits(2.5))<<32 | uint64(math.Float32bits(-0.0)),
}

func randWord(r *rand.Rand) uint64 {
	switch r.Intn(4) {
	case 0:
		return specials[r.Intn(len(specials))]
	case 1:
		return uint64(r.Intn(256))
	}
	return r.Uint64()
}

func randState(r *rand.Rand) nstate {
	var s nstate
	for i := range s.X {
		s.X[i] = randWord(r)
	}
	for i := range s.V {
		s.V[i][0], s.V[i][1] = randWord(r), randWord(r)
	}
	s.NZCV = uint64(r.Intn(16)) << 28
	return s
}

// nativeRun executes insns, one per call, from a fresh executable page.
func nativeRun(t *testing.T, insns []uint32, states []nstate) {
	t.Helper()
	size := (len(insns)*8 + 4095) &^ 4095
	mem, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(mem)
	for i, insn := range insns {
		binary.LittleEndian.PutUint32(mem[i*8:], insn)
		binary.LittleEndian.PutUint32(mem[i*8+4:], 0xd65f03c0) // ret
	}
	if err := unix.Mprotect(mem, unix.PROT_READ|unix.PROT_EXEC); err != nil {
		t.Fatal(err)
	}
	base := uintptr(unsafe.Pointer(&mem[0]))
	for i := range insns {
		callNative(base+uintptr(i*8), &states[i])
	}
}

// scratch is memory the LSE patterns operate on, at the same address in
// native and translated runs: translated code runs with mem = 0 and a
// permission table that maps only this page.
var scratch = func() []byte {
	b, err := unix.Mmap(-1, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		panic(err)
	}
	return b
}()

var scratchPerm = func() []byte {
	// A permission table covering the whole guest window would be huge; the
	// test window is the identity map, so give the table one byte per page
	// of the scratch page's index range via a sparse mapping.
	n := int(uint64(1) << 39 >> 12)
	b, err := unix.Mmap(-1, 0, n, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_NORESERVE)
	if err != nil {
		panic(err)
	}
	page := (uint64(uintptr(unsafe.Pointer(&scratch[0]))) & (1<<39 - 1)) >> 12
	b[page] = PermRead | PermWrite
	return b
}()

// translatedRun executes one instruction through the translator.
func translatedRun(t *testing.T, tr *Translator, insn uint32, st *nstate) error {
	const pc = 0x1000
	fetch := func(a uint64) (uint32, bool) { return insn, a == pc }
	blk, err := tr.Translate(fetch, pc)
	if err != nil {
		return err
	}
	var cpu CPU
	cpu.PermBase = uint64(uintptr(unsafe.Pointer(&scratchPerm[0])))
	cpu.JumpTable = uint64(testCache.TableBase())
	copy(cpu.X[:16], st.X[:])
	cpu.NZCV = st.NZCV
	cpu.V = st.V
	// The window base is the scratch page's address minus its masked
	// offset, so guest address = host address for the scratch page.
	sp := uint64(uintptr(unsafe.Pointer(&scratch[0])))
	next := Enter(blk, &cpu, uintptr(sp-(sp&(1<<39-1))))
	if cpu.Exit == ExitEmulate {
		// Left to Go, as the platform does.
		cpu.Exit, cpu.PC = ExitNone, next
		if !Emulate(&cpu, uint32(cpu.ExitInsn)) {
			return fmt.Errorf("emulation failed")
		}
		next = cpu.PC
	}
	if cpu.Exit != ExitNone {
		return fmt.Errorf("exit %d", cpu.Exit)
	}
	if next != pc+4 {
		return fmt.Errorf("next pc %#x", next)
	}
	copy(st.X[:], cpu.X[:16])
	st.NZCV = cpu.NZCV
	st.V = cpu.V
	return nil
}

// interpretedRun executes one instruction on the interpreter. It reports
// false when the interpreter does not implement the instruction.
func interpretedRun(insn uint32, st *nstate) (bool, error) {
	const pc = 0x1000
	fetch := func(a uint64) (uint32, bool) { return insn, a == pc }
	var cpu CPU
	copy(cpu.X[:16], st.X[:])
	cpu.NZCV = st.NZCV
	cpu.V = st.V
	sp := uint64(uintptr(unsafe.Pointer(&scratch[0])))
	mem := unsafe.Add(unsafe.Pointer(&scratch[0]), -int(sp&(1<<39-1)))
	next, stop := Interpret(&cpu, mem, unsafe.Pointer(&scratchPerm[0]), fetch, pc, nil)
	switch {
	case stop == Unsupported && next == pc:
		return false, nil
	case stop != Stepped:
		return true, fmt.Errorf("stop %d exit %d", stop, cpu.Exit)
	case next != pc+4:
		return true, fmt.Errorf("next pc %#x", next)
	}
	copy(st.X[:], cpu.X[:16])
	st.NZCV = cpu.NZCV
	st.V = cpu.V
	return true, nil
}

func disasm(insn uint32) string {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], insn)
	inst, err := arm64asm.Decode(b[:])
	if err != nil {
		return "?"
	}
	return arm64asm.GNUSyntax(inst)
}

func diffState(a, b *nstate) string {
	var sb strings.Builder
	for i := range a.X {
		if a.X[i] != b.X[i] {
			fmt.Fprintf(&sb, " x%d: native %#x translated %#x;", i, a.X[i], b.X[i])
		}
	}
	if a.NZCV != b.NZCV {
		fmt.Fprintf(&sb, " nzcv: native %#x translated %#x;", a.NZCV, b.NZCV)
	}
	for i := range a.V {
		if a.V[i] != b.V[i] {
			fmt.Fprintf(&sb, " v%d: native %016x%016x translated %016x%016x;", i, a.V[i][1], a.V[i][0], b.V[i][1], b.V[i][0])
		}
	}
	return sb.String()
}

// runPatterns checks n random encodings of each pattern against hardware.
func runPatterns(t *testing.T, pats []pattern, n int) {
	tr, err := NewTranslator()
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(1))
	for _, p := range pats {
		t.Run(p.name, func(t *testing.T) {
			var insns []uint32
			var before []nstate
			for tries := 0; len(insns) < n && tries < n*20; tries++ {
				insn := p.gen(r)
				var b [4]byte
				binary.LittleEndian.PutUint32(b[:], insn)
				if _, err := arm64asm.Decode(b[:]); err != nil && !p.raw {
					continue
				}
				if p.valid != nil && !p.valid(insn) {
					continue
				}
				insns = append(insns, insn)
				before = append(before, randState(r))
			}
			if len(insns) == 0 {
				t.Fatal("pattern generated no valid encodings")
			}
			mnems := map[string]bool{}
			for _, insn := range insns {
				if f := strings.Fields(disasm(insn)); len(f) > 0 {
					mnems[f[0]] = true
				}
			}
			names := make([]string, 0, len(mnems))
			for m := range mnems {
				names = append(names, m)
			}
			sort.Strings(names)
			t.Logf("%d encodings: %s", len(insns), strings.Join(names, " "))
			if p.mem {
				for i := range before {
					before[i].X[0] = uint64(uintptr(unsafe.Pointer(&scratch[0])))
				}
			}
			native := append([]nstate(nil), before...)
			var nativeMem [][8]uint64
			for i := range insns {
				if p.mem {
					fillScratch(int64(i))
				}
				nativeRun(t, insns[i:i+1], native[i:i+1])
				nativeMem = append(nativeMem, scratchWords())
			}
			fails, declined := 0, 0
			for i, insn := range insns {
				got := before[i]
				if p.mem {
					fillScratch(int64(i))
				}
				if err := translatedRun(t, tr, insn, &got); err != nil {
					t.Errorf("%08x %s: %v", insn, disasm(insn), err)
					fails++
				} else if d := diffState(&native[i], &got); d != "" {
					t.Errorf("%08x %s:%s", insn, disasm(insn), d)
					fails++
				} else if p.mem && scratchWords() != nativeMem[i] {
					t.Errorf("%08x %s: memory: native %x translated %x", insn, disasm(insn), nativeMem[i], scratchWords())
					fails++
				}
				// The interpreter, on the same state and memory.
				got = before[i]
				if p.mem {
					fillScratch(int64(i))
				}
				switch ran, err := interpretedRun(insn, &got); {
				case !ran:
					declined++
				case err != nil:
					t.Errorf("%08x %s: interpreter: %v", insn, disasm(insn), err)
					fails++
				default:
					if d := diffState(&native[i], &got); d != "" {
						t.Errorf("%08x %s: interpreter:%s", insn, disasm(insn), d)
						fails++
					} else if p.mem && scratchWords() != nativeMem[i] {
						t.Errorf("%08x %s: interpreter memory: native %x got %x", insn, disasm(insn), nativeMem[i], scratchWords())
						fails++
					}
				}
				if fails >= 5 {
					t.Fatalf("stopping after %d failures", fails)
				}
			}
			t.Logf("interpreter declined %d of %d", declined, len(insns))
		})
	}
}

// Integer data processing.
var intPatterns = []pattern{
	{name: "addsub-imm", bits: "x xx 100010 x xxxxxxxxxxxx 0nnnn 0dddd"},
	{name: "logical-imm", bits: "x xx 100100 x xxxxxx xxxxxx 0nnnn 0dddd", valid: func(i uint32) bool {
		size := uint(32)
		if i>>31 != 0 {
			size = 64
		} else if field(i, 22, 1) != 0 {
			return false
		}
		_, ok := decodeBitMasks(field(i, 22, 1), field(i, 10, 6), field(i, 16, 6), true, size)
		return ok
	}},
	{name: "movewide", bits: "x xx 100101 xx xxxxxxxxxxxxxxxx 0dddd", valid: func(i uint32) bool { return field(i, 29, 2) != 1 && (i>>31 != 0 || field(i, 22, 1) == 0) }},
	{name: "bitfield", bits: "x xx 100110 x xxxxxx xxxxxx 0nnnn 0dddd", valid: func(i uint32) bool {
		return field(i, 29, 2) != 3 && field(i, 22, 1) == i>>31 && (i>>31 != 0 || (field(i, 16, 6) < 32 && field(i, 10, 6) < 32))
	}},
	{name: "extr", bits: "x 00 100111 x 0 0mmmm xxxxxx 0nnnn 0dddd", valid: func(i uint32) bool { return field(i, 22, 1) == i>>31 && (i>>31 != 0 || field(i, 10, 6) < 32) }},
	{name: "logical-reg", bits: "x xx 01010 xx x 0mmmm xxxxxx 0nnnn 0dddd", valid: func(i uint32) bool { return i>>31 != 0 || field(i, 10, 6) < 32 }},
	{name: "addsub-shifted", bits: "x xx 01011 xx 0 0mmmm xxxxxx 0nnnn 0dddd", valid: func(i uint32) bool { return field(i, 22, 2) != 3 && (i>>31 != 0 || field(i, 10, 6) < 32) }},
	{name: "addsub-extended", bits: "x xx 01011 00 1 0mmmm xxx xxx 0nnnn 0dddd", valid: func(i uint32) bool { return field(i, 10, 3) <= 4 }},
	{name: "adc-sbc", bits: "x xx 11010000 0mmmm 000000 0nnnn 0dddd"},
	{name: "ccmp-reg", bits: "x x 1 11010010 0mmmm xxxx 0 0 0nnnn 0 xxxx"},
	{name: "ccmp-imm", bits: "x x 1 11010010 xxxxx xxxx 1 0 0nnnn 0 xxxx"},
	{name: "csel", bits: "x x 0 11010100 0mmmm xxxx 0 x 0nnnn 0dddd"},
	{name: "dp2", bits: "x 0 0 11010110 0mmmm 00 xx xx 0nnnn 0dddd", valid: func(i uint32) bool {
		op := field(i, 10, 6)
		return op == 2 || op == 3 || (op >= 8 && op <= 11)
	}},
	{name: "dp1", bits: "x 1 0 11010110 00000 000 xxx 0nnnn 0dddd", valid: func(i uint32) bool {
		op := field(i, 10, 6)
		return op <= 5 && !(op == 3 && i>>31 == 0)
	}},
	{name: "madd", bits: "x 00 11011 000 0mmmm x 0aaaa 0nnnn 0dddd"},
	{name: "mull", bits: "1 00 11011 x01 0mmmm x 0aaaa 0nnnn 0dddd"},
	{name: "mulh", bits: "1 00 11011 x10 0mmmm 0 11111 0nnnn 0dddd"},
}

func TestDiffInteger(t *testing.T) { runPatterns(t, intPatterns, 300) }

func fmovGPValid(i uint32) bool {
	sfb, typ, rmode := i>>31, field(i, 22, 2), field(i, 19, 2)
	return (rmode == 0 && typ == 0 && sfb == 0) || (rmode == 0 && typ == 1 && sfb == 1) || (rmode == 1 && typ == 2 && sfb == 1)
}

// Scalar floating point.
var fpPatterns = []pattern{
	{name: "fcvt-precision", bits: "0 0 0 11110 xx 1 0001 xx 10000 NNNNN DDDDD", valid: func(i uint32) bool {
		src, dst := field(i, 22, 2), field(i, 15, 2)
		return src != dst && src != 2 && dst != 2
	}},
	{name: "cvt-fixed", bits: "x 0 0 11110 0x 0 x x 00 x xxxxxx 0nnnn DDDDD", valid: func(i uint32) bool {
		rm := field(i, 19, 2)
		op := field(i, 17, 2)
		if !(rm == 0 && op == 1 || rm == 3 && op == 0) || (i>>31 == 0 && field(i, 15, 1) == 0) {
			return false
		}
		if rm == 3 { // FCVTZ: Rd is the general register, Rn the FP one
			return field(i, 0, 5) < 16
		}
		return true
	}},
	{name: "fmov-to-fp", bits: "x 0 0 11110 xx 1 xx 111 000000 0nnnn DDDDD", valid: fmovGPValid},
	{name: "fmov-from-fp", bits: "x 0 0 11110 xx 1 xx 110 000000 NNNNN 0dddd", valid: fmovGPValid},
	{name: "cvtf", bits: "x 0 0 11110 0x 1 00 01x 000000 0nnnn DDDDD"},
	{name: "fcvt-int", bits: "x 0 0 11110 0x 1 xx 00x 000000 NNNNN 0dddd"},
	{name: "fcvta-int", bits: "x 0 0 11110 0x 1 00 10x 000000 NNNNN 0dddd"},
	{name: "fp1", bits: "0 0 0 11110 0x 1 00 xxxx 10000 NNNNN DDDDD", valid: func(i uint32) bool {
		op := field(i, 15, 6)
		return op <= 3 || (op == 4 && field(i, 22, 2) == 1) || (op == 5 && field(i, 22, 2) == 0) || (op >= 8 && op <= 15 && op != 13)
	}},
	{name: "fcmp", bits: "0 0 0 11110 0x 1 MMMMM 00 1000 NNNNN xx 000"},
	{name: "fmov-imm", bits: "0 0 0 11110 0x 1 xxxxxxxx 100 00000 DDDDD"},
	{name: "fccmp", bits: "0 0 0 11110 0x 1 MMMMM xxxx 01 NNNNN x xxxx"},
	{name: "fp2", bits: "0 0 0 11110 0x 1 MMMMM xxxx 10 NNNNN DDDDD", valid: func(i uint32) bool { return field(i, 12, 4) <= 8 }},
	{name: "fcsel", bits: "0 0 0 11110 0x 1 MMMMM xxxx 11 NNNNN DDDDD"},
	{name: "fp3", bits: "0 0 0 11111 0x x MMMMM x AAAAA NNNNN DDDDD"},
}

func TestDiffFP(t *testing.T) { runPatterns(t, fpPatterns, 300) }

// testCache provides an empty jump table: translated code never chains.
var testCache = NewCache()

func fillScratch(seed int64) {
	r := rand.New(rand.NewSource(seed))
	for i := 0; i < 64; i += 8 {
		binary.LittleEndian.PutUint64(scratch[i:], randWord(r))
	}
}

func scratchWords() (w [8]uint64) {
	for i := range w {
		w[i] = binary.LittleEndian.Uint64(scratch[i*8:])
	}
	return w
}

func supported(i uint32) bool { return Supported(i, 0x1000) }

// Advanced SIMD (register forms; the structure loads and stores are covered
// end to end).
var simdPatterns = []pattern{
	{name: "sli-sri", bits: "0 x 1 011110 xxxx xxx 010x0 1 NNNNN DDDDD", valid: func(i uint32) bool {
		immh := field(i, 19, 4)
		return immh != 0 && (immh < 8 || field(i, 30, 1) == 1)
	}},
	{name: "rbit-vec", bits: "0 x 1 01110 01 10000 00101 10 NNNNN DDDDD"},
	{name: "mull-mlal-mlsl", bits: "0 x x 01110 xx 1 MMMMM 1xx0 00 NNNNN DDDDD", valid: func(i uint32) bool {
		op := field(i, 12, 4)
		return field(i, 22, 2) != 3 && (op == 8 || op == 10 || op == 12)
	}},
	{name: "mull-elem", bits: "0 x x 01111 xx x x MMMM xx10 x 0 NNNNN DDDDD", valid: func(i uint32) bool {
		op, sz := field(i, 12, 4), field(i, 22, 2)
		return (sz == 1 || sz == 2) && (op == 2 || op == 6 || op == 10)
	}},
	{name: "ushl-scalar", bits: "01 x 11110 11 1 MMMMM 01000 1 NNNNN DDDDD"},
	{name: "tbl-tbx", bits: "0 x 001110 000 MMMMM 0 xx x 00 NNNNN DDDDD"},
	{name: "fp-vec3", bits: "0 x x 01110 x x 1 MMMMM 11x1x 1 NNNNN DDDDD", valid: func(i uint32) bool {
		u, a, op := field(i, 29, 1), field(i, 23, 1), field(i, 11, 5)
		return (field(i, 22, 1) == 0 || field(i, 30, 1) == 1) && (u == 0 && op == 0x1a || u == 1 && a == 0 && (op == 0x1b || op == 0x1f))
	}},
	{name: "fmul-elem", bits: "0 x 0 01111 1 x x x MMMM 1001 x 0 NNNNN DDDDD", valid: func(i uint32) bool {
		return field(i, 22, 1) == 0 || field(i, 30, 1) == 1 && field(i, 21, 1) == 0
	}},
	{name: "dup-scalar", bits: "01 0 11110000 xxxxx 0 0000 1 NNNNN DDDDD", valid: func(i uint32) bool { return field(i, 16, 4) != 0 }},
	{name: "sshl-ushl", bits: "0 x x 01110 xx 1 MMMMM 0100 01 NNNNN DDDDD", valid: func(i uint32) bool { return field(i, 22, 2) != 3 || field(i, 30, 1) != 0 }},
	{name: "addhn-subhn", bits: "0 x x 01110 xx 1 MMMMM 01x0 00 NNNNN DDDDD", valid: func(i uint32) bool { return field(i, 22, 2) != 3 }},
	{name: "3same-bitwise", bits: "0 x x 01110 xx 1 MMMMM 00011 1 NNNNN DDDDD", valid: supported},
	{name: "3same", bits: "0 x x 01110 xx 1 MMMMM xxxxx 1 NNNNN DDDDD", valid: supported},
	{name: "3diff", bits: "0 x x 01110 xx 1 MMMMM 00xx 00 NNNNN DDDDD", valid: supported},
	{name: "2misc", bits: "0 x x 01110 xx 10000 xxxxx 10 NNNNN DDDDD", valid: supported},
	{name: "across", bits: "0 x x 01110 xx 11000 xxxxx 10 NNNNN DDDDD", valid: supported},
	{name: "dup-ins-element", bits: "0 x x 01110000 xxxxx 0 xxxx 1 NNNNN DDDDD", valid: func(i uint32) bool {
		return supported(i) && (field(i, 29, 1) == 1 || field(i, 11, 4) == 0)
	}},
	{name: "dup-ins-general", bits: "0 x 0 01110000 xxxxx 0 00x1 1 0nnnn DDDDD", valid: supported},
	{name: "smov-umov", bits: "0 x 0 01110000 xxxxx 0 01x1 1 NNNNN 0dddd", valid: supported},
	{name: "modimm", bits: "0 x x 0111100000 xxx xxxx 0 1 xxxxx DDDDD", valid: supported},
	{name: "shiftimm", bits: "0 x x 011110 xxxx xxx xxxxx 1 NNNNN DDDDD", valid: func(i uint32) bool { return field(i, 19, 4) != 0 && supported(i) }},
	{name: "permute", bits: "0 x 001110 xx 0 MMMMM 0 xxx 10 NNNNN DDDDD", valid: supported},
	{name: "ext", bits: "0 x 101110 00 0 MMMMM 0 xxxx 0 NNNNN DDDDD", valid: supported},
	{name: "scalar-3same", bits: "01 x 11110 11 1 MMMMM xxxxx 1 NNNNN DDDDD", valid: supported},
	{name: "scalar-2misc", bits: "01 x 11110 11 10000 xxxxx 10 NNNNN DDDDD", valid: supported},
	{name: "scalar-fp-misc", bits: "01 x 11110 x x 10000 11xx1 10 NNNNN DDDDD", valid: supported},
	{name: "scalar-fabd", bits: "01 1 11110 1 x 1 MMMMM 11010 1 NNNNN DDDDD", valid: supported},
	{name: "scalar-addp", bits: "01 0 11110 11 11000 11011 10 NNNNN DDDDD", valid: supported},
	{name: "scalar-shift", bits: "01 x 111110 1xxx xxx xxxxx 1 NNNNN DDDDD", valid: supported},
}

func TestDiffSIMD(t *testing.T) { runPatterns(t, simdPatterns, 300) }

// LSE atomics on a scratch word: x0 holds its address, so the patterns use
// x1-x15 for data and keep Rn = x0.
var lsePatterns = []pattern{
	{mem: true, raw: true, name: "cas", bits: "xx 001000 1 x 1 0mmmm x 11111 00000 0dddd", valid: func(i uint32) bool { return rm(i) != 0 && rd(i) != 0 }},
	{mem: true, raw: true, name: "ldop", bits: "xx 111000 xx 1 0mmmm x xxx 00 00000 0dddd", valid: func(i uint32) bool {
		o3, opc := field(i, 15, 1), field(i, 12, 3)
		return rd(i) != 0 && ((o3 == 0 && opc <= 3) || (o3 == 1 && opc == 0))
	}},
}

// Loads and stores on the 64 scratch bytes x0 points at: offsets keep
// every access (and writeback) inside them.
var memPatterns = []pattern{
	{mem: true, name: "ldst-uimm", bits: "xx 111 x 01 xx 000000000xxx 00000 0dddd", valid: func(i uint32) bool {
		b := ldstBytes(i)
		return b != 0 && uint64(field(i, 10, 12))*b+b <= 64
	}},
	{mem: true, name: "ldst-imm9", bits: "xx 111 x 00 xx 0 0000xxxxx xx 00000 0dddd", valid: func(i uint32) bool {
		b := ldstBytes(i)
		wb := field(i, 10, 2)&1 != 0
		return b != 0 && uint64(field(i, 12, 9))+b <= 64 && !(wb && rd(i) == 0)
	}},
	{mem: true, name: "ldst-reg", bits: "xx 111 x 00 xx 1 11111 x1x x 10 00000 0dddd", valid: func(i uint32) bool {
		return ldstBytes(i) != 0
	}},
	{mem: true, name: "ldst-pair", bits: "xx 101 x 0 xx x 0000xxx 0xxxx 00000 0dddd", valid: func(i uint32) bool {
		opc, vec, l := field(i, 30, 2), field(i, 26, 1) != 0, field(i, 22, 1) != 0
		var b uint64
		switch {
		case vec && opc < 3:
			b = 4 << opc
		case !vec && opc == 0, !vec && opc == 1 && l:
			b = 4
		case !vec && opc == 2:
			b = 8
		default:
			return false
		}
		t, t2 := rd(i), int(field(i, 10, 5))
		wb := field(i, 23, 2)&1 != 0
		if l && t == t2 || wb && (t == 0 || t2 == 0) {
			return false
		}
		return uint64(field(i, 15, 7))*b+2*b <= 64
	}},
	{mem: true, raw: true, name: "exclusive", bits: "1x 001000 0 x 0 0mmmm x 11111 00000 0dddd", valid: func(i uint32) bool {
		return field(i, 22, 1) == 1 && rm(i) == 0 || field(i, 22, 1) == 0 && rm(i) != rd(i) && rm(i) != 0
	}},
	{mem: true, name: "acqrel", bits: "1x 001000 1 x 0 11111 x 11111 00000 0dddd"},
	{mem: true, name: "ld1-st1", bits: "0 x 0011000 x 000000 xxxx xx 00000 xxxxx", valid: ld1st1},
	{mem: true, name: "ld1-st1-post", bits: "0 x 0011001 x 0 11111 xxxx xx 00000 xxxxx", valid: ld1st1},
}

// ld1st1 accepts LD1/ST1 (multiple structures) of one to four registers.
func ld1st1(i uint32) bool {
	switch field(i, 12, 4) {
	case 7, 10, 6, 2:
		return true
	}
	return false
}

// ldstBytes is a single-register load or store's access size, or 0 when
// the pattern encoding is not one (unallocated, or a prefetch).
func ldstBytes(i uint32) uint64 {
	size, vec, opc := field(i, 30, 2), field(i, 26, 1) != 0, field(i, 22, 2)
	switch {
	case vec && opc >= 2:
		if size != 0 {
			return 0
		}
		return 16
	case vec:
		return 1 << size
	case opc == 2 && size == 3, opc == 3 && size >= 2:
		return 0
	}
	return 1 << size
}

func TestDiffMemory(t *testing.T) { runPatterns(t, memPatterns, 300) }

func TestDiffLSE(t *testing.T) { runPatterns(t, lsePatterns, 200) }

// TestEnterStackGrowth runs translated code from fresh goroutines, whose
// small stacks must grow (move) in Enter's prologue while the CPU lives on
// the stack. A CPU address passed as a uintptr would go stale there and the
// results would come back unchanged.
func TestEnterStackGrowth(t *testing.T) {
	tr, err := NewTranslator()
	if err != nil {
		t.Fatal(err)
	}
	const insn = 0x91002820 // add x0, x1, #10
	for i := 0; i < 20; i++ {
		done := make(chan error)
		go func() {
			var st nstate
			st.X[1] = uint64(i)
			if err := translatedRun(t, tr, insn, &st); err != nil {
				done <- err
				return
			}
			if st.X[0] != uint64(i)+10 {
				done <- fmt.Errorf("x0 = %d, want %d", st.X[0], i+10)
				return
			}
			done <- nil
		}()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
