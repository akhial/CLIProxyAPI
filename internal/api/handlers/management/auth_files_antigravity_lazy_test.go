package management

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestReconcileAuthFileCooldownState_AntigravityLazyExpiredToken(t *testing.T) {
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour).Format(time.RFC3339)

	newExpired := func(provider string, mutate func(*coreauth.Auth)) *coreauth.Auth {
		a := &coreauth.Auth{
			ID:       provider + "-expired",
			Provider: provider,
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{
				"access_token":  "expired-access",
				"refresh_token": "valid-refresh",
				"expired":       past,
			},
		}
		if mutate != nil {
			mutate(a)
		}
		return a
	}

	// Default (proactive) mode keeps upstream's expired-token persistent failure behavior.
	mgr := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	t.Cleanup(func() { mgr.SetConfig(&config.Config{}) })

	unavail, status, _, _ := reconcileAuthFileCooldownState(newExpired("antigravity", nil), now)
	if !unavail || status != coreauth.StatusError {
		t.Fatalf("proactive mode: reconcile = (unavailable=%v, status=%q), want (true, error)", unavail, status)
	}

	lazyCfg := &config.Config{}
	lazyCfg.Antigravity.RefreshMode = "lazy"
	mgr.SetConfig(lazyCfg)

	// Idle Antigravity auth with expired access token and valid refresh token stays active.
	unavail, status, msg, next := reconcileAuthFileCooldownState(newExpired("antigravity", nil), now)
	if unavail || status != coreauth.StatusActive || msg != "" || !next.IsZero() {
		t.Fatalf("lazy mode idle expired: reconcile = (unavailable=%v, status=%q, msg=%q, next=%v), want (false, active, \"\", zero)", unavail, status, msg, next)
	}

	// Stale orphaned Unavailable=true on an expired lazy Antigravity auth reconciles back to active.
	orphaned := newExpired("antigravity", func(a *coreauth.Auth) { a.Unavailable = true })
	unavail, status, _, _ = reconcileAuthFileCooldownState(orphaned, now)
	if unavail || status != coreauth.StatusActive {
		t.Fatalf("lazy mode orphaned unavailable: reconcile = (unavailable=%v, status=%q), want (false, active)", unavail, status)
	}

	// Without a refresh token, expiry remains a persistent auth failure.
	noRefresh := newExpired("antigravity", func(a *coreauth.Auth) { delete(a.Metadata, "refresh_token") })
	unavail, status, _, _ = reconcileAuthFileCooldownState(noRefresh, now)
	if !unavail || status != coreauth.StatusError {
		t.Fatalf("lazy mode missing refresh_token: reconcile = (unavailable=%v, status=%q), want (true, error)", unavail, status)
	}

	// Terminal auth failures (RequiresSignIn / unauthorized) stay unavailable.
	signIn := newExpired("antigravity", func(a *coreauth.Auth) { a.RequiresSignIn = true })
	unavail, status, _, _ = reconcileAuthFileCooldownState(signIn, now)
	if !unavail || status != coreauth.StatusError {
		t.Fatalf("lazy mode requires_sign_in: reconcile = (unavailable=%v, status=%q), want (true, error)", unavail, status)
	}

	// Refresh backoff still reports unavailable while NextRefreshAfter is in the future.
	backingOff := newExpired("antigravity", func(a *coreauth.Auth) { a.NextRefreshAfter = now.Add(5 * time.Minute) })
	unavail, status, _, _ = reconcileAuthFileCooldownState(backingOff, now)
	if !unavail || status != coreauth.StatusError {
		t.Fatalf("lazy mode refresh backoff: reconcile = (unavailable=%v, status=%q), want (true, error)", unavail, status)
	}

	// Non-Antigravity providers are unaffected by Antigravity's lazy refresh mode.
	unavail, status, _, _ = reconcileAuthFileCooldownState(newExpired("claude", nil), now)
	if !unavail || status != coreauth.StatusError {
		t.Fatalf("lazy mode claude expired: reconcile = (unavailable=%v, status=%q), want (true, error)", unavail, status)
	}
}
