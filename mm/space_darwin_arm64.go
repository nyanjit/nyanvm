package mm

import "golang.org/x/sys/unix"

// Map guest RAM at the native Apple Silicon page granularity. Sentry uses
// the same granularity for guest mmap, mprotect and file offsets.
const PageShift = 14

const anonymousFlags = unix.MAP_PRIVATE | unix.MAP_ANON

func populateFlags(bool) int { return 0 }

func zeroPermPages(p []byte) bool {
	// Darwin MADV_DONTNEED does not zero anonymous pages. Clear in place so
	// translated threads can keep reading the table while it is updated.
	clear(p)
	return true
}
