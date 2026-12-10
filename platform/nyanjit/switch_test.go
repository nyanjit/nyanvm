package nyanjit

import (
	"encoding/binary"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	pkgcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/usermem"
)

const pageSize = 4096

// memfdFile is a memmap.File over a memfd, standing in for the Sentry's
// memory file.
type memfdFile struct {
	memmap.DefaultMemoryType
	fd int
}

func (f *memfdFile) IncRef(memmap.FileRange, uint32) {}
func (f *memfdFile) DecRef(memmap.FileRange)         {}
func (f *memfdFile) MapInternal(memmap.FileRange, hostarch.AccessType) (safemem.BlockSeq, error) {
	return safemem.BlockSeq{}, unix.EINVAL
}
func (f *memfdFile) BufferReadAt(uint64, []byte) (uint64, error)  { return 0, unix.EINVAL }
func (f *memfdFile) BufferWriteAt(uint64, []byte) (uint64, error) { return 0, unix.EINVAL }
func (f *memfdFile) DataFD(memmap.FileRange) (int, error)         { return f.fd, nil }
func (f *memfdFile) FD() int                                      { return f.fd }

// fakeMM gives Switch its address space; nothing else is used.
type fakeMM struct {
	usermem.IO
	as platform.AddressSpace
}

func (m *fakeMM) MMap(pkgcontext.Context, memmap.MMapOpts) (hostarch.Addr, error) {
	return 0, unix.EINVAL
}
func (m *fakeMM) AddressSpace() platform.AddressSpace { return m.as }
func (m *fakeMM) FindVMAByName(hostarch.AddrRange, string) (hostarch.Addr, uint64, error) {
	return 0, 0, unix.EINVAL
}

func TestSwitch(t *testing.T) {
	p, err := New(platform.Options{})
	if err != nil {
		t.Fatal(err)
	}
	as, err := p.NewAddressSpace(platform.AddressSpaceOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer as.Release()

	fd, err := unix.MemfdCreate("nyanjit-test", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	page := make([]byte, 2*pageSize)
	for i, insn := range []uint32{
		0xd2800808, // mov x8, #64
		0xd4000001, // svc #0
		0xf9400020, // ldr x0, [x1]
		0xd2800ba8, // mov x8, #93
		0xd4000001, // svc #0
	} {
		binary.LittleEndian.PutUint32(page[4*i:], insn)
	}
	binary.LittleEndian.PutUint64(page[pageSize:], 0x1234)
	if _, err := unix.Pwrite(fd, page, 0); err != nil {
		t.Fatal(err)
	}
	f := &memfdFile{fd: fd}
	const code, data = 0x10000, 0x20000
	if err := as.MapFile(code, f, memmap.FileRange{Start: 0, End: pageSize}, hostarch.ReadExecute, false); err != nil {
		t.Fatal(err)
	}

	ctx := pkgcontext.Background()
	c := p.NewContext(ctx)
	defer c.Release()
	ac := arch.New(arch.ARM64)
	ac.SetIP(code)
	ac.Regs.Regs[1] = data
	m := &fakeMM{as: as}

	// 1. A system call.
	if si, _, err := c.Switch(ctx, m, ac, 0); err != nil {
		t.Fatalf("switch 1: %v %+v", err, si)
	}
	if ac.Regs.Regs[8] != 64 || ac.IP() != code+8 {
		t.Fatalf("after syscall: x8=%d pc=%#x", ac.Regs.Regs[8], ac.IP())
	}

	// 2. A load from an unmapped page faults precisely.
	si, at, err := c.Switch(ctx, m, ac, 0)
	if err != platform.ErrContextSignal || linux.Signal(si.Signo) != linux.SIGSEGV || si.Addr() != data || !at.Read || at.Write {
		t.Fatalf("switch 2: err=%v si=%+v at=%v", err, si, at)
	}
	if ac.IP() != code+8 {
		t.Fatalf("fault pc = %#x, want %#x", ac.IP(), code+8)
	}

	// 3. The Sentry maps the page; the load retries and the next syscall
	// comes back.
	if err := as.MapFile(data, f, memmap.FileRange{Start: pageSize, End: 2 * pageSize}, hostarch.Read, false); err != nil {
		t.Fatal(err)
	}
	if si, _, err := c.Switch(ctx, m, ac, 0); err != nil {
		t.Fatalf("switch 3: %v %+v", err, si)
	}
	if ac.Regs.Regs[0] != 0x1234 || ac.Regs.Regs[8] != 93 || ac.IP() != code+20 {
		t.Fatalf("after retry: x0=%#x x8=%d pc=%#x", ac.Regs.Regs[0], ac.Regs.Regs[8], ac.IP())
	}

	// 4. A pending interrupt stops the context before it runs.
	c.Interrupt()
	if _, _, err := c.Switch(ctx, m, ac, 0); err != platform.ErrContextInterrupt {
		t.Fatalf("switch 4: %v", err)
	}
}
