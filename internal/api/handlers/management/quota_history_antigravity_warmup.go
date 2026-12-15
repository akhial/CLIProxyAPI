package management

import (
	"context"
	"errors"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	// antigravityWarmupHistoryLookback bounds the extended store read used when
	// an idle Antigravity credential had no samples inside the 48h startup window.
	antigravityWarmupHistoryLookback = 14 * 24 * time.Hour
	antigravityWarmupBaseBackoff     = 5 * time.Minute
	antigravityWarmupMaxBackoff      = 6 * time.Hour
	antigravityWarmupFollowupDelay   = time.Minute
)

func (c *quotaHistoryCollector) antigravityWarmupConfig() (config.AntigravityConfig, bool) {
	if c == nil || c.cfgSnapshot == nil {
		return config.AntigravityConfig{}, false
	}
	cfg := c.cfgSnapshot()
	if cfg == nil || !cfg.Antigravity.WeeklyResetWarmup {
		return config.AntigravityConfig{}, false
	}
	return cfg.Antigravity, true
}

func findSevenDayWindow(windows []quotaHistoryWindow) (quotaHistoryWindow, bool) {
	for _, w := range windows {
		if w.ID == quotaHistoryWindowSevenDay {
			return w, true
		}
	}
	return quotaHistoryWindow{}, false
}

// restoreAntigravitySevenDayFromStore loads the latest retained sample for an
// idle Antigravity credential whose last sample predated the 48h startup window.
func (c *quotaHistoryCollector) restoreAntigravitySevenDayFromStore(authID string, state *quotaHistoryAuthState, now time.Time) {
	if state.warmupHistoryChecked || c.store == nil {
		return
	}
	state.warmupHistoryChecked = true
	samples, errRead := c.store.Read(now.Add(-antigravityWarmupHistoryLookback), now)
	if errRead != nil {
		return
	}
	var latest quotaHistorySample
	found := false
	for _, s := range samples {
		if s.AuthID != authID {
			continue
		}
		if !found || s.T > latest.T {
			latest = s
			found = true
		}
	}
	if !found {
		return
	}
	sampledAt := time.UnixMilli(latest.T)
	if sampledAt.After(state.lastSample) {
		state.lastSample = sampledAt
		state.windows = latest.Windows
		if latest.Plan != "" {
			state.plan = latest.Plan
		}
	}
}

func (c *quotaHistoryCollector) runAntigravityWarmup(ctx context.Context, auth *coreauth.Auth, model, message string) (string, error) {
	if c.warmupFunc != nil {
		return c.warmupFunc(ctx, auth, model, message)
	}
	mgr := c.antigravityManager()
	if mgr == nil {
		return "", errors.New("antigravity warmup: auth manager unavailable")
	}
	return mgr.ExecuteAntigravityWarmup(ctx, auth.ID, model, message)
}

// maybeWarmupAntigravity checks whether an idle Antigravity credential's
// 7-day quota reset has passed without a new countdown starting, and if so
// sends a lightweight chat message ("Hi Neon!" to gemini-4-neon by default)
// followed by a quota poll so its next 7-day clock starts immediately.
// Returns true when this tick handled the credential (warmup or follow-up poll).
func (c *quotaHistoryCollector) maybeWarmupAntigravity(ctx context.Context, auth *coreauth.Auth, state *quotaHistoryAuthState, now time.Time) bool {
	agyCfg, enabled := c.antigravityWarmupConfig()
	if !enabled || auth == nil || state == nil {
		return false
	}
	if endsAt, okEnd := coreauth.SubscriptionEndsAt(auth); okEnd && !now.Before(endsAt) {
		return false
	}

	// Follow-up quota poll after a recent warmup in case upstream quota
	// propagation lagged a few seconds behind the warmup inference call.
	if state.warmupPollPending {
		if now.Before(state.warmupPollAt) {
			return false
		}
		state.warmupPollPending = false
		if errPoll := c.poll(ctx, auth, "antigravity", state, now, ""); errPoll != nil {
			if ctx.Err() == nil {
				c.logEntry(auth, "antigravity").WithError(errPoll).Warn("quota history: post-warmup follow-up poll failed")
			}
		} else if w, ok := findSevenDayWindow(state.windows); ok && w.ResetAt > now.UnixMilli() {
			c.logEntry(auth, "antigravity").WithField("reset_at", time.UnixMilli(w.ResetAt).UTC().Format(time.RFC3339)).Info("quota history: antigravity weekly-reset warmup confirmed")
		}
		return true
	}

	if !state.warmupRetryAt.IsZero() && now.Before(state.warmupRetryAt) {
		return false
	}

	sevenDay, ok := findSevenDayWindow(state.windows)
	if !ok {
		c.restoreAntigravitySevenDayFromStore(auth.ID, state, now)
		sevenDay, ok = findSevenDayWindow(state.windows)
	}
	if !ok || sevenDay.ResetAt <= 0 {
		return false
	}

	resetTime := time.UnixMilli(sevenDay.ResetAt)
	delay := agyCfg.WeeklyResetWarmupDelayDuration()
	if now.Before(resetTime.Add(delay)) {
		return false
	}
	if state.warmupResetAt == sevenDay.ResetAt {
		return false
	}

	model := agyCfg.EffectiveWeeklyResetWarmupModel()
	c.logEntry(auth, "antigravity").
		WithField("expired_reset_at", resetTime.UTC().Format(time.RFC3339)).
		WithField("model", model).
		Info("quota history: sending antigravity weekly-reset warmup")

	token, errWarm := c.runAntigravityWarmup(ctx, auth, model, coreauth.AntigravityWarmupDefaultMessage)
	if errWarm != nil {
		if ctx.Err() != nil {
			return true
		}
		state.warmupFailures++
		backoff := antigravityWarmupBaseBackoff << min(state.warmupFailures-1, 6)
		if backoff > antigravityWarmupMaxBackoff {
			backoff = antigravityWarmupMaxBackoff
		}
		state.warmupRetryAt = now.Add(backoff)
		c.logEntry(auth, "antigravity").
			WithError(errWarm).
			WithField("retry_in", backoff.String()).
			Warn("quota history: antigravity weekly-reset warmup failed")
		return true
	}

	state.warmupFailures = 0
	state.warmupRetryAt = time.Time{}
	state.warmupResetAt = sevenDay.ResetAt

	// Immediately poll quota using the freshly refreshed token to capture the
	// newly started 7-day reset timestamp. If propagation lags, schedule one
	// follow-up poll a minute later.
	if errPoll := c.poll(ctx, auth, "antigravity", state, now, token); errPoll != nil {
		if ctx.Err() == nil {
			c.logEntry(auth, "antigravity").WithError(errPoll).Warn("quota history: immediate post-warmup poll failed; scheduling follow-up")
			state.warmupPollPending = true
			state.warmupPollAt = now.Add(antigravityWarmupFollowupDelay)
		}
		return true
	}
	if updated, okUpdated := findSevenDayWindow(state.windows); !okUpdated || updated.ResetAt <= now.UnixMilli() {
		state.warmupPollPending = true
		state.warmupPollAt = now.Add(antigravityWarmupFollowupDelay)
	} else {
		c.logEntry(auth, "antigravity").
			WithField("reset_at", time.UnixMilli(updated.ResetAt).UTC().Format(time.RFC3339)).
			Info("quota history: antigravity weekly-reset warmup started new 7d window")
	}
	return true
}
