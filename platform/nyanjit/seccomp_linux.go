package nyanjit

import (
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/seccomp"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// SeccompInfo implements platform.Platform. The platform maps guest windows,
// permission tables, and executable code in the Sentry process.
func (*Platform) SeccompInfo() platform.SeccompInfo {
	return platform.StaticSeccompInfo{
		PlatformName: "nyanjit",
		Filters: seccomp.MakeSyscallRules(map[uintptr]seccomp.SyscallRule{
			unix.SYS_MMAP:     seccomp.MatchAll{},
			unix.SYS_MPROTECT: seccomp.MatchAll{},
			unix.SYS_MUNMAP:   seccomp.MatchAll{},
			unix.SYS_MADVISE:  seccomp.MatchAll{},
		}),
	}
}
