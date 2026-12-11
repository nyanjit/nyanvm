package vm

import (
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/cpuid"
)

func guestCapabilities(uint64) uint64 {
	// Apple Silicon has FP and Advanced SIMD. The stock cpuid package reads
	// Linux auxiliary vectors, so discover the optional atomic extension here.
	features := uint64(cpuid.HWCAP_FP | cpuid.HWCAP_ASIMD)
	if enabled, err := unix.SysctlUint32("hw.optional.armv8_1_atomics"); err == nil && enabled != 0 {
		features |= cpuid.HWCAP_ATOMICS
	}
	return features & uint64(guestHWCap1)
}
