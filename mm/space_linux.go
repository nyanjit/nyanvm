package mm

import "golang.org/x/sys/unix"

const PageShift = 12

const anonymousFlags = unix.MAP_PRIVATE | unix.MAP_ANONYMOUS | unix.MAP_NORESERVE

func populateFlags(populate bool) int {
	if populate {
		return unix.MAP_POPULATE
	}
	return 0
}

func zeroPermPages(p []byte) bool {
	return unix.Madvise(p, unix.MADV_DONTNEED) == nil
}
