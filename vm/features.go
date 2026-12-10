package vm

import (
	"fmt"
	"unsafe"

	"gvisor.dev/gvisor/pkg/cpuid"
)

// Guest-visible CPU features: only what the translator implements. Guests
// choose code paths (string routines, atomics) from AT_HWCAP, so advertising
// a feature the translator lacks turns into SIGILL.
const (
	guestHWCap1 = cpuid.HWCAP_FP | cpuid.HWCAP_ASIMD | cpuid.HWCAP_ATOMICS | cpuid.HWCAP_EVTSTRM
	guestHWCap2 = 0
)

// guestFeatureSet returns the host feature set with its HWCAP words masked.
// FeatureSet keeps them unexported (pkg/cpuid's hwCap{hwCap1, hwCap2} is the
// struct's first field), so they are masked in place and the result checked
// through the public accessors.
func guestFeatureSet() (cpuid.FeatureSet, error) {
	fs := cpuid.HostFeatureSet()
	words := (*[2]uint64)(unsafe.Pointer(&fs))
	want1, want2 := words[0]&uint64(guestHWCap1), words[1]&uint64(guestHWCap2)
	words[0], words[1] = want1, want2
	if fs.AllowedHWCap1() != want1&fs.AllowedHWCap1() || fs.AllowedHWCap1()&^uint64(guestHWCap1) != 0 ||
		fs.AllowedHWCap2()&^uint64(guestHWCap2) != 0 || !fs.HasFeature(cpuid.ARM64FeatureFP) {
		return fs, fmt.Errorf("vm: cpuid.FeatureSet layout changed; cannot restrict HWCAP")
	}
	return fs, nil
}
