package hwfault

import (
	"fmt"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	saSiginfo = 0x4
	saOnstack = 0x08000000
	saRestart = 0x10000000
)

const faultMapFlags = unix.MAP_PRIVATE | unix.MAP_ANONYMOUS | unix.MAP_NORESERVE

// sigaction is the kernel's struct sigaction on Linux arm64.
type sigaction struct {
	handler  uintptr
	flags    uint64
	restorer uintptr
	mask     uint64
}

var dflAction sigaction

func installSignals() error {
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
