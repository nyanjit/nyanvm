// Package hwfault turns hardware memory faults in generated code into jumps
// to that code's own fault handlers.
//
// nyanjit compiles a load or store that names a fault handler into an
// ordinary instruction plus an entry in the function's fault table: if the
// instruction faults, execution continues at the handler with the fault
// address in a fixed register. nyanjit installs no signal handler; this
// package does. Its SIGSEGV handler runs first (it is installed after the Go
// runtime and gVisor's safecopy have installed theirs), looks the faulting PC
// up in the registered tables, and either redirects the thread to the handler
// or chains to the handler it replaced.
//
// The handler is assembly that touches no Go state: it can run on any thread
// at any point, including inside generated code that has the Go registers in
// use. The tables it reads live outside the Go heap's reach (a page directory
// indexed by code page) and are published with atomic stores.
package hwfault

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Entry is one faulting range: an access whose code lies in [Start, End)
// continues at Target when it faults. Addresses are absolute.
type Entry struct {
	Start, End, Target uintptr
}

// The code page directory: pc>>pageShift splits into a top index (bits
// leafBits and up) and a leaf index; a leaf slot holds the record of the code
// on that page or zero. nyanjit's arenas give every function whole pages, so
// one page never holds two functions.
const (
	vaBits    = 48
	leafBits  = 18
	topBits   = vaBits - pageShift - leafBits
	pageShift = 12
	pageSize  = 1 << pageShift
)

var (
	// Read by the signal handler.
	dirTop    uintptr // [1<<topBits]uintptr of leaf addresses
	oldSegv   uintptr // the SIGSEGV handler replaced, or SIG_DFL/SIG_IGN
	oldBus    uintptr // the SIGBUS handler replaced
	dflAction sigaction

	mu       sync.Mutex
	records  = map[*Table]struct{}{}
	dir      []uintptr                 // dirTop's Go view
	leaves   = map[uintptr][]uintptr{} // leaf Go views by top index
	install  sync.Once
	errSetup error
)

const (
	saSiginfo = 0x4
	saOnstack = 0x08000000
	saRestart = 0x10000000
)

// sigaction is the kernel's struct sigaction on arm64.
type sigaction struct {
	handler  uintptr
	flags    uint64
	restorer uintptr
	mask     uint64
}

// faultTramp is the signal handler (see hwfault_arm64.s).
func faultTramp()

// trampAddr returns faultTramp's ABI0 address.
func trampAddr() uintptr

// Install installs the SIGSEGV and SIGBUS handler. It is idempotent; tables registered
// before it simply wait for it.
func Install() error {
	install.Do(func() { errSetup = setup() })
	return errSetup
}

func setup() error {
	m, err := unix.Mmap(-1, 0, 8<<topBits, unix.PROT_READ|unix.PROT_WRITE,
		unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_NORESERVE)
	if err != nil {
		return fmt.Errorf("hwfault: directory: %w", err)
	}
	mu.Lock()
	dir = unsafe.Slice((*uintptr)(unsafe.Pointer(&m[0])), 1<<topBits)
	mu.Unlock()
	atomic.StoreUintptr(&dirTop, uintptr(unsafe.Pointer(&m[0])))
	for _, h := range []struct {
		sig unix.Signal
		old *uintptr
	}{{unix.SIGSEGV, &oldSegv}, {unix.SIGBUS, &oldBus}} {
		var old sigaction
		if err := rtSigaction(h.sig, nil, &old); err != nil {
			return err
		}
		act := sigaction{
			handler: trampAddr(),
			flags:   saSiginfo | saOnstack | saRestart,
			mask:    old.mask,
		}
		atomic.StoreUintptr(h.old, old.handler)
		if err := rtSigaction(h.sig, &act, nil); err != nil {
			return err
		}
	}
	return nil
}

func rtSigaction(sig unix.Signal, act, old *sigaction) error {
	_, _, errno := unix.RawSyscall6(unix.SYS_RT_SIGACTION, uintptr(sig),
		uintptr(unsafe.Pointer(act)), uintptr(unsafe.Pointer(old)), 8, 0, 0)
	if errno != 0 {
		return fmt.Errorf("hwfault: rt_sigaction: %w", errno)
	}
	return nil
}

// Table is a registered fault table.
type Table struct {
	rec   []uintptr // [n, addrReg, (start, end, target)...]: read by the handler
	pages []uintptr // code pages it is published on
}

// A code page's slot holds a page list: [cap, n, record addresses...]. Codes
// bound together share their boundary pages, so a page can hold several
// functions' tables; the handler searches each. Lists are append-only:
// Register writes a record and then publishes the count, Remove clears an
// entry, and a full list is copied into a larger one whose address replaces
// it in the slot. A replaced list stays allocated (retired), since a
// handler may still be reading it.
var (
	pageLists = map[uintptr][]uintptr{}
	retired   [][]uintptr
)

const firstListCap = 4

// Register publishes the fault entries of one function. reg is the
// register (arm64 X number) that receives the fault address. Entries of
// different tables must not overlap. The table must be removed before the
// code is released.
func Register(reg uint16, entries []Entry) (*Table, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	if reg > 30 {
		return nil, fmt.Errorf("hwfault: address register %d", reg)
	}
	if err := Install(); err != nil {
		return nil, err
	}
	sorted := append([]Entry(nil), entries...)
	sortEntries(sorted)
	t := &Table{rec: make([]uintptr, 2+3*len(sorted))}
	t.rec[0], t.rec[1] = uintptr(len(sorted)), uintptr(reg)
	lo, hi := sorted[0].Start, sorted[0].End
	for i, e := range sorted {
		if e.End <= e.Start {
			return nil, fmt.Errorf("hwfault: empty range %#x-%#x", e.Start, e.End)
		}
		if i > 0 && e.Start < sorted[i-1].End {
			return nil, fmt.Errorf("hwfault: overlapping ranges at %#x", e.Start)
		}
		t.rec[2+3*i], t.rec[3+3*i], t.rec[4+3*i] = e.Start, e.End, e.Target
		lo, hi = min(lo, e.Start), max(hi, e.End)
	}
	if hi>>vaBits != 0 {
		return nil, errors.New("hwfault: code above the 48-bit address space")
	}
	mu.Lock()
	defer mu.Unlock()
	addr := uintptr(unsafe.Pointer(&t.rec[0]))
	for p := lo &^ (pageSize - 1); p < hi; p += pageSize {
		if err := addToPageLocked(p, addr); err != nil {
			t.unpublishLocked()
			return nil, err
		}
		t.pages = append(t.pages, p)
	}
	records[t] = struct{}{} // keeps rec alive: the directory holds a uintptr
	return t, nil
}

// addToPageLocked appends record address rec to page p's list.
func addToPageLocked(p, rec uintptr) error {
	slot, err := leafSlot(p)
	if err != nil {
		return err
	}
	list := pageLists[p]
	if list == nil || list[1] == list[0] {
		// Make (or grow) the list; entries cleared by Remove are dropped.
		n := firstListCap
		if list != nil {
			n = 2 * int(list[0])
		}
		grown := make([]uintptr, 2+n)
		grown[0] = uintptr(n)
		if list != nil {
			for _, r := range list[2 : 2+list[1]] {
				if r != 0 {
					grown[2+grown[1]] = r
					grown[1]++
				}
			}
			retired = append(retired, list)
		}
		list = grown
		pageLists[p] = list
		atomic.StoreUintptr(slot, uintptr(unsafe.Pointer(&list[0])))
	}
	n := list[1]
	atomic.StoreUintptr(&list[2+n], rec)
	atomic.StoreUintptr(&list[1], n+1)
	return nil
}

// Remove unpublishes the table. The code must no longer be running.
func (t *Table) Remove() {
	if t == nil {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	t.unpublishLocked()
	delete(records, t)
}

func (t *Table) unpublishLocked() {
	addr := uintptr(unsafe.Pointer(&t.rec[0]))
	for _, p := range t.pages {
		list := pageLists[p]
		for i := 2; i < 2+int(list[1]); i++ {
			if list[i] == addr {
				atomic.StoreUintptr(&list[i], 0)
			}
		}
	}
	t.pages = nil
}

// leafSlot returns the directory slot of code page p, making its leaf.
// mu must be held.
func leafSlot(p uintptr) (*uintptr, error) {
	ti := p >> (pageShift + leafBits)
	leaf, ok := leaves[ti]
	if !ok {
		m, err := unix.Mmap(-1, 0, 8<<leafBits, unix.PROT_READ|unix.PROT_WRITE,
			unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_NORESERVE)
		if err != nil {
			return nil, fmt.Errorf("hwfault: directory leaf: %w", err)
		}
		leaf = unsafe.Slice((*uintptr)(unsafe.Pointer(&m[0])), 1<<leafBits)
		leaves[ti] = leaf
		atomic.StoreUintptr(&dir[ti], uintptr(unsafe.Pointer(&m[0])))
	}
	return &leaf[(p>>pageShift)&(1<<leafBits-1)], nil
}

func sortEntries(es []Entry) {
	for i := 1; i < len(es); i++ {
		for j := i; j > 0 && es[j].Start < es[j-1].Start; j-- {
			es[j], es[j-1] = es[j-1], es[j]
		}
	}
}
