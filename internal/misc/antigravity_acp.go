package misc

import (
	"fmt"
	"runtime"
	"strings"
)

const (
	// AntigravityCLIVersion and AntigravityCLIChangelist match the official
	// Antigravity CLI/ACP binary (1.5.25); the changelist is its build stamp.
	AntigravityCLIVersion    = "1.5.25"
	AntigravityCLIChangelist = "1036773067"
	// AntigravityDefaultHostPath is the ACP host agy reports when the request
	// names none (X-ACP-Host): the T3 Code build seen in native agy traffic.
	AntigravityDefaultHostPath = "t3-code/0.1.15-nightly.20261206.5799"
)

// AntigravityNextProtos returns the ALPN protocols native Antigravity offers
// on its Cloud Code connections: http/1.1 only.
func AntigravityNextProtos() []string {
	return []string{"http/1.1"}
}

// AntigravityDefaultArchForOS returns the default CPU architecture reported for
// an Antigravity CLI User-Agent when the client architecture is unknown: arm64
// on macOS (darwin) and amd64 on Linux/Windows/other platforms.
func AntigravityDefaultArchForOS(osType string) string {
	if strings.EqualFold(strings.TrimSpace(osType), "darwin") {
		return "arm64"
	}
	return "amd64"
}

// AntigravityCLIUserAgent formats the official Antigravity CLI/ACP User-Agent string.
func AntigravityCLIUserAgent(osType, arch, hostPath string) string {
	hostPath = strings.TrimSpace(hostPath)
	if hostPath == "" {
		hostPath = AntigravityDefaultHostPath
	}
	return AntigravityCLIBaseUserAgent(osType, arch) + "; host_path=" + hostPath + ")"
}

// AntigravityCLIServiceUserAgent formats the User-Agent agy sends on calls made
// outside a host session (loadCodeAssist, fetchAvailableModels, quota and the
// like): the CLI User-Agent without host_path.
func AntigravityCLIServiceUserAgent(osType, arch string) string {
	return AntigravityCLIBaseUserAgent(osType, arch) + ")"
}

// AntigravityCLIBaseUserAgent returns the CLI User-Agent up to, but excluding,
// the optional host_path field and the closing parenthesis.
func AntigravityCLIBaseUserAgent(osType, arch string) string {
	osType = strings.TrimSpace(osType)
	if osType == "" {
		osType = runtime.GOOS
	}
	arch = strings.TrimSpace(arch)
	if arch == "" {
		arch = AntigravityDefaultArchForOS(osType)
	}
	return fmt.Sprintf(
		"antigravity/cli/%s (aidev_client; os_type=%s; arch=%s; cl=%s; auth_method=consumer; datacollection_opt_in=false",
		AntigravityCLIVersion,
		osType,
		arch,
		AntigravityCLIChangelist,
	)
}
