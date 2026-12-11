package vm

func guestCapabilities(host uint64) uint64 {
	return host & uint64(guestHWCap1)
}
