// Package mm manages a guest address space: one reserved host window per
// guest process and a page permission table for it. Guest address a lives at
// host address Base + (a & Mask). Translated code applies the mask on every
// access, so it can never leave the window and its trailing guard, and it
// checks the permission table first, so faults are reported precisely
// instead of as host signals.
//
// The Sentry keeps the virtual memory bookkeeping (VMAs, copy-on-write);
// this package only mirrors what it maps.
package mm

import (
	"fmt"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	PageShift = 12
	PageSize  = 1 << PageShift
	// WindowBits sizes the guest address space: 512 GiB, Linux's arm64
	// 39-bit VA configuration (the platform tells gVisor so).
	WindowBits = 39
	WindowSize = uint64(1) << WindowBits
	Mask       = WindowSize - 1
	// guardSize follows the window so that an access of up to 64 bytes at
	// the last masked address hits inaccessible memory, not a neighbour.
	guardSize = 1 << 16
)

// Prot bits match PROT_*.
const (
	ProtRead  = unix.PROT_READ
	ProtWrite = unix.PROT_WRITE
	ProtExec  = unix.PROT_EXEC
)

// Permission bits in the table, matching bt.Perm*.
const (
	permRead  = 1
	permWrite = 2
	permExec  = 4
)

// Space is a guest address space.
type Space struct {
	mu     sync.Mutex
	region []byte // the whole reservation, window plus guard
	perm   []byte // one byte per guest page

	// CodeChanged is called with a guest range whose contents or
	// executability may have changed, so translations of it must be dropped.
	CodeChanged func(start, end uint64)

	// Permission-table ranges that may be nonzero (see noteDirty).
	dirty      [][2]uint64
	dirtyPages uint64
	dirtyAll   bool
}

// reservations recycles windows and permission tables: every fork and exec
// makes an address space and every exit releases one, and reserving and
// releasing them took four system calls each time; a recycled one is reset
// with two.
var reservations struct {
	sync.Mutex
	free []reservation
}

type reservation struct {
	region, perm []byte
	dirty        [][2]uint64 // permission-table ranges to clear; nil: all
}

const maxFreeReservations = 8

// New reserves a window and permission table, recycled when possible.
func New() (*Space, error) {
	reservations.Lock()
	if n := len(reservations.free); n > 0 {
		r := reservations.free[n-1]
		reservations.free = reservations.free[:n-1]
		reservations.Unlock()
		return &Space{region: r.region, perm: r.perm}, nil
	}
	reservations.Unlock()
	region, err := unix.Mmap(-1, 0, int(WindowSize+guardSize), unix.PROT_NONE,
		unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_NORESERVE)
	if err != nil {
		return nil, fmt.Errorf("mm: reserve window: %w", err)
	}
	perm, err := unix.Mmap(-1, 0, int(WindowSize>>PageShift), unix.PROT_READ|unix.PROT_WRITE,
		unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_NORESERVE)
	if err != nil {
		unix.Munmap(region)
		return nil, fmt.Errorf("mm: reserve permission table: %w", err)
	}
	return &Space{region: region, perm: perm}, nil
}

// Base returns the host address of guest address 0.
func (s *Space) Base() uintptr { return uintptr(unsafe.Pointer(&s.region[0])) }

// PermBase returns the host address of the page permission table.
func (s *Space) PermBase() uintptr { return uintptr(unsafe.Pointer(&s.perm[0])) }

// PermTable returns the page permission table's address.
func (s *Space) PermTable() unsafe.Pointer { return unsafe.Pointer(&s.perm[0]) }

// Perm returns the permission bits of the page holding addr.
func (s *Space) Perm(addr uint64) byte { return s.perm[(addr&Mask)>>PageShift] }

// Host returns the host pointer for a guest address.
func (s *Space) Host(addr uint64) unsafe.Pointer {
	return unsafe.Add(unsafe.Pointer(&s.region[0]), uintptr(addr&Mask))
}

// Close releases the window and the table.
func (s *Space) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.region == nil {
		return nil
	}
	r := reservation{s.region, s.perm, s.dirty}
	if s.dirtyAll {
		r.dirty = nil
	} else if r.dirty == nil {
		r.dirty = [][2]uint64{}
	}
	s.region, s.perm, s.dirty = nil, nil, nil
	if recycle(r) {
		return nil
	}
	err := unix.Munmap(r.region)
	unix.Munmap(r.perm)
	return err
}

// recycle resets r to a fresh reservation (every guest mapping replaced by
// inaccessible reserved memory, the permission table zeroed) and keeps it
// for New. It reports false when r should be released instead.
func recycle(r reservation) bool {
	reservations.Lock()
	full := len(reservations.free) >= maxFreeReservations
	reservations.Unlock()
	if full {
		return false
	}
	base := uintptr(unsafe.Pointer(&r.region[0]))
	if _, _, errno := unix.Syscall6(unix.SYS_MMAP, base, uintptr(len(r.region)), unix.PROT_NONE,
		unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_FIXED|unix.MAP_NORESERVE, ^uintptr(0), 0); errno != 0 {
		return false
	}
	if r.dirty == nil {
		if unix.Madvise(r.perm, unix.MADV_DONTNEED) != nil {
			return false
		}
	} else {
		for _, d := range r.dirty {
			clear(r.perm[d[0]:d[1]])
		}
		r.dirty = nil
	}
	reservations.Lock()
	defer reservations.Unlock()
	if len(reservations.free) >= maxFreeReservations {
		return false
	}
	reservations.free = append(reservations.free, r)
	return true
}

func permOf(prot int) byte {
	var p byte
	if prot&(ProtRead|ProtWrite) != 0 {
		p |= permRead
	}
	if prot&ProtWrite != 0 {
		p |= permWrite
	}
	if prot&ProtExec != 0 {
		p |= permExec
	}
	return p
}

// hostProt keeps guest-executable pages readable: the translator reads code
// through the window. Host pages are never executable.
func hostProt(prot int) int {
	p := prot &^ ProtExec
	if prot&ProtExec != 0 {
		p |= ProtRead
	}
	return p
}

func (s *Space) check(start, length uint64) error {
	if start&(PageSize-1) != 0 || length&(PageSize-1) != 0 || length == 0 || start+length > WindowSize || start+length < start {
		return unix.EINVAL
	}
	return nil
}

func (s *Space) setPerm(start, end uint64, prot int) {
	p := permOf(prot)
	lo, hi := start>>PageShift, end>>PageShift
	if p == 0 && hi-lo >= 2*PageSize {
		// Clearing a large range: release whole table pages (they read
		// back as zero) instead of writing every byte.
		alo, ahi := (lo+PageSize-1)&^(PageSize-1), hi&^(PageSize-1)
		if err := unix.Madvise(s.perm[alo:ahi], unix.MADV_DONTNEED); err == nil {
			clear(s.perm[lo:alo])
			clear(s.perm[ahi:hi])
			return
		}
	}
	t := s.perm[lo:hi]
	for i := range t {
		t[i] = p
	}
	if p != 0 {
		s.noteDirty(lo, hi)
	}
}

// noteDirty records that permission-table entries [lo, hi) may be nonzero,
// so that recycling the table clears just them instead of releasing all
// 128 MiB of it with a system call. Too many ranges fall back to that.
func (s *Space) noteDirty(lo, hi uint64) {
	if s.dirtyAll {
		return
	}
	if n := len(s.dirty); n > 0 && s.dirty[n-1][1] >= lo && s.dirty[n-1][0] <= hi {
		s.dirty[n-1] = [2]uint64{min(s.dirty[n-1][0], lo), max(s.dirty[n-1][1], hi)}
		return
	}
	if s.dirtyPages += hi - lo; len(s.dirty) >= maxDirtyRanges || s.dirtyPages > maxDirtyPages {
		s.dirty, s.dirtyAll = nil, true
		return
	}
	s.dirty = append(s.dirty, [2]uint64{lo, hi})
}

const (
	maxDirtyRanges = 256
	maxDirtyPages  = 1 << 16
)

// MapFD maps length bytes of host file fd at offset off, shared, at a fixed
// guest address. The platform maps the Sentry's memory file this way.
func (s *Space) MapFD(start, length uint64, prot, fd int, off uint64, populate bool) error {
	if err := s.check(start, length); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	flags := unix.MAP_SHARED | unix.MAP_FIXED
	if populate {
		flags |= unix.MAP_POPULATE
	}
	_, _, errno := unix.Syscall6(unix.SYS_MMAP, s.Base()+uintptr(start), uintptr(length), uintptr(hostProt(prot)),
		uintptr(flags), uintptr(fd), uintptr(off))
	if errno != 0 {
		return errno
	}
	s.setPerm(start, start+length, prot)
	if s.CodeChanged != nil {
		s.CodeChanged(start, start+length)
	}
	return nil
}

// Unmap makes a guest range inaccessible again.
func (s *Space) Unmap(start, length uint64) error {
	if err := s.check(start, length); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setPerm(start, start+length, 0)
	_, _, errno := unix.Syscall6(unix.SYS_MMAP, s.Base()+uintptr(start), uintptr(length), unix.PROT_NONE,
		unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_FIXED|unix.MAP_NORESERVE, ^uintptr(0), 0)
	if errno != 0 {
		return errno
	}
	if s.CodeChanged != nil {
		s.CodeChanged(start, start+length)
	}
	return nil
}
