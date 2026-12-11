package nyanjit

import "gvisor.dev/gvisor/pkg/sentry/platform"

func (*Platform) SeccompInfo() platform.SeccompInfo {
	return platform.StaticSeccompInfo{PlatformName: "nyanjit"}
}
