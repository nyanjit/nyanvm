package hwfault

import (
	"fmt"
	"sync/atomic"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

const (
	saOnstack = 0x0001
	saRestart = 0x0002
	saSiginfo = 0x0040
)

const faultMapFlags = unix.MAP_PRIVATE | unix.MAP_ANON

// sigaction is the user-space structure passed to Darwin's libc sigaction.
type sigaction struct {
	handler uintptr
	mask    uint32
	flags   int32
}

var dflAction sigaction
var libcSigaction uintptr

func installSignals() error {
	fn, err := purego.Dlsym(purego.RTLD_DEFAULT, "sigaction")
	if err != nil {
		return fmt.Errorf("hwfault: find sigaction: %w", err)
	}
	libcSigaction = fn
	var setAction func(int32, *sigaction, *sigaction) int32
	purego.RegisterFunc(&setAction, fn)
	for _, h := range []struct {
		sig unix.Signal
		old *uintptr
	}{{unix.SIGSEGV, &oldSegv}, {unix.SIGBUS, &oldBus}} {
		var old sigaction
		if setAction(int32(h.sig), nil, &old) != 0 {
			return fmt.Errorf("hwfault: read sigaction for %s", h.sig)
		}
		act := sigaction{handler: trampAddr(), mask: old.mask, flags: saSiginfo | saOnstack | saRestart}
		atomic.StoreUintptr(h.old, old.handler)
		if setAction(int32(h.sig), &act, nil) != 0 {
			return fmt.Errorf("hwfault: set sigaction for %s", h.sig)
		}
	}
	return nil
}
