package hostterm

import "golang.org/x/sys/unix"

func IsTerminal(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, getTermios)
	return err == nil
}
