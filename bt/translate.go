package bt

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/nyanjit/nyanjit/backend/abi"
	"github.com/nyanjit/nyanjit/backend/execution"
	"github.com/nyanjit/nyanjit/compile"
	"github.com/nyanjit/nyanjit/ir"

	"github.com/nyanjit/nyanvm/hwfault"
)

// Block is one translation: a block, or a region of blocks entered at Start.
type Block struct {
	Start  uint64  // entry address
	Lo, Hi uint64  // guest range [Lo, Hi) the code was translated from
	Entry  uintptr // C-ABI entry address, for Enter and chaining
	code   *execution.Code
	faults *hwfault.Table // the code's fault table, registered while it lives
	guest  []codeRange    // the guest code, for validating reuse
	deps   []codeWord     // other guest code it depends on, likewise

	// Hits counts entries into a single block until it is promoted to a
	// region (or found not to head one); Settled stops the counting.
	// Blocks that count their own entries (entries, see translate) leave
	// Hits alone.
	Hits    uint32
	Settled bool
	entries *uint64
}

// Entries returns how often the block has been entered, counted by its
// code when it counts itself.
func (b *Block) Entries() uint64 {
	if b.entries != nil {
		return atomic.LoadUint64(b.entries)
	}
	return uint64(b.Hits)
}

// CountsItself reports whether the block's code counts its entries.
func (b *Block) CountsItself() bool { return b.entries != nil }

// HotThreshold is the number of entries after which a compiled block is
// recompiled as a region (or a chained block). Promoting is a second, more
// expensive compilation, which code that runs briefly (a shell's commands)
// never pays back: at 64 entries promotions were a third of a busybox
// script's time, and higher thresholds also start regions at hot loops
// rather than at their functions' entries (strlen 16 -> 9 ms at 1024).
// With the interpreter in front (InterpretLimit), 4096 took the script
// from 26 to 21 ms, with steady-state and single-pass benchmark times
// unchanged. NYANVM_HOT overrides it.
var HotThreshold = hotThreshold()

func hotThreshold() uint32 {
	if n, err := strconv.Atoi(os.Getenv("NYANVM_HOT")); err == nil && n > 0 {
		return uint32(n)
	}
	return 4096
}

// Fetch reads one guest instruction word; ok is false when pc is not
// executable.
type Fetch func(pc uint64) (insn uint32, ok bool)

// MaxBlockInsns bounds a block's length.
const MaxBlockInsns = 128

var debugPromote = os.Getenv("NYANVM_DEBUG") != ""

// listingPC, from NYANVM_LISTING (hex), prints the host code of the block
// translated at that guest address.
// NYANVM_LISTING=regions prints every region.
var listingPC, _ = strconv.ParseUint(os.Getenv("NYANVM_LISTING"), 16, 64)
var listingRegions = os.Getenv("NYANVM_LISTING") == "regions"

// Translator compiles blocks. It is safe for concurrent use.
type Translator struct {
	target compile.Target
	fn     compile.Func

	mu     sync.Mutex
	arenas []*execution.Arena

	sharedMu sync.Mutex
	shared   map[uint64][]*Block // translations by entry, across address spaces

	cold [coldSlots]uint32 // interpreter entries by hashed PC (see Cold)

	// listing, when set (tests), receives every compiled function's listing.
	listing func(start uint64, region bool, text string)
}

func NewTranslator() (*Translator, error) {
	target, err := compile.NewTarget(compile.TargetSpec{Tier: compile.TierBaseline, LoopAlignment: loopAlignment()})
	if err != nil {
		return nil, err
	}
	return &Translator{
		target: target,
		fn: compile.Func{
			ABI:     abi.C,
			Context: compile.ContextForeign,
			// Enter reserves 8 KiB; chained calls reuse one frame.
			Stack:         compile.StackPolicy{Practice: abi.StackPlatform, BytesAvailable: 2048},
			CheckSegments: irCheck,
		},
	}, nil
}

const arenaSize = 64 << 20

func (t *Translator) bind(tmpl *execution.Template) (*execution.Code, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for {
		if n := len(t.arenas); n > 0 {
			code, err := tmpl.BindIn(t.arenas[n-1], nil)
			if !errors.Is(err, execution.ErrArenaFull) {
				return code, err
			}
		}
		a, err := execution.NewArena(arenaSize)
		if err != nil {
			return nil, err
		}
		t.arenas = append(t.arenas, a)
	}
}

// bindAll binds templates together: one run of arena pages and one
// write-to-execute transition for all of them, instead of one per Code.
func (t *Translator) bindAll(tmpls []*execution.Template) ([]*execution.Code, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for {
		if n := len(t.arenas); n > 0 {
			codes, err := t.arenas[n-1].BindAll(tmpls, nil)
			if !errors.Is(err, execution.ErrArenaFull) {
				return codes, err
			}
		}
		a, err := execution.NewArena(arenaSize)
		if err != nil {
			return nil, err
		}
		t.arenas = append(t.arenas, a)
	}
}

// hwFaults makes the host MMU check guest accesses: each load and store
// names a fault handler (nyanjit fault maps) instead of being preceded by a
// permission-table lookup, and the hwfault signal handler redirects a
// faulting access to it. Atomics keep the table check. NYANVM_FAULTS=0
// uses the table for everything.
var hwFaults = os.Getenv("NYANVM_FAULTS") != "0"

// perfMap, with NYANVM_PERFMAP=1, receives a line per translation in the
// format of perf's /tmp/perf-PID.map, so that perf report attributes
// samples in translated code to the guest address it came from.
var perfMap, perfMapMu = openPerfMap(), sync.Mutex{}

func openPerfMap() *os.File {
	if os.Getenv("NYANVM_PERFMAP") != "1" {
		return nil
	}
	f, err := os.OpenFile(fmt.Sprintf("/tmp/perf-%d.map", os.Getpid()), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil
	}
	return f
}

// registerFaults publishes a unit's fault table, bound at entry, to the
// signal handler. Code is never released, so neither is its table.
func registerFaults(ft compile.FaultTable, entry uintptr) (*hwfault.Table, error) {
	if len(ft.Entries) == 0 {
		return nil, nil
	}
	es := make([]hwfault.Entry, len(ft.Entries))
	for i, e := range ft.Entries {
		es[i] = hwfault.Entry{Start: entry + uintptr(e.Start), End: entry + uintptr(e.End), Target: entry + uintptr(e.Target)}
	}
	return hwfault.Register(ft.AddressRegister, es)
}

// Translations are emitted as raw IR (irb) and lowered by nyanjit's
// baseline engine (TierBaseline). Code without vector operations is streamed
// to it segment by segment, which skips ir.Seal's whole-program validation;
// code with vector operations is sealed and lowered whole, which keeps
// 128-bit vectors native. NYANVM_STREAM=0 seals everything, and
// NYANVM_IRCHECK=1 (set by the tests) makes streams check every IR rule.
var streaming = os.Getenv("NYANVM_STREAM") != "0"

// irCheck makes Streams validate what they receive (Func.CheckSegments).
var irCheck = os.Getenv("NYANVM_IRCHECK") == "1"

// Chaining lets translations tail-call each other through the jump table
// (on by default; NYANVM_CHAIN=0 turns it off).
var Chaining = os.Getenv("NYANVM_CHAIN") != "0"

// Regions enables region translation (on by default; NYANVM_REGIONS=0
// turns it off).
var Regions = os.Getenv("NYANVM_REGIONS") != "0"

// Translate builds the code entered at pc: a region when the blocks
// reachable from pc branch among themselves, otherwise a single block.
// Code that does not compile (a backend limit) is retried smaller.
//
// With batching, the blocks that the new block reaches unconditionally (a
// B's target, a BL's callee and return site, and theirs in turn) are
// compiled too and bound with it in one go; they wait in the shared cache,
// where Translate finds them when execution gets there. In the busybox e2e
// script nearly all of them were reached (B targets and BL callees always,
// BL return sites 97%), while conditional successors were reached only
// 55-69% of the time and are not compiled ahead.
func (t *Translator) Translate(fetch Fetch, pc uint64) (*Block, error) {
	if b := t.reuse(fetch, pc); b != nil {
		return b, nil
	}
	if !Batching {
		c, err := t.compileBlock(fetch, pc, countEntries, countEntries)
		if err != nil {
			return nil, err
		}
		return t.bindOne(c)
	}
	first, err := t.compileBlock(fetch, pc, countEntries, countEntries)
	if err != nil {
		return nil, err
	}
	batch := []*compiled{first}
	seen := map[uint64]bool{pc: true}
	for i := 0; i < len(batch) && len(batch) < maxBatch; i++ {
		for _, s := range unconditionalSuccessors(fetch, batch[i]) {
			if len(batch) >= maxBatch || seen[s] {
				continue
			}
			seen[s] = true
			if _, ok := fetch(s); !ok || t.reuse(fetch, s) != nil {
				continue
			}
			if c, err := t.compileBlock(fetch, s, countEntries, countEntries); err == nil && c.hi > c.lo {
				batch = append(batch, c)
			}
		}
	}
	if len(batch) == 1 {
		return t.bindOne(first)
	}
	tmpls := make([]*execution.Template, len(batch))
	for i, c := range batch {
		tmpls[i] = c.tmpl
	}
	codes, err := t.bindAll(tmpls)
	if err != nil {
		return nil, fmt.Errorf("bt: bind %#x and %d successors: %w", pc, len(batch)-1, err)
	}
	var blk *Block
	for i, c := range batch {
		b, err := t.install(c, codes[i])
		if err != nil {
			return nil, err
		}
		if i == 0 {
			blk = b
		}
	}
	return blk, nil
}

// Reuse returns a translation of pc that another address space made, when
// its guest code matches.
func (t *Translator) Reuse(fetch Fetch, pc uint64) *Block { return t.reuse(fetch, pc) }

// InterpretLimit is how many times code entered at a PC runs on the
// interpreter before it is compiled (NYANVM_INTERP; 0 compiles at once).
// In a busybox script, compiling at once compiled 4,500 blocks, half of
// which ran at most four times. Re-measured with the interpreter running
// on across cold blocks, self-counting first-tier blocks and nyanjit's
// cheaper small-function compiles: the script took 17.8 ms at 128, 13.8 ms
// at 512, and no less above, where single-run compute (fib, qsort) began
// to slow.
var InterpretLimit = func() uint32 {
	if n, err := strconv.Atoi(os.Getenv("NYANVM_INTERP")); err == nil && n >= 0 {
		return uint32(n)
	}
	return 512
}()

// Cold counts an entry at pc and reports whether code there should still
// run on the interpreter. Counts are kept in a hashed table: a collision
// only compiles code sooner.
func (t *Translator) Cold(pc uint64) bool {
	if InterpretLimit == 0 {
		return false
	}
	h := &t.cold[(pc>>2^pc>>14)&(coldSlots-1)]
	if atomic.LoadUint32(h) > InterpretLimit {
		return false // compiled by now; stop counting, so the count cannot wrap
	}
	return atomic.AddUint32(h, 1) <= InterpretLimit
}

const coldSlots = 1 << 16

// countEntries makes first-tier blocks count their own entries and chain
// (NYANVM_COUNT=0: they return to the dispatch loop, which counts them).
// In a busybox script the dispatch loop otherwise ran 100,000 times for
// blocks compiled but not yet promoted.
var countEntries = os.Getenv("NYANVM_COUNT") != "0"

// Batching compiles the unconditional successors of a new block with it
// (on by default; NYANVM_BATCH=0 turns it off).
var Batching = os.Getenv("NYANVM_BATCH") != "0"

// maxBatch bounds the blocks Translate compiles at once.
const maxBatch = 8

// unconditionalSuccessors returns where c's block always continues: a B's
// target, or a BL's callee and return site. A block that translation cut
// short (an untranslated instruction, a size limit) has none.
func unconditionalSuccessors(fetch Fetch, c *compiled) []uint64 {
	rb := scanBlock(fetch, c.start)
	if c.hi != rb.end || rb.end == rb.start {
		return nil
	}
	insn, _ := fetch(rb.end - 4)
	switch insn & 0xfc000000 {
	case 0x14000000, 0x94000000: // B, BL
		return rb.succs
	}
	return nil
}

// translateBlock translates and binds a single block; chain selects the
// second tier.
func (t *Translator) translateBlock(fetch Fetch, pc uint64, chain bool) (*Block, error) {
	c, err := t.compileBlock(fetch, pc, chain, false)
	if err != nil {
		return nil, err
	}
	return t.bindOne(c)
}

// compileBlock compiles a single block, retrying smaller when it exceeds a
// backend limit.
func (t *Translator) compileBlock(fetch Fetch, pc uint64, chain, count bool) (*compiled, error) {
	limit := MaxBlockInsns
	for {
		c, err := t.translate(fetch, pc, limit, chain, count)
		if err == nil {
			return c, nil
		}
		// Smaller blocks fit the backend's limits; any other failure is
		// narrowed down the same way, to the one instruction that causes
		// it, which is then left to Emulate (or raises SIGILL) instead of
		// killing the task.
		if limit > 0 {
			var le *compile.LimitError
			if !errors.As(err, &le) {
				insn, _ := fetch(pc)
				translateFailed(pc, insn, limit, err)
			}
			limit /= 2
			continue
		}
		insn, _ := fetch(pc)
		return nil, fmt.Errorf("bt: translate %#x (%08x): %w", pc, insn, err)
	}
}

// translateFailed reports a translation the backend refused, once per
// address, under NYANVM_DEBUG; they are bugs to report.
func translateFailed(pc uint64, insn uint32, limit int, err error) {
	if os.Getenv("NYANVM_DEBUG") == "" {
		return
	}
	if _, seen := failedPCs.LoadOrStore(pc, true); !seen {
		fmt.Fprintf(os.Stderr, "nyanvm: translation at %#x (%08x, %d insns) failed: %v\n", pc, insn, limit, err)
	}
}

var failedPCs sync.Map

// translate compiles the single block at start. With count, the block
// counts its own entries in a word of its own and returns to the caller,
// before doing anything, on the entry that reaches HotThreshold, so that
// it can be promoted; it can then chain like settled code instead of
// returning to the dispatch loop to be counted.
func (t *Translator) translate(fetch Fetch, start uint64, limit int, chain, count bool) (*compiled, error) {
	rb := scanBlock(fetch, start)
	end := max(rb.end, start+4)
	end = min(end, start+4*uint64(limit))
	k := newBlk(newIRB())
	k.fetch = fetch
	k.chain = chain
	var entries *uint64
	if count {
		entries = new(uint64)
		b := k.b
		addr := k.lit(uint64(uintptr(unsafe.Pointer(entries))))
		n := b.Add(b.Load64(addr), k.lit(1))
		b.Store64(addr, n)
		hot := b.NewLabel()
		b.Branch(b.Compare(n, ir.BranchEqual, k.lit(uint64(HotThreshold))), hot)
		k.colds = append(k.colds, func() {
			b.Bind(hot)
			b.Return(k.lit(start)) // ExitNone, at the entry: promote
		})
	}
	pc := start
	if limit == 0 { // the instruction cannot be compiled: leave it to Emulate
		insn, _ := fetch(pc)
		k.exitInsn(ExitEmulate, insn, pc)
		k.ended = true
		pc += 4
	}
	for i := 0; i < limit; i++ {
		insn, ok := fetch(pc)
		if !ok {
			if i == 0 {
				k.exitInsn(ExitFetch, 0, pc)
				k.ended = true
			}
			break
		}
		k.pc = pc
		if !k.one(insn) {
			if i == 0 {
				k.exitInsn(ExitEmulate, insn, pc)
				k.ended = true
				pc += 4
			}
			break
		}
		pc += 4
		if k.ended {
			break
		}
	}
	if !k.ended {
		k.writebackTo(pc)
		k.exitWith(ExitNone, k.lit(pc))
	}
	for _, cold := range k.colds {
		cold()
	}
	c, err := t.compileUnit(k, start, start, pc, fetch, [][2]uint64{{start, pc}})
	if c != nil {
		c.entries = entries
	}
	return c, err
}

// Promote recompiles a hot block for the second tier: as a region when it
// heads one, otherwise as a single block whose exits chain. It returns nil
// when there is nothing better than blk; either way blk stops counting.
//
// regs, when not nil, are the guest registers now, at blk's start: regions
// take them as guesses at indirect-call targets (discoverRegion).
func (t *Translator) Promote(fetch Fetch, blk *Block, regs *[32]uint64) *Block {
	blk.Settled = true
	if r := t.reuse(fetch, blk.Start); r != nil && r.Settled && r != blk {
		return r
	}
	var r *Block
	var err error
	if Regions {
		if r, err = t.translateRegion(fetch, blk.Start, regs); err != nil && debugPromote {
			fmt.Fprintf(os.Stderr, "nyanvm: region %#x: %v\n", blk.Start, err)
		}
	}
	if r == nil && Chaining {
		if r, err = t.translateBlock(fetch, blk.Start, true); err != nil && debugPromote {
			fmt.Fprintf(os.Stderr, "nyanvm: chained block %#x: %v\n", blk.Start, err)
		}
	}
	if r == nil {
		return nil
	}
	r.Settled = true
	return r
}

// translateRegion translates the region at start, or returns nil when it
// would be a single block without a loop (the plain path handles those).
func (t *Translator) translateRegion(fetch Fetch, start uint64, regs *[32]uint64) (*Block, error) {
	blocks, guesses := discoverRegion(fetch, start, regs)
	if len(blocks) == 0 {
		return nil, nil
	}
	inRegion := map[uint64]bool{}
	for _, rb := range blocks {
		inRegion[rb.start] = true
	}
	internal := false
	lo, hi := start, start
	for _, rb := range blocks {
		for _, s := range rb.succs {
			internal = internal || inRegion[s]
		}
		lo, hi = min(lo, rb.start), max(hi, rb.end)
	}
	if !internal {
		return nil, nil
	}
	// First pass: every register gets a Var; record what is used.
	probe := emitRegion(newIRB(), fetch, blocks, guesses, allUsage(), true)
	probe.b.release()
	ranges := make([][2]uint64, len(blocks))
	for i, rb := range blocks {
		ranges[i] = [2]uint64{rb.start, rb.end}
	}
	k := emitRegion(newIRB(), fetch, blocks, guesses, probe.rg.used, false)
	return t.finish(k, start, lo, hi, fetch, ranges)
}

// finish compiles and binds a translated function. ranges are the guest
// code it was translated from, recorded for the shared cache.
func (t *Translator) finish(k *blk, start, lo, hi uint64, fetch Fetch, ranges [][2]uint64) (*Block, error) {
	c, err := t.compileUnit(k, start, lo, hi, fetch, ranges)
	if err != nil {
		return nil, err
	}
	return t.bindOne(c)
}

// compiled is a translation compiled but not bound yet.
type compiled struct {
	faults        compile.FaultTable
	tmpl          *execution.Template
	start, lo, hi uint64
	region        bool
	guest         []codeRange
	entries       *uint64 // the block's entry counter, if it counts itself
	deps          []codeWord
}

// bindOne binds and installs one compiled translation.
func (t *Translator) bindOne(c *compiled) (*Block, error) {
	code, err := t.bind(c.tmpl)
	if err != nil {
		return nil, err
	}
	return t.install(c, code)
}

// compileUnit compiles a translated function.
func (t *Translator) compileUnit(k *blk, start, lo, hi uint64, fetch Fetch, ranges [][2]uint64) (_ *compiled, err error) {
	// The builder's buffers back the program and the sealed program, which
	// nothing keeps once the code is bound.
	defer k.b.release()
	var unit *compile.Unit
	var p *ir.Program
	if p, err = k.b.program(); err != nil {
		return nil, err
	}
	if k.b.vectors || !streaming {
		// A TierBaseline Stream scalarizes vectors (and refuses
		// fault-mapped vector accesses): code with vector operations is
		// sealed and lowered whole, which keeps them native.
		var prog *ir.SealedProgram
		if prog, err = ir.SealOwned(p); err != nil {
			return nil, fmt.Errorf("translation at %#x: %w", start, err)
		}
		unit, err = compile.Lower(t.target, prog, t.fn)
	} else {
		var s *compile.Stream
		if s, err = compile.NewStream(t.target, t.fn); err == nil {
			unit, err = k.b.stream(s, p)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("translation at %#x: %w", start, err)
	}
	if t.listing != nil {
		if l, err := unit.Listing(); err == nil {
			t.listing(start, k.rg != nil, l)
		}
	}
	if (listingPC != 0 && start == listingPC) || (listingRegions && k.rg != nil) {
		if l, err := unit.Listing(); err == nil {
			kind := "block"
			if k.rg != nil {
				kind = "region"
			}
			fmt.Fprintf(os.Stderr, "nyanvm: %s %#x [%#x-%#x]:\n%s\n", kind, start, lo, hi, l)
		}
	}
	tmpl, err := unit.Template()
	if err != nil {
		return nil, err
	}
	ft, err := unit.FaultTable()
	if err != nil {
		return nil, err
	}
	return &compiled{faults: ft, tmpl: tmpl, start: start, lo: lo, hi: hi, region: k.rg != nil,
		guest: snapshotCode(fetch, ranges), deps: slices.Clone(k.deps)}, nil
}

// install makes a bound translation a Block: it registers the code's fault
// table and shares the translation.
func (t *Translator) install(c *compiled, code *execution.Code) (*Block, error) {
	entry, err := code.EntryAddress()
	if err != nil {
		return nil, err
	}
	blk := &Block{Start: c.start, Lo: c.lo, Hi: c.hi, Entry: entry, code: code, guest: c.guest, deps: c.deps, entries: c.entries}
	if perfMap != nil {
		if b, err := c.tmpl.Bytes(nil); err == nil {
			kind := "block"
			if c.region {
				kind = "region"
			}
			perfMapMu.Lock()
			fmt.Fprintf(perfMap, "%x %x guest_%s_%x\n", entry, len(b), kind, c.start)
			perfMapMu.Unlock()
		}
	}
	if blk.faults, err = registerFaults(c.faults, entry); err != nil {
		return nil, err
	}
	// A translation of no code (a fetch fault) depends on what is not
	// mapped, not on code bytes: it must not be reused elsewhere.
	if c.hi > c.lo {
		t.share(blk)
	}
	return blk, nil
}

// codeRange is guest code a translation was translated from.
type codeRange struct {
	start uint64
	words []uint32
}

// codeWord is a guest instruction outside the translated code that the
// translation depends on, such as a successor read to find the flags dead.
type codeWord struct {
	pc uint64
	w  uint32
}

func snapshotCode(fetch Fetch, ranges [][2]uint64) []codeRange {
	out := make([]codeRange, 0, len(ranges))
	for _, r := range ranges {
		cr := codeRange{start: r[0]}
		for pc := r[0]; pc < r[1]; pc += 4 {
			w, _ := fetch(pc)
			cr.words = append(cr.words, w)
		}
		out = append(out, cr)
	}
	return out
}

// matches reports whether the guest code b was translated from is still what
// fetch reads.
func (b *Block) matches(fetch Fetch) bool {
	for _, cr := range b.guest {
		for i, w := range cr.words {
			if got, ok := fetch(cr.start + 4*uint64(i)); !ok || got != w {
				return false
			}
		}
	}
	for _, d := range b.deps {
		if got, ok := fetch(d.pc); !ok || got != d.w {
			return false
		}
	}
	return true
}

// maxShared bounds the shared translations kept per entry address.
const maxShared = 4

// share records a translation for reuse by other address spaces.
func (t *Translator) share(b *Block) {
	t.sharedMu.Lock()
	defer t.sharedMu.Unlock()
	if t.shared == nil {
		t.shared = map[uint64][]*Block{}
	}
	l := t.shared[b.Start]
	if len(l) >= maxShared {
		l = l[1:]
	}
	t.shared[b.Start] = append(l, b)
}

// reuse returns a shared translation entered at pc whose guest code matches.
func (t *Translator) reuse(fetch Fetch, pc uint64) *Block {
	t.sharedMu.Lock()
	l := t.shared[pc]
	t.sharedMu.Unlock()
	for i := len(l) - 1; i >= 0; i-- {
		if l[i].matches(fetch) {
			return l[i]
		}
	}
	return nil
}

// one translates one instruction; false leaves it untranslated.
func (k *blk) one(insn uint32) bool {
	k.guard = nil
	switch {
	case insn&0x1c000000 == 0x14000000: // branches, exception, system
		if k.branch(insn) {
			return true
		}
		return k.system(insn)
	case insn&0x1c000000 == 0x10000000: // data processing, immediate
		return k.dpImm(insn)
	case insn&0x0e000000 == 0x0a000000: // data processing, register
		return k.dpReg(insn)
	case insn&0x0a000000 == 0x08000000: // loads and stores
		return k.ldst(insn)
	case insn&0x0e000000 == 0x0e000000: // SIMD and floating point
		return k.fp(insn) || k.simd(insn)
	}
	return false
}

// Cache maps guest PCs to blocks for one address space.
type Cache struct {
	mu     sync.RWMutex
	blocks map[uint64]*Block
	gen    atomic.Uint64 // bumped by Invalidate

	// pages indexes blocks by the guest pages their code spans, so that
	// Invalidate (called on every mapping change) looks only at blocks on
	// the pages concerned. Entries may outlive their blocks; Invalidate
	// checks each against the current block. It is built once the cache
	// holds indexThreshold blocks: a short-lived process (a fork child)
	// runs a few dozen, which Invalidate scans directly.
	pages map[uint64][]uint64

	// table is the jump table translated code chains through: pairs of
	// (guest PC, entry address), direct-mapped by PC. An empty slot holds
	// emptySlot as its PC. Tables are pooled: filled lists the slots Link
	// filled, which Release empties again.
	table  []uint64
	filled []int32
}

// tablePool recycles jump tables (256 KiB each): every fork and exec makes
// an address space, and allocating and initializing a table for each was a
// tenth of fork's cost, plus the garbage collection it caused.
var tablePool sync.Pool

func newTable() []uint64 {
	if t, ok := tablePool.Get().(*[]uint64); ok {
		return *t
	}
	t := make([]uint64, 2*jumpTableSize)
	for i := 0; i < len(t); i += 2 {
		t[i] = emptySlot
	}
	return t
}

// Release returns the cache's jump table to the pool. No translated code
// may run with the cache afterwards.
func (c *Cache) Release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.table == nil {
		return
	}
	for _, i := range c.filled {
		c.table[i], c.table[i+1] = emptySlot, 0
	}
	t := c.table
	c.table, c.filled = nil, nil
	tablePool.Put(&t)
}

const (
	jumpTableSize = 1 << 14
	emptySlot     = ^uint64(0)
)

// l1Size is the number of entries in a thread's first-level cache.
const l1Size = 4096

// L1 is a thread's direct-mapped, lock-free cache in front of a Cache. The
// zero value is ready to use.
//
// Entries carry the epoch they were filled in; switching caches or a new
// cache generation starts a new epoch, which retires every entry without
// clearing the table (64 KiB that a new thread or each promotion used to
// zero).
type L1 struct {
	cache   *Cache
	gen     uint64
	epoch   uint32
	entries [l1Size]l1Entry
}

type l1Entry struct {
	pc    uint64
	blk   *Block
	epoch uint32
}

// Peek returns the block at pc if l1 holds it, without searching c.
func (l *L1) Peek(c *Cache, pc uint64) *Block {
	if g := c.gen.Load(); l.cache != c || l.gen != g {
		l.cache, l.gen = c, g
		l.epoch++
		if l.epoch == 0 {
			clear(l.entries[:])
			l.epoch = 1
		}
	}
	e := &l.entries[(pc>>2)&(l1Size-1)]
	if e.blk != nil && e.pc == pc && e.epoch == l.epoch {
		return e.blk
	}
	return nil
}

// Lookup returns the block at pc from l1 or c, or nil if none is translated.
func (l *L1) Lookup(c *Cache, pc uint64) *Block {
	if g := c.gen.Load(); l.cache != c || l.gen != g {
		l.cache, l.gen = c, g
		l.epoch++
		if l.epoch == 0 {
			// Wrapped: entries of a 2^32 epochs old cache could match.
			clear(l.entries[:])
			l.epoch = 1
		}
	}
	e := &l.entries[(pc>>2)&(l1Size-1)]
	if e.blk != nil && e.pc == pc && e.epoch == l.epoch {
		return e.blk
	}
	b := c.Get(pc)
	if b != nil {
		*e = l1Entry{pc, b, l.epoch}
	}
	return b
}

// l1Pool recycles first-level caches of exited threads.
var l1Pool = sync.Pool{New: func() any { return new(L1) }}

// NewL1 returns a first-level cache, recycled when possible.
func NewL1() *L1 { return l1Pool.Get().(*L1) }

// Release returns l to the pool; it must not be used afterwards. Its
// entries are retired by the cache switch on its next Lookup.
func (l *L1) Release() {
	l.cache = nil
	l1Pool.Put(l)
}

func NewCache() *Cache {
	return &Cache{blocks: map[uint64]*Block{}, table: newTable()}
}

// TableBase returns the address of the jump table, for CPU.JumpTable.
func (c *Cache) TableBase() uintptr { return uintptr(unsafe.Pointer(&c.table[0])) }

func tableIndex(pc uint64) int { return int((pc>>2)&(jumpTableSize-1)) * 2 }

// Link enters b in the jump table, so translated code can chain to it. A
// slot held by another address is left alone: replacing it could race with
// a reader between its two words. Re-linking the same address only updates
// the entry, and the old code stays mapped.
func (c *Cache) Link(b *Block) {
	i := tableIndex(b.Start)
	switch atomic.LoadUint64(&c.table[i]) {
	case b.Start:
		if atomic.LoadUint64(&c.table[i+1]) != uint64(b.Entry) {
			atomic.StoreUint64(&c.table[i+1], uint64(b.Entry))
		}
	case emptySlot:
		atomic.StoreUint64(&c.table[i+1], uint64(b.Entry))
		atomic.StoreUint64(&c.table[i], b.Start)
		c.mu.Lock()
		c.filled = append(c.filled, int32(i))
		c.mu.Unlock()
	}
}

func (c *Cache) unlink(pc uint64) {
	i := tableIndex(pc)
	if atomic.LoadUint64(&c.table[i]) == pc {
		atomic.StoreUint64(&c.table[i], emptySlot)
	}
}

func (c *Cache) Get(pc uint64) *Block {
	c.mu.RLock()
	b := c.blocks[pc]
	c.mu.RUnlock()
	return b
}

func (c *Cache) Put(b *Block) {
	c.mu.Lock()
	c.blocks[b.Start] = b
	if c.pages != nil {
		c.indexLocked(b)
	} else if len(c.blocks) >= indexThreshold {
		c.pages = map[uint64][]uint64{}
		for _, b := range c.blocks {
			c.indexLocked(b)
		}
	}
	c.mu.Unlock()
}

const indexThreshold = 256

const cachePageShift = 12

// blockPages returns the first and last guest page b's code spans.
func blockPages(b *Block) (uint64, uint64) {
	last := b.Lo
	if b.Hi > b.Lo {
		last = b.Hi - 1
	}
	return b.Lo >> cachePageShift, last >> cachePageShift
}

func (c *Cache) indexLocked(b *Block) {
	first, last := blockPages(b)
	for p := first; p <= last; p++ {
		if !slices.Contains(c.pages[p], b.Start) {
			c.pages[p] = append(c.pages[p], b.Start)
		}
	}
}

// Replace installs b in place of the translation at the same address and
// makes every thread's first-level cache forget the old one.
func (c *Cache) Replace(b *Block) {
	c.Put(b)
	c.gen.Add(1)
}

// Invalidate drops every block overlapping [start, end). Their code stays
// mapped: a thread may still be running it, and the function values keep the
// mapping alive.
func (c *Cache) Invalidate(start, end uint64) {
	if end <= start {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	overlaps := func(b *Block) bool {
		return b.Lo < end && start < b.Hi || b.Lo == b.Hi && start <= b.Lo && b.Lo < end
	}
	var drop []uint64
	if c.pages == nil {
		for pc, b := range c.blocks {
			if overlaps(b) {
				drop = append(drop, pc)
			}
		}
		c.dropLocked(drop)
		return
	}
	if len(c.pages) == 0 {
		return
	}
	first, last := start>>cachePageShift, (end-1)>>cachePageShift
	check := func(p uint64, pcs []uint64) {
		keep := pcs[:0]
		for _, pc := range pcs {
			b := c.blocks[pc]
			switch {
			case b == nil:
			case overlaps(b):
				drop = append(drop, pc)
			default:
				if f, l := blockPages(b); f <= p && p <= l {
					keep = append(keep, pc)
				}
			}
		}
		if len(keep) == 0 {
			delete(c.pages, p)
		} else {
			c.pages[p] = keep
		}
	}
	if last-first < uint64(len(c.pages)) {
		for p := first; p <= last; p++ {
			if pcs, ok := c.pages[p]; ok {
				check(p, pcs)
			}
		}
	} else {
		for p, pcs := range c.pages {
			if first <= p && p <= last {
				check(p, pcs)
			}
		}
	}
	c.dropLocked(drop)
}

// dropLocked removes the blocks entered at pcs.
func (c *Cache) dropLocked(pcs []uint64) {
	if len(pcs) == 0 {
		return
	}
	slices.Sort(pcs)
	pcs = slices.Compact(pcs)
	for _, pc := range pcs {
		delete(c.blocks, pc)
		c.unlink(pc)
	}
	c.gen.Add(1)
}

// Clone copies the cache for a forked address space with the same layout.
func (c *Cache) Clone() *Cache {
	c.mu.RLock()
	defer c.mu.RUnlock()
	n := NewCache()
	for pc, b := range c.blocks {
		n.blocks[pc] = b
	}
	if c.pages != nil {
		n.pages = map[uint64][]uint64{}
		for _, b := range n.blocks {
			n.indexLocked(b)
		}
	}
	return n
}

// loopAlignment pads loop headers in regions to 64 bytes. Without it, a
// change elsewhere in a function moved hot loops and their back-edge stubs
// across fetch boundaries and cost up to 10% (memcpy). NYANVM_LOOPALIGN
// overrides it with 0, 16 or 32.
func loopAlignment() int {
	if n, err := strconv.Atoi(os.Getenv("NYANVM_LOOPALIGN")); err == nil {
		if n == 0 {
			return 1 // none: nyanjit reads 0 as its default, 16 bytes
		}
		return n
	}
	return 64
}
