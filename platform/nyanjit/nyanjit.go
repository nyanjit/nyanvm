// Package nyanjit is a gVisor platform that runs application code through
// nyanvm's binary translator, inside the Sentry process.
//
// There are no stub processes, no ptrace and no seccomp traps: translated
// code turns every svc into an exit back to Switch, which returns it to the
// Sentry as a system call. Guest memory is a per-address-space window in the
// Sentry's own address space; the memory file is mapped into it with
// MapFile, and translated code checks a page permission table before every
// access, so faults reach the Sentry precisely and without host signals.
//
// Importing the package registers the platform as "nyanjit".
package nyanjit

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"sync/atomic"
	"unsafe"

	"golang.org/x/arch/arm64/arm64asm"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	pkgcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safecopy"
	"gvisor.dev/gvisor/pkg/seccomp"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/hostmm"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/platform"

	"github.com/nyanjit/nyanvm/bt"
	"github.com/nyanjit/nyanvm/mm"
)

// Platform implements platform.Platform.
type Platform struct {
	platform.MMapMinAddr
	platform.NoCPUPreemptionDetection
	platform.UseHostGlobalMemoryBarrier
	platform.NoCPUNumbers

	tr *bt.Translator
}

// New creates the platform.
func New(opts platform.Options) (*Platform, error) {
	// The guest window is a 39-bit address space; lay out processes for it.
	arch.ConfigureAddressSpace(uintptr(mm.WindowSize))
	mbCh := hostmm.Probe(false)
	tr, err := bt.NewTranslator()
	if err != nil {
		return nil, err
	}
	return &Platform{
		UseHostGlobalMemoryBarrier: platform.UseHostGlobalMemoryBarrier{MemBarrier: <-mbCh},
		tr:                         tr,
	}, nil
}

// SupportsAddressSpaceIO implements platform.Platform: guest memory is
// mapped in this process (the window), so the Sentry copies to and from it
// directly (with safecopy, which reports faults) instead of looking up its
// internal mappings for every copy (NYANVM_ASIO=0 turns it off).
func (*Platform) SupportsAddressSpaceIO() bool { return addressSpaceIO }

var addressSpaceIO = os.Getenv("NYANVM_ASIO") != "0"

// MapUnit implements platform.Platform.
func (*Platform) MapUnit() uint64 { return 0 }

// MaxUserAddress implements platform.Platform: the guest window.
func (*Platform) MaxUserAddress() hostarch.Addr { return hostarch.Addr(mm.WindowSize) }

// ConcurrencyCount implements platform.Platform.
func (*Platform) ConcurrencyCount() int { return math.MaxInt }

// NewAddressSpace implements platform.Platform.
func (p *Platform) NewAddressSpace(platform.AddressSpaceOptions) (platform.AddressSpace, error) {
	space, err := mm.New()
	if err != nil {
		return nil, err
	}
	as := &addressSpace{space: space, cache: bt.NewCache()}
	space.CodeChanged = func(start, end uint64) { as.cache.Invalidate(start, end) }
	return as, nil
}

// NewContext implements platform.Platform.
func (p *Platform) NewContext(pkgcontext.Context) platform.Context {
	c := &context{p: p}
	return c
}

// SeccompInfo implements platform.Platform. Translated code runs in the
// Sentry, so the platform needs to map guest windows, permission tables and
// executable code.
func (*Platform) SeccompInfo() platform.SeccompInfo {
	return platform.StaticSeccompInfo{
		PlatformName: "nyanjit",
		Filters: seccomp.MakeSyscallRules(map[uintptr]seccomp.SyscallRule{
			unix.SYS_MMAP:     seccomp.MatchAll{},
			unix.SYS_MPROTECT: seccomp.MatchAll{},
			unix.SYS_MUNMAP:   seccomp.MatchAll{},
			unix.SYS_MADVISE:  seccomp.MatchAll{},
		}),
	}
}

type addressSpace struct {
	space *mm.Space
	cache *bt.Cache
}

func prot(at hostarch.AccessType) int {
	p := 0
	if at.Read {
		p |= mm.ProtRead
	}
	if at.Write {
		p |= mm.ProtWrite
	}
	if at.Execute {
		p |= mm.ProtExec
	}
	return p
}

// window returns the host address of guest range [addr, addr+n), or false
// when it leaves the window.
func (as *addressSpace) window(addr hostarch.Addr, n uintptr) (unsafe.Pointer, bool) {
	a := uint64(addr)
	if a >= mm.WindowSize || uint64(n) > mm.WindowSize-a {
		return nil, false
	}
	return as.space.Host(a), true
}

// ioError turns a safecopy fault in the window into the fault mm handles.
func (as *addressSpace) ioError(err error) error {
	if segv, ok := err.(safecopy.SegvError); ok {
		return platform.SegmentationFault{Addr: hostarch.Addr(uint64(segv.Addr) - uint64(as.space.Base()))}
	}
	return err
}

// CopyOut implements platform.AddressSpaceIO.
func (as *addressSpace) CopyOut(addr hostarch.Addr, src []byte) (int, error) {
	p, ok := as.window(addr, uintptr(len(src)))
	if !ok {
		return 0, platform.SegmentationFault{Addr: addr}
	}
	n, err := safecopy.CopyOut(p, src)
	return n, as.ioError(err)
}

// CopyIn implements platform.AddressSpaceIO.
func (as *addressSpace) CopyIn(addr hostarch.Addr, dst []byte) (int, error) {
	p, ok := as.window(addr, uintptr(len(dst)))
	if !ok {
		return 0, platform.SegmentationFault{Addr: addr}
	}
	n, err := safecopy.CopyIn(dst, p)
	return n, as.ioError(err)
}

// ZeroOut implements platform.AddressSpaceIO.
func (as *addressSpace) ZeroOut(addr hostarch.Addr, n uintptr) (uintptr, error) {
	p, ok := as.window(addr, n)
	if !ok {
		return 0, platform.SegmentationFault{Addr: addr}
	}
	done, err := safecopy.ZeroOut(p, n)
	return done, as.ioError(err)
}

// SwapUint32 implements platform.AddressSpaceIO.
func (as *addressSpace) SwapUint32(addr hostarch.Addr, new uint32) (uint32, error) {
	p, ok := as.window(addr, 4)
	if !ok {
		return 0, platform.SegmentationFault{Addr: addr}
	}
	old, err := safecopy.SwapUint32(p, new)
	return old, as.ioError(err)
}

// CompareAndSwapUint32 implements platform.AddressSpaceIO.
func (as *addressSpace) CompareAndSwapUint32(addr hostarch.Addr, old, new uint32) (uint32, error) {
	p, ok := as.window(addr, 4)
	if !ok {
		return 0, platform.SegmentationFault{Addr: addr}
	}
	prev, err := safecopy.CompareAndSwapUint32(p, old, new)
	return prev, as.ioError(err)
}

// LoadUint32 implements platform.AddressSpaceIO.
func (as *addressSpace) LoadUint32(addr hostarch.Addr) (uint32, error) {
	p, ok := as.window(addr, 4)
	if !ok {
		return 0, platform.SegmentationFault{Addr: addr}
	}
	v, err := safecopy.LoadUint32(p)
	return v, as.ioError(err)
}

// MapFile implements platform.AddressSpace.
func (as *addressSpace) MapFile(addr hostarch.Addr, f memmap.File, fr memmap.FileRange, at hostarch.AccessType, precommit bool) error {
	if debug && mapTrace {
		debugf("MapFile %#x+%#x %v", addr, fr.Length(), at)
	}
	fd, err := f.DataFD(fr)
	if err != nil {
		return err
	}
	return as.space.MapFD(uint64(addr), fr.Length(), prot(at), fd, fr.Start, precommit)
}

// Unmap implements platform.AddressSpace.
func (as *addressSpace) Unmap(addr hostarch.Addr, length uint64) {
	if err := as.space.Unmap(uint64(addr), length); err != nil {
		panic(fmt.Sprintf("nyanjit: unmap %#x+%#x: %v", addr, length, err))
	}
}

// Release implements platform.AddressSpace.
func (as *addressSpace) Release() {
	as.space.Close()
	as.cache.Release()
}

// PreFork implements platform.AddressSpace.
func (*addressSpace) PreFork() {}

// PostFork implements platform.AddressSpace.
func (*addressSpace) PostFork() {}

// PrepareForPtrace implements platform.AddressSpace.
func (*addressSpace) PrepareForPtrace(pkgcontext.Context, platform.MemoryManager) error { return nil }

// UserModifiedGS implements platform.AddressSpace (amd64 only).
func (*addressSpace) UserModifiedGS(pkgcontext.Context, platform.MemoryManager) error { return nil }

func (as *addressSpace) fetch(pc uint64) (uint32, bool) {
	if pc&3 != 0 || pc >= mm.WindowSize || as.space.Perm(pc)&bt.PermExec == 0 {
		return 0, false
	}
	return *(*uint32)(as.space.Host(pc)), true
}

type context struct {
	platform.NoCPUNumbers
	p        *Platform
	cpu      bt.CPU
	kick     atomic.Bool
	l1       *bt.L1
	fpLoaded bool // the CPU holds the thread's FP and SIMD state (see load)
	faults   uint64
}

// Interrupt implements platform.Context: it makes a running Switch return
// ErrContextInterrupt soon, or the next one at once. kick is checked when
// Switch starts and between translations, and zeroing the chain budget
// makes translated code return to the loop. (gVisor's interrupt.Forwarder
// does the same with a mutex taken twice per Switch.)
func (c *context) Interrupt() {
	c.kick.Store(true)
	atomic.StoreUint64(&c.cpu.Chain, 0)
}

// chainBudget bounds the chained transfers translated code makes before it
// returns to Switch, which checks for interrupts.
const chainBudget = 1 << 12

// illIllopc is ILL_ILLOPC (illegal opcode), which pkg/abi/linux lacks.
const illIllopc = 1

// fpsimd_context: magic, size, fpsr, fpcr, vregs[32].
const (
	fpsrOff  = 8
	fpcrOff  = 12
	vregsOff = 16
)

// load moves the thread's registers from ac into the CPU. The FP and SIMD
// state (512 bytes of vector registers) moves only when the Sentry changed
// it (FullStateChanged) or the context is new: translated code keeps it in
// the CPU, and PullFullState writes it back when the Sentry needs it.
func (c *context) load(ac *arch.Context64) {
	r := &ac.Regs
	copy(c.cpu.X[:31], r.Regs[:])
	c.cpu.X[bt.SP] = r.Sp
	c.cpu.PC = r.Pc
	c.cpu.NZCV = r.Pstate & 0xf0000000
	c.cpu.TPIDR = r.TPIDR_EL0
	if !c.fpLoaded || !lazyFP {
		fp := *ac.FloatingPointData()
		c.cpu.FPSR = uint64(*(*uint32)(unsafe.Pointer(&fp[fpsrOff])))
		c.cpu.FPCR = uint64(*(*uint32)(unsafe.Pointer(&fp[fpcrOff])))
		copy(unsafe.Slice((*byte)(unsafe.Pointer(&c.cpu.V)), 512), fp[vregsOff:vregsOff+512])
		c.fpLoaded = true
	}
}

// store moves the registers back into ac, all but the FP and SIMD state
// (see load).
func (c *context) store(ac *arch.Context64) {
	r := &ac.Regs
	copy(r.Regs[:], c.cpu.X[:31])
	r.Sp = c.cpu.X[bt.SP]
	r.Pc = c.cpu.PC
	r.Pstate = r.Pstate&^0xf0000000 | c.cpu.NZCV&0xf0000000
	r.TPIDR_EL0 = c.cpu.TPIDR
	if !lazyFP {
		c.storeFP(ac)
	}
}

func (c *context) storeFP(ac *arch.Context64) {
	fp := *ac.FloatingPointData()
	*(*uint32)(unsafe.Pointer(&fp[fpsrOff])) = uint32(c.cpu.FPSR)
	*(*uint32)(unsafe.Pointer(&fp[fpcrOff])) = uint32(c.cpu.FPCR)
	copy(fp[vregsOff:vregsOff+512], unsafe.Slice((*byte)(unsafe.Pointer(&c.cpu.V)), 512))
}

// lazyFP keeps the FP and SIMD state in the CPU across Switches
// (NYANVM_LAZYFP=0 copies it every time).
var lazyFP = os.Getenv("NYANVM_LAZYFP") != "0"

// Switch implements platform.Context.
func (c *context) Switch(ctx pkgcontext.Context, mmgr platform.MemoryManager, ac *arch.Context64, _ int32) (*linux.SignalInfo, hostarch.AccessType, error) {
	as := mmgr.AddressSpace().(*addressSpace)
	if c.kick.Swap(false) {
		return nil, hostarch.NoAccess, platform.ErrContextInterrupt
	}

	c.load(ac)
	si, at, err := c.run(as)
	c.store(ac)
	return si, at, err
}

// run runs the thread's translated code until it needs the Sentry. (It is
// separate from Switch so that storing the registers is a plain call: a
// defer in a function with this many returns is not open-coded.)
func (c *context) run(as *addressSpace) (*linux.SignalInfo, hostarch.AccessType, error) {
	c.cpu.PermBase = uint64(as.space.PermBase())
	c.cpu.JumpTable = uint64(as.cache.TableBase())
	mem := as.space.Host(0)
	pc := c.cpu.PC
	// more lets the interpreter go on into the next block while that is
	// still cold and nothing interrupts the thread. Cold code is not
	// compiled (but where the interpreter lacks an instruction, and then
	// it declines and the loop finds the compiled block), so the caches
	// need not be consulted.
	more := func(next uint64) bool {
		return !c.kick.Load() && c.p.tr.Cold(next)
	}
	for {
		if c.kick.Swap(false) {
			c.cpu.PC = pc
			return nil, hostarch.NoAccess, platform.ErrContextInterrupt
		}
		if c.l1 == nil {
			c.l1 = bt.NewL1()
		}
		blk := c.l1.Peek(as.cache, pc)
		if blk == nil {
			if _, ok := as.fetch(pc); !ok {
				// Code not mapped (yet): let the Sentry fault it in rather
				// than compiling a translation that only reports this.
				c.cpu.PC = pc
				return c.signal(linux.SIGSEGV, linux.SEGV_MAPERR, pc), hostarch.Execute, platform.ErrContextSignal
			}
			// Cold code runs on the interpreter until it has run often
			// enough to be worth compiling. That is decided first, with
			// one counter: nothing is compiled for code that is still
			// cold (but for an instruction the interpreter lacks, below),
			// so the caches need not be searched for it.
			if c.p.tr.Cold(pc) {
				next, stop := bt.Interpret(&c.cpu, mem, as.space.PermTable(), nil, pc, more)
				if stop == bt.Stepped || stop == bt.Unsupported && next != pc {
					pc = next
					continue
				}
				if stop == bt.Exited {
					pc = next
					if si, at, err, done := c.exit(as, &pc); done {
						return si, at, err
					}
					continue
				}
				// The first instruction is not interpreted: compile (or
				// reuse) a block there.
			}
			if blk = as.cache.Get(pc); blk == nil {
				var err error
				blk, err = c.p.tr.Translate(as.fetch, pc)
				if err != nil {
					c.cpu.PC = pc
					return nil, hostarch.NoAccess, err
				}
				as.cache.Put(blk)
			}
			c.l1.Insert(as.cache, blk)
		}
		switch {
		case blk.Settled:
			as.cache.Link(blk)
		case blk.CountsItself():
			// It counts its entries and returned at its entry when they
			// reached the threshold.
			if blk.Entries() >= uint64(bt.HotThreshold) {
				if r := c.p.tr.Promote(as.fetch, blk, &c.cpu.X); r != nil {
					as.cache.Replace(r)
					blk = r
				}
			}
			as.cache.Link(blk)
		default:
			if blk.Hits++; blk.Hits >= bt.HotThreshold {
				if r := c.p.tr.Promote(as.fetch, blk, &c.cpu.X); r != nil {
					as.cache.Replace(r)
					blk = r
				}
				as.cache.Link(blk)
			}
		}
		atomic.StoreUint64(&c.cpu.Chain, chainBudget)
		pc = bt.Enter(blk, &c.cpu, uintptr(mem))
		if c.cpu.Exit == bt.ExitNone {
			continue
		}
		if si, at, err, done := c.exit(as, &pc); done {
			return si, at, err
		}
	}
}

// exit handles CPU.Exit after translated or interpreted code stopped at
// *pc. done means Switch returns the results; otherwise it continues at
// *pc.
func (c *context) exit(as *addressSpace, pcp *uint64) (_ *linux.SignalInfo, _ hostarch.AccessType, _ error, done bool) {
	pc := *pcp
	exit := c.cpu.Exit
	c.cpu.Exit = bt.ExitNone
	c.cpu.PC = pc
	switch exit {
	case bt.ExitSyscall:
		return nil, hostarch.NoAccess, nil, true
	case bt.ExitEmulate:
		if bt.Emulate(&c.cpu, uint32(c.cpu.ExitInsn)) {
			*pcp = c.cpu.PC
			return nil, hostarch.NoAccess, nil, false
		}
		debugf("SIGILL at %#x: %s", pc, describe(uint32(c.cpu.ExitInsn)))
		return c.signal(linux.SIGILL, illIllopc, pc), hostarch.NoAccess, platform.ErrContextSignal, true
	case bt.ExitUndefined:
		return c.signal(linux.SIGILL, illIllopc, pc), hostarch.NoAccess, platform.ErrContextSignal, true
	case bt.ExitBreak:
		return c.signal(linux.SIGTRAP, linux.TRAP_BRKPT, pc), hostarch.NoAccess, platform.ErrContextSignal, true
	case bt.ExitFetch:
		return c.signal(linux.SIGSEGV, linux.SEGV_MAPERR, pc), hostarch.Execute, platform.ErrContextSignal, true
	case bt.ExitFault:
		at := hostarch.Read
		if c.cpu.FaultWrite != 0 {
			at = hostarch.Write
		}
		if debug {
			c.faults++
			if c.faults <= 20 || c.faults%100000 == 0 {
				debugf("fault #%d pc=%#x addr=%#x write=%v perm=%d", c.faults, pc, c.cpu.FaultAddr, at.Write, as.space.Perm(c.cpu.FaultAddr))
			}
		}
		return c.signal(linux.SIGSEGV, linux.SEGV_MAPERR, c.cpu.FaultAddr), at, platform.ErrContextSignal, true
	}
	return nil, hostarch.NoAccess, fmt.Errorf("nyanjit: unknown exit %d at %#x", exit, pc), true
}

var (
	debug    = os.Getenv("NYANVM_DEBUG") != ""
	mapTrace = os.Getenv("NYANVM_DEBUG") == "map"
)

func debugf(format string, args ...any) {
	if debug {
		fmt.Fprintf(os.Stderr, "nyanvm: "+format+"\n", args...)
	}
}

func describe(insn uint32) string {
	var raw [4]byte
	binary.LittleEndian.PutUint32(raw[:], insn)
	if inst, err := arm64asm.Decode(raw[:]); err == nil {
		return fmt.Sprintf("%08x %s", insn, arm64asm.GNUSyntax(inst))
	}
	return fmt.Sprintf("%08x", insn)
}

func (c *context) signal(sig linux.Signal, code int32, addr uint64) *linux.SignalInfo {
	si := &linux.SignalInfo{Signo: int32(sig), Code: code}
	si.SetAddr(addr)
	return si
}

// Preempt implements platform.Context.
func (c *context) Preempt() {}

// Release implements platform.Context.
func (c *context) Release() {
	if c.l1 != nil {
		c.l1.Release()
		c.l1 = nil
	}
}

// FullStateChanged implements platform.Context: the Sentry changed the FP
// and SIMD state in the arch context (sigreturn, exec, ptrace), which the
// next Switch loads.
func (c *context) FullStateChanged() { c.fpLoaded = false }

// PullFullState implements platform.Context: the Sentry is about to read
// the full state (signal delivery, clone, ptrace), so the FP and SIMD state
// the CPU holds goes into the arch context.
func (c *context) PullFullState(_ platform.AddressSpace, ac *arch.Context64) error {
	if lazyFP && c.fpLoaded {
		c.storeFP(ac)
	}
	return nil
}

// PrepareSleep implements platform.Context.
func (*context) PrepareSleep() {}

// PrepareUninterruptibleSleep implements platform.Context.
func (*context) PrepareUninterruptibleSleep() {}

// PrepareStop implements platform.Context.
func (*context) PrepareStop() {}

// PrepareExecve implements platform.Context.
func (*context) PrepareExecve() {}

// PrepareExit implements platform.Context.
func (*context) PrepareExit() {}

type constructor struct{}

func (*constructor) New(opts platform.Options) (platform.Platform, error) { return New(opts) }

func (*constructor) PrecompiledSeccompInfo() []platform.SeccompInfo {
	return []platform.SeccompInfo{(*Platform)(nil).SeccompInfo()}
}

func init() {
	platform.Register("nyanjit", &constructor{})
}
