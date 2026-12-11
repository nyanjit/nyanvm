package hwfault

import (
	"os"
	"runtime/debug"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func probeLoad(addr uintptr) uintptr
func probeRecover(addr uintptr) uintptr
func probeAddrs() (load, recover uintptr)

func TestRedirect(t *testing.T) {
	if err := Install(); err != nil {
		t.Fatal(err)
	}
	hostPageSize := os.Getpagesize()
	m, err := unix.Mmap(-1, 0, 2*hostPageSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(m)
	if err := unix.Mprotect(m[hostPageSize:], unix.PROT_NONE); err != nil {
		t.Fatal(err)
	}
	base := uintptr(unsafe.Pointer(&m[0]))
	*(*uint64)(unsafe.Pointer(&m[8])) = 42

	load, rec := probeAddrs()
	for _, reg := range []uint16{16, 9} {
		tab, err := Register(reg, []Entry{{load, load + 24, rec}})
		if err != nil {
			t.Fatal(err)
		}
		if got := probeLoad(base + 8); got != 42 {
			t.Errorf("x%d: accessible load = %d", reg, got)
		}
		bad := base + uintptr(hostPageSize) + 24
		if got := probeLoad(bad); got != bad {
			t.Errorf("x%d: fault address = %#x, want %#x", reg, got, bad)
		}
		tab.Remove()
	}
}

// TestChain checks that faults outside registered code still reach Go.
func TestChain(t *testing.T) {
	if err := Install(); err != nil {
		t.Fatal(err)
	}
	m, err := unix.Mmap(-1, 0, os.Getpagesize(), unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(m)
	old := debug.SetPanicOnFault(true)
	defer debug.SetPanicOnFault(old)
	defer func() {
		if recover() == nil {
			t.Error("fault in Go code did not panic")
		}
	}()
	sink = *(*byte)(unsafe.Pointer(&m[0]))
}

var sink byte

// TestSharedPage registers several tables on one code page, as codes bound
// together share boundary pages, enough to grow the page's list, and checks
// that a fault is found in whichever of them covers it.
func TestSharedPage(t *testing.T) {
	m, err := unix.Mmap(-1, 0, os.Getpagesize(), unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(m)
	bad := uintptr(unsafe.Pointer(&m[0])) + 40
	load, rec := probeAddrs()
	var tabs []*Table
	defer func() {
		for _, tab := range tabs {
			tab.Remove()
		}
	}()
	reg := func(es ...Entry) {
		tab, err := Register(16, es)
		if err != nil {
			t.Fatal(err)
		}
		tabs = append(tabs, tab)
	}
	// Before the probe's load (at +12) and after the function, on its page.
	reg(Entry{load, load + 8, rec})
	for i := uintptr(0); i < 3; i++ {
		reg(Entry{load + 0x400 + 8*i, load + 0x404 + 8*i, rec})
	}
	reg(Entry{load + 8, load + 24, rec}) // covers the load
	for i := uintptr(3); i < 9; i++ {
		reg(Entry{load + 0x400 + 8*i, load + 0x404 + 8*i, rec})
	}
	if got := probeLoad(bad); got != bad {
		t.Errorf("fault address = %#x, want %#x", got, bad)
	}
}
