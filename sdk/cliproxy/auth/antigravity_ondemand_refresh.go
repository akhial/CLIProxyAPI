package auth

import (
	"strings"
	"sync/atomic"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// antigravityLazyRefresh mirrors the Manager's antigravity refresh-mode: true for
// "lazy" (tokens refresh only when a request needs them). It is process-wide, like
// the provider refresh-lead registry: the service runs one Manager, which sets it
// whenever it stores a runtime config, and a new Manager starts from the default.
var antigravityLazyRefresh atomic.Bool

func storeAntigravityLazyRefresh(cfg *internalconfig.Config) {
	antigravityLazyRefresh.Store(!RefreshPolicyForConfig(cfg).Background("antigravity"))
}

// AntigravityAllowsExpiredOnDemandRefresh reports whether an Antigravity auth
// with an expired or previously 401-rejected access token should remain
// selectable so the executor can refresh it on demand. Only in lazy refresh mode:
// there is no background refresh, and upstream's lazy discovery wakes credentials
// one at a time, so without this the router could only pick the warm ones.
func AntigravityAllowsExpiredOnDemandRefresh(auth *Auth, now time.Time) bool {
	return antigravityAllowsExpiredOnDemandRefresh(auth, now)
}

func antigravityAllowsExpiredOnDemandRefresh(auth *Auth, now time.Time) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		return false
	}
	if auth.Disabled || auth.Status == StatusDisabled || auth.RequiresSignIn {
		return false
	}
	if hasUnauthorizedAuthFailure(auth) || hasDisabledInvalidGrantFailure(auth) || authHasUnchangedRejectedRefreshToken(auth) {
		return false
	}
	if !auth.NextRefreshAfter.IsZero() && auth.NextRefreshAfter.After(now) {
		return false
	}
	if authRefreshToken(auth) == "" {
		return false
	}
	if authPreferredInterval(auth) > 0 {
		return false
	}
	if _, hasEvaluator := auth.Runtime.(RefreshEvaluator); hasEvaluator {
		return false
	}
	return antigravityLazyRefresh.Load()
}
