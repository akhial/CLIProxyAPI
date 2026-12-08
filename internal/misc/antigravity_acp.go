package misc

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
)

const (
	// AntigravityCLIVersion and AntigravityCLIChangelist match the official
	// Antigravity CLI/ACP binary (1.5.26); the changelist is its build stamp.
	AntigravityCLIVersion    = "1.5.26"
	AntigravityCLIChangelist = "1038183979"
	// AntigravityDefaultHostPath is the ACP host agy reports when the request
	// names none (X-ACP-Host): the T3 Code build seen in native agy traffic.
	AntigravityDefaultHostPath = "t3-code/0.1.16-nightly.20261208.5901"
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

// antigravityTelemetry maps an auth ID to its Cloud Code telemetry setting
// (fetchUserInfo userSettings.telemetryEnabled).
var antigravityTelemetry sync.Map

// SetAntigravityTelemetryEnabled records an account's telemetry setting. agy
// reports datacollection_opt_in=false in its User-Agent only while telemetry is
// off, so the User-Agent follows the account.
func SetAntigravityTelemetryEnabled(authID string, enabled bool) {
	if authID = strings.TrimSpace(authID); authID != "" {
		antigravityTelemetry.Store(authID, enabled)
	}
}

// antigravityDataCollectionField returns the User-Agent opt-out field for an
// account; unknown accounts keep the opt-out, the consumer default.
func antigravityDataCollectionField(authID string) string {
	if enabled, ok := antigravityTelemetry.Load(strings.TrimSpace(authID)); ok && enabled.(bool) {
		return ""
	}
	return "; datacollection_opt_in=false"
}

// AntigravityCLIUserAgent formats the official Antigravity CLI/ACP User-Agent string.
func AntigravityCLIUserAgent(osType, arch, hostPath string) string {
	return AntigravityCLIUserAgentForAuth("", osType, arch, hostPath)
}

// AntigravityCLIUserAgentForAuth is AntigravityCLIUserAgent for a given account.
func AntigravityCLIUserAgentForAuth(authID, osType, arch, hostPath string) string {
	hostPath = strings.TrimSpace(hostPath)
	if hostPath == "" {
		hostPath = AntigravityDefaultHostPath
	}
	return antigravityCLIBaseUserAgent(authID, osType, arch) + "; host_path=" + hostPath + ")"
}

// AntigravityCLIServiceUserAgent formats the User-Agent agy sends on calls made
// outside a host session (loadCodeAssist, fetchAvailableModels, quota and the
// like): the CLI User-Agent without host_path.
func AntigravityCLIServiceUserAgent(authID, osType, arch string) string {
	return antigravityCLIBaseUserAgent(authID, osType, arch) + ")"
}

// antigravityCLIBaseUserAgent returns the CLI User-Agent up to, but excluding,
// the optional host_path field and the closing parenthesis.
func antigravityCLIBaseUserAgent(authID, osType, arch string) string {
	osType = strings.TrimSpace(osType)
	if osType == "" {
		osType = runtime.GOOS
	}
	arch = strings.TrimSpace(arch)
	if arch == "" {
		arch = AntigravityDefaultArchForOS(osType)
	}
	return fmt.Sprintf(
		"antigravity/cli/%s (aidev_client; os_type=%s; arch=%s; cl=%s; auth_method=consumer%s",
		AntigravityCLIVersion,
		osType,
		arch,
		AntigravityCLIChangelist,
		antigravityDataCollectionField(authID),
	)
}
