package management

import (
	"context"
	"slices"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// antigravityRecoveryCheckInterval is how old the last sample of an exhausted inactive
// Antigravity account must be before its quota is read again.
const antigravityRecoveryCheckInterval = 3 * time.Hour

// prepareAntigravityRecoveryCheck returns the token to read the quota of an inactive
// account marked as out of quota, and a callback that makes the account available again
// when the recorded sample has quota left. The read deliberately does not wait for the
// active account to go idle.
func (c *quotaHistoryCollector) prepareAntigravityRecoveryCheck(ctx context.Context, mgr *coreauth.Manager, auth *coreauth.Auth, state *quotaHistoryAuthState, now time.Time) (string, func(), bool) {
	token, ok := quotaHistoryCachedAntigravityToken(auth, now)
	if !ok {
		var errRefresh error
		if token, errRefresh = mgr.RefreshAntigravityForQuotaRecheck(ctx, auth); errRefresh != nil {
			if ctx.Err() == nil {
				c.recordPollFailure(auth, "antigravity", state, now, errRefresh)
			}
			return "", nil, false
		}
	}
	done := func() {
		exhausted := slices.ContainsFunc(state.windows, func(w quotaHistoryWindow) bool { return w.Used >= 100 })
		if !state.lastSample.Equal(now) || exhausted || c.resetCooldown == nil {
			return
		}
		c.resetCooldown(ctx, auth)
		c.logEntry(auth, "antigravity").Info("quota history: inactive antigravity account has quota again")
	}
	return token, done, true
}
