package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type singleAccountStatusErr struct {
	status     int
	code       string
	retryAfter *time.Duration
}

func (e singleAccountStatusErr) Error() string              { return e.code }
func (e singleAccountStatusErr) StatusCode() int            { return e.status }
func (e singleAccountStatusErr) ErrorCode() string          { return e.code }
func (e singleAccountStatusErr) RetryAfter() *time.Duration { return e.retryAfter }

type singleAccountExecutor struct {
	mu      sync.Mutex
	calls   []string
	fail    func(authID string) error
	stream  func(ctx context.Context, a *Auth) (*cliproxyexecutor.StreamResult, error)
	refresh func(ctx context.Context, a *Auth) (*Auth, error)
}

func (e *singleAccountExecutor) Identifier() string { return "antigravity" }
func (e *singleAccountExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}
func (e *singleAccountExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func (e *singleAccountExecutor) Execute(_ context.Context, a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.calls = append(e.calls, a.ID)
	fail := e.fail
	e.mu.Unlock()
	if fail != nil {
		if err := fail(a.ID); err != nil {
			return cliproxyexecutor.Response{}, err
		}
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *singleAccountExecutor) ExecuteStream(ctx context.Context, a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.mu.Lock()
	e.calls = append(e.calls, a.ID)
	stream := e.stream
	e.mu.Unlock()
	if stream != nil {
		return stream(ctx, a)
	}
	return nil, errors.New("not implemented")
}

func (e *singleAccountExecutor) Refresh(ctx context.Context, a *Auth) (*Auth, error) {
	e.mu.Lock()
	refresh := e.refresh
	e.mu.Unlock()
	if refresh != nil {
		return refresh(ctx, a)
	}
	return a, nil
}

func (e *singleAccountExecutor) setFail(fail func(authID string) error) {
	e.mu.Lock()
	e.fail = fail
	e.mu.Unlock()
}

func (e *singleAccountExecutor) takeCalls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	calls := e.calls
	e.calls = nil
	return calls
}

const singleAccountModel = "gemini-single-account-test"

func registerAntigravityAuth(t *testing.T, manager *Manager, id string, models ...string) *Auth {
	t.Helper()
	auth := &Auth{
		ID:       id,
		Provider: "antigravity",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":         "antigravity",
			"access_token": "token-" + id,
			"expired":      time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("Register(%s): %v", id, err)
	}
	if len(models) > 0 {
		infos := make([]*registry.ModelInfo, len(models))
		for i, m := range models {
			infos[i] = &registry.ModelInfo{ID: m}
		}
		registry.GetGlobalRegistry().RegisterClient(id, "antigravity", infos)
	}
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(id)
		clearQuotaHints(id)
	})
	return auth
}

func newSingleAccountManager(t *testing.T, ids ...string) (*Manager, *singleAccountExecutor) {
	t.Helper()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	cfg := &internalconfig.Config{}
	cfg.Antigravity.SingleAccount = true
	manager.SetConfig(cfg)
	exec := &singleAccountExecutor{}
	manager.RegisterExecutor(exec)
	for _, id := range ids {
		registerAntigravityAuth(t, manager, id, singleAccountModel)
	}
	return manager, exec
}

func executeSingleAccount(manager *Manager) error {
	_, err := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: singleAccountModel}, cliproxyexecutor.Options{})
	return err
}

func idleSingleAccount(manager *Manager, d time.Duration) {
	g := &manager.antigravityGuard
	g.mu.Lock()
	g.lastUsed = g.lastUsed.Add(-d)
	g.mu.Unlock()
}

func quotaErr(reset time.Duration) error {
	return singleAccountStatusErr{status: http.StatusTooManyRequests, code: "RESOURCE_EXHAUSTED", retryAfter: &reset}
}

func putAuthInQuotaCooldown(manager *Manager, authID string, d time.Duration) {
	putModelInQuotaCooldown(manager, authID, singleAccountModel, d)
}

// putActiveInCooldown warms one account, fails its next request with failErr,
// asserts the failure was not retried on another account, and returns its ID.
func putActiveInCooldown(t *testing.T, manager *Manager, exec *singleAccountExecutor, failErr error) string {
	t.Helper()
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("initial request: %v", err)
	}
	first := exec.takeCalls()[0]
	exec.setFail(func(authID string) error {
		if authID == first {
			return failErr
		}
		return nil
	})
	if err := executeSingleAccount(manager); err == nil {
		t.Fatal("request on failing account succeeded, want error")
	}
	assertCalls(t, exec, first)
	return first
}

func assertCalls(t *testing.T, exec *singleAccountExecutor, want ...string) {
	t.Helper()
	if calls := exec.takeCalls(); !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

func assertBlockedLocally(t *testing.T, manager *Manager, exec *singleAccountExecutor, why string) {
	t.Helper()
	if err := executeSingleAccount(manager); err == nil {
		t.Fatalf("request succeeded (%s), want local cooldown error", why)
	}
	assertCalls(t, exec)
}

func assertHaltedErr(t *testing.T, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "restart the proxy") {
		t.Fatalf("error = %v, want the halt error", err)
	}
}

func otherID(first, a, b string) string {
	if first == a {
		return b
	}
	return a
}

func TestAntigravitySingleAccount_StaysOnOneAccount(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-stay-a", "sa-stay-b")
	for i := range 4 {
		if err := executeSingleAccount(manager); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	calls := exec.takeCalls()
	if len(calls) != 4 {
		t.Fatalf("calls = %v, want 4", calls)
	}
	for _, id := range calls {
		if id != calls[0] {
			t.Fatalf("calls = %v, want one account (round-robin would alternate)", calls)
		}
	}
}

func TestAntigravitySingleAccount_LongQuotaCooldownSwitchesOnlyAfterIdle(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-long-a", "sa-long-b")
	first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))

	idleSingleAccount(manager, 9*time.Minute)
	assertBlockedLocally(t, manager, exec, "within 10 minutes")

	idleSingleAccount(manager, 2*time.Minute)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request after 10 minutes: %v", err)
	}
	assertCalls(t, exec, otherID(first, "sa-long-a", "sa-long-b"))
}

func TestAntigravitySingleAccount_ShortQuotaCooldownWaits(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-short-a", "sa-short-b")
	putActiveInCooldown(t, manager, exec, quotaErr(25*time.Minute))

	idleSingleAccount(manager, 11*time.Minute)
	assertBlockedLocally(t, manager, exec, "reset under 30 minutes away")
}

func TestAntigravitySingleAccount_RunningRequestBlocksSwitch(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-busy-a", "sa-busy-b")
	first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))

	stream := manager.beginInFlight("antigravity")
	idleSingleAccount(manager, 11*time.Minute)
	assertBlockedLocally(t, manager, exec, "another Antigravity request is running")

	stream.end()
	// Ending the stream renews lastUsed, so an immediate request stays on the active account.
	assertBlockedLocally(t, manager, exec, "immediately after stream ended")

	idleSingleAccount(manager, 11*time.Minute)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request 10 minutes after stream ended: %v", err)
	}
	assertCalls(t, exec, otherID(first, "sa-busy-a", "sa-busy-b"))
}

func TestAntigravitySingleAccount_FirstPickHasEarliestWeeklyReset(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-rank-a", "sa-rank-b", "sa-rank-c")
	now := time.Now()
	SetWeeklyQuotaHint("sa-rank-a", WeeklyQuota{ResetAt: now.Add(5 * 24 * time.Hour), UsedPercent: 10}, now)
	SetWeeklyQuotaHint("sa-rank-b", WeeklyQuota{ResetAt: now.Add(2 * 24 * time.Hour), UsedPercent: 40}, now)
	SetWeeklyQuotaHint("sa-rank-c", WeeklyQuota{ResetAt: now.Add(24 * time.Hour), UsedPercent: 100}, now)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request: %v", err)
	}
	assertCalls(t, exec, "sa-rank-b")
}

func TestAntigravitySingleAccount_TOSViolationStopsAntigravity(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-tos-a", "sa-tos-b")
	exec.setFail(func(string) error {
		return singleAccountStatusErr{status: http.StatusForbidden, code: "tos_violation"}
	})
	if err := executeSingleAccount(manager); err == nil {
		t.Fatal("request succeeded, want the TOS error")
	}
	if calls := exec.takeCalls(); len(calls) != 1 {
		t.Fatalf("calls = %v, want one", calls)
	}
	exec.setFail(nil)
	assertHaltedErr(t, executeSingleAccount(manager))
	assertCalls(t, exec)
}

func TestAntigravitySingleAccount_DisabledKeepsRoundRobin(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-off-a", "sa-off-b")
	manager.SetConfig(&internalconfig.Config{})
	for i := range 2 {
		if err := executeSingleAccount(manager); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if calls := exec.takeCalls(); len(calls) != 2 || calls[0] == calls[1] {
		t.Fatalf("calls = %v, want both accounts", calls)
	}
}

func TestAntigravitySingleAccount_RevokedGrantOnRefreshStopsAntigravity(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-revoked-a", "sa-revoked-b")
	base, ok := manager.GetByID("sa-revoked-b")
	if !ok {
		t.Fatal("auth sa-revoked-b not registered")
	}
	_ = manager.recordRefreshFailure(context.Background(), base.ID, base, "", 0, false, time.Now(), antigravity.TerminalOAuthGrantError("invalid_grant: Token has been expired or revoked."))
	assertHaltedErr(t, executeSingleAccount(manager))
	assertCalls(t, exec)
}

func TestAntigravitySingleAccount_CapacityCooldownDoesNotSwitch(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-capacity-a", "sa-capacity-b")
	hour := time.Hour
	capacityErr := singleAccountStatusErr{
		status:     http.StatusTooManyRequests,
		code:       `{"error":{"details":[{"reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`,
		retryAfter: &hour,
	}
	putActiveInCooldown(t, manager, exec, capacityErr)
	idleSingleAccount(manager, 11*time.Minute)
	assertBlockedLocally(t, manager, exec, "capacity is not account quota")
}

func TestAntigravitySingleAccount_AlternativeTargetQueryDoesNotSwitch(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-query-a", "sa-query-b")
	first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))
	idleSingleAccount(manager, 11*time.Minute)
	manager.HasAlternativeTargetForModel(context.Background(), []string{"antigravity"}, singleAccountModel, cliproxyexecutor.Options{}, first)
	if active := manager.antigravityGuard.active; active != first {
		t.Fatalf("active = %s after a query, want %s", active, first)
	}
}

func TestAntigravitySingleAccount_StalePickIsRejected(t *testing.T) {
	manager, _ := newSingleAccountManager(t, "sa-stale-a", "sa-stale-b")
	manager.antigravityGuard.active = "sa-stale-b"
	if err := manager.confirmAntigravityPick("sa-stale-a", time.Now()); err == nil {
		t.Fatal("pick of a no longer active account accepted, want switch-wait error")
	}
	if err := manager.confirmAntigravityPick("sa-stale-b", time.Now()); err != nil {
		t.Fatalf("pick of the active account: %v", err)
	}
	manager.antigravityGuard.halted = "sa-stale-a"
	assertHaltedErr(t, manager.confirmAntigravityPick("sa-stale-b", time.Now()))
}

func TestAntigravitySingleAccount_DiscoverySkipsExhaustedAccount(t *testing.T) {
	// An exhausted account serves nothing, catalog probes included, so a probe
	// neither contacts it nor keeps it busy past the idle gap.
	manager, exec := newSingleAccountManager(t, "sa-probe-a", "sa-probe-b")
	first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))

	idleSingleAccount(manager, 11*time.Minute)
	manager.runAntigravityDiscovery(context.Background(), "other-model", func(ctx context.Context, _ string) {
		if !IsLazyAntigravityCatalogAuthExcluded(ctx, first) {
			t.Errorf("probe may contact exhausted account %s", first)
		}
	})
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request after the probe: %v", err)
	}
	assertCalls(t, exec, otherID(first, "sa-probe-a", "sa-probe-b"))
}

func TestAntigravitySingleAccount_QuotaPollOnlyForActiveAccount(t *testing.T) {
	manager, _ := newSingleAccountManager(t, "sa-poll-a", "sa-poll-b")
	if !manager.AntigravityQuotaPollAllowed("sa-poll-b", false) {
		t.Fatal("poll refused before any account is active")
	}
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request: %v", err)
	}
	active := manager.antigravityGuard.active
	other := otherID(active, "sa-poll-a", "sa-poll-b")
	if !manager.AntigravityQuotaPollAllowed(active, false) || manager.AntigravityQuotaPollAllowed(other, false) {
		t.Fatalf("poll allowed: active %v, other %v; want true, false", manager.AntigravityQuotaPollAllowed(active, false), manager.AntigravityQuotaPollAllowed(other, false))
	}
	if !manager.AntigravityQuotaPollAllowed(other, true) {
		t.Fatal("baseline poll of another account refused before a halt")
	}
	manager.antigravityGuard.halted = active
	if manager.AntigravityQuotaPollAllowed(active, false) || manager.AntigravityQuotaPollAllowed(other, true) {
		t.Fatal("poll allowed after a halt")
	}
}

func TestAntigravitySingleAccount_EarlyQuotaResetClearsInactiveCooldownsAndHints(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-reset-a", "sa-reset-b", "sa-reset-c")
	now := time.Now()
	SetWeeklyQuotaHint("sa-reset-a", WeeklyQuota{ResetAt: now.Add(2 * 24 * time.Hour), UsedPercent: 20}, now)
	SetWeeklyQuotaHint("sa-reset-b", WeeklyQuota{ResetAt: now.Add(5 * 24 * time.Hour), UsedPercent: 100}, now)
	SetSessionQuotaHint("sa-reset-b", SessionQuota{Limited: true, UsedPercent: 100, ResetAt: now.Add(4 * time.Hour)}, now)
	putAuthInQuotaCooldown(manager, "sa-reset-b", 5*time.Hour)

	claude := &Auth{
		ID:             "sa-reset-claude",
		Provider:       "claude",
		Status:         StatusError,
		Unavailable:    true,
		NextRetryAfter: now.Add(3 * time.Hour),
		Quota:          QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: now.Add(3 * time.Hour)},
	}
	if _, err := manager.Register(context.Background(), claude); err != nil {
		t.Fatalf("Register(claude): %v", err)
	}
	SetWeeklyQuotaHint(claude.ID, WeeklyQuota{ResetAt: now.Add(3 * 24 * time.Hour), UsedPercent: 100}, now)
	t.Cleanup(func() { clearQuotaHints(claude.ID) })

	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("initial request: %v", err)
	}
	assertCalls(t, exec, "sa-reset-a")

	if resetIDs := manager.ResetAntigravityQuotaPool(context.Background()); len(resetIDs) != 3 {
		t.Fatalf("ResetAntigravityQuotaPool() = %v, want 3 Antigravity IDs", resetIDs)
	}
	if _, _, ok := WeeklyQuotaHint("sa-reset-b"); ok {
		t.Fatal("sa-reset-b weekly hint still present after pool-wide reset")
	}
	if _, _, ok := SessionQuotaHint("sa-reset-b"); ok {
		t.Fatal("sa-reset-b session hint still present after pool-wide reset")
	}
	if b, _ := manager.GetByID("sa-reset-b"); len(CooldownSnapshotForAuth(b, time.Now())) != 0 {
		t.Fatalf("sa-reset-b cooldowns = %+v, want none", CooldownSnapshotForAuth(b, time.Now()))
	}
	if c, _ := manager.GetByID(claude.ID); len(CooldownSnapshotForAuth(c, time.Now())) == 0 {
		t.Fatal("claude cooldown was lifted by Antigravity pool reset")
	}
	if _, _, ok := WeeklyQuotaHint(claude.ID); !ok {
		t.Fatal("claude weekly hint was cleared by Antigravity pool reset")
	}

	// Give C a post-reset exhausted hint so B (unknown/fresh) must outrank C once A runs out.
	SetWeeklyQuotaHint("sa-reset-c", WeeklyQuota{ResetAt: now.Add(6 * 24 * time.Hour), UsedPercent: 100}, now.Add(time.Minute))
	exec.setFail(func(authID string) error {
		if authID == "sa-reset-a" {
			return quotaErr(5 * time.Hour)
		}
		return nil
	})
	if err := executeSingleAccount(manager); err == nil {
		t.Fatal("request on exhausted A succeeded, want quota error")
	}
	assertCalls(t, exec, "sa-reset-a")

	idleSingleAccount(manager, 11*time.Minute)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request after switch: %v", err)
	}
	assertCalls(t, exec, "sa-reset-b")
}

func TestAntigravitySingleAccount_EarlyQuotaResetNoOpWhenDisabled(t *testing.T) {
	manager, _ := newSingleAccountManager(t, "sa-reset-off-a", "sa-reset-off-b")
	manager.SetConfig(&internalconfig.Config{})
	now := time.Now()
	SetWeeklyQuotaHint("sa-reset-off-b", WeeklyQuota{ResetAt: now.Add(5 * 24 * time.Hour), UsedPercent: 100}, now)
	putAuthInQuotaCooldown(manager, "sa-reset-off-b", 5*time.Hour)

	if ids := manager.ResetAntigravityQuotaPool(context.Background()); len(ids) != 0 {
		t.Fatalf("ResetAntigravityQuotaPool() = %v when disabled, want empty", ids)
	}
	if _, _, ok := WeeklyQuotaHint("sa-reset-off-b"); !ok {
		t.Fatal("hint cleared when single-account mode is disabled")
	}
	if b, _ := manager.GetByID("sa-reset-off-b"); len(CooldownSnapshotForAuth(b, time.Now())) == 0 {
		t.Fatal("cooldown lifted when single-account mode is disabled")
	}
}

func TestAntigravitySingleAccount_QuotaRecheckDue(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-recheck-a")
	first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))

	assertBlockedLocally(t, manager, exec, "refused request refreshes lastRequest")
	if !manager.AntigravityQuotaRecheckDue(first) {
		t.Fatal("AntigravityQuotaRecheckDue(active) = false, want true when no alternative exists")
	}
	if manager.AntigravityQuotaRecheckDue("sa-recheck-other") {
		t.Fatal("AntigravityQuotaRecheckDue(inactive) = true, want false")
	}

	// Stale lastRequest (>15m ago) stops background rechecks until another request arrives.
	manager.antigravityGuard.mu.Lock()
	manager.antigravityGuard.lastRequest = time.Now().Add(-16 * time.Minute)
	manager.antigravityGuard.mu.Unlock()
	if manager.AntigravityQuotaRecheckDue(first) {
		t.Fatal("AntigravityQuotaRecheckDue() = true after 15m without requests, want false")
	}
	_ = executeSingleAccount(manager)
	if !manager.AntigravityQuotaRecheckDue(first) {
		t.Fatal("AntigravityQuotaRecheckDue() = false after fresh refused request, want true")
	}

	// An available second account suppresses recheck so the normal switch takes over.
	registerAntigravityAuth(t, manager, "sa-recheck-b", singleAccountModel)
	if manager.AntigravityQuotaRecheckDue(first) {
		t.Fatal("AntigravityQuotaRecheckDue() = true when another account can take over, want false")
	}

	// Once B is also in quota cooldown, recheck is due again so an early reset revives the pool.
	putAuthInQuotaCooldown(manager, "sa-recheck-b", 5*time.Hour)
	if !manager.AntigravityQuotaRecheckDue(first) {
		t.Fatal("AntigravityQuotaRecheckDue() = false when all alternatives are blocked, want true")
	}

	manager.SetConfig(&internalconfig.Config{})
	if manager.AntigravityQuotaRecheckDue(first) {
		t.Fatal("AntigravityQuotaRecheckDue() = true when single-account mode is disabled, want false")
	}
}

func TestAntigravitySingleAccount_RefreshForQuotaRecheck(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-ref-a", "sa-ref-b")
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("initial request: %v", err)
	}
	active := exec.takeCalls()[0]
	inactive := otherID(active, "sa-ref-a", "sa-ref-b")

	var refreshedIDs []string
	exec.refresh = func(_ context.Context, a *Auth) (*Auth, error) {
		refreshedIDs = append(refreshedIDs, a.ID)
		cloned := a.Clone()
		cloned.Metadata["access_token"] = "fresh-" + a.ID
		cloned.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
		return cloned, nil
	}

	inactiveAuth, _ := manager.GetByID(inactive)
	if _, err := manager.RefreshAntigravityForQuotaRecheck(context.Background(), inactiveAuth); err == nil {
		t.Fatal("RefreshAntigravityForQuotaRecheck(inactive) succeeded, want error")
	}
	if len(refreshedIDs) != 0 {
		t.Fatalf("refreshed = %v, want none for inactive account", refreshedIDs)
	}

	activeAuth, _ := manager.GetByID(active)
	token, err := manager.RefreshAntigravityForQuotaRecheck(context.Background(), activeAuth)
	if err != nil {
		t.Fatalf("RefreshAntigravityForQuotaRecheck(active): %v", err)
	}
	if token != "fresh-"+active || !slices.Equal(refreshedIDs, []string{active}) {
		t.Fatalf("token = %q, refreshed = %v; want fresh-%s, [%s]", token, refreshedIDs, active, active)
	}

	// Once out of quota the inactive account may be refreshed too, but not after a halt.
	putAuthInQuotaCooldown(manager, inactive, 5*time.Hour)
	inactiveAuth, _ = manager.GetByID(inactive)
	if !manager.AntigravityRecoveryCheckDue(inactive) || manager.AntigravityRecoveryCheckDue(active) {
		t.Fatal("recovery check due: want only the exhausted inactive account")
	}
	if token, err = manager.RefreshAntigravityForQuotaRecheck(context.Background(), inactiveAuth); err != nil || token != "fresh-"+inactive {
		t.Fatalf("refresh of exhausted inactive account = %q, %v; want fresh-%s", token, err, inactive)
	}
	manager.antigravityGuard.halted = active
	if manager.AntigravityRecoveryCheckDue(inactive) {
		t.Fatal("recovery check due after a halt")
	}
}

func TestAntigravitySingleAccount_QuotaPollRenewsLastUsed(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-polluse-a", "sa-polluse-b")
	first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))
	other := otherID(first, "sa-polluse-a", "sa-polluse-b")

	idleSingleAccount(manager, 11*time.Minute)
	if !manager.AntigravityQuotaPollAllowed(first, false) {
		t.Fatal("poll of active account refused")
	}
	assertBlockedLocally(t, manager, exec, "immediately after active account poll")

	idleSingleAccount(manager, 11*time.Minute)
	manager.NoteAntigravityQuotaPollDone(first)
	assertBlockedLocally(t, manager, exec, "immediately after poll finished")

	// A baseline poll of a non-active account must not renew the active account's lastUsed.
	idleSingleAccount(manager, 11*time.Minute)
	if !manager.AntigravityQuotaPollAllowed(other, true) {
		t.Fatal("baseline poll of non-active account refused")
	}
	manager.NoteAntigravityQuotaPollDone(other)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request after baseline poll on non-active account: %v", err)
	}
	assertCalls(t, exec, other)
}

func TestAntigravitySingleAccount_CancelledStreamRenewsLastUsed(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-cancel-a", "sa-cancel-b")
	chunkSent := make(chan struct{})
	exec.stream = func(ctx context.Context, _ *Auth) (*cliproxyexecutor.StreamResult, error) {
		ch := make(chan cliproxyexecutor.StreamChunk, 1)
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"delta":"hi"}`)}
		close(chunkSent)
		go func() {
			<-ctx.Done()
			close(ch)
		}()
		return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
	}

	streamCtx, cancel := context.WithCancel(context.Background())
	res, err := manager.ExecuteStream(streamCtx, []string{"antigravity"}, cliproxyexecutor.Request{Model: singleAccountModel}, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	<-chunkSent
	if _, ok := <-res.Chunks; !ok {
		t.Fatal("stream closed before first chunk")
	}
	first := exec.takeCalls()[0]

	// Another request puts A into a 5h cooldown while the stream runs past 10 minutes.
	exec.setFail(func(authID string) error {
		if authID == first {
			return quotaErr(5 * time.Hour)
		}
		return nil
	})
	if err := executeSingleAccount(manager); err == nil {
		t.Fatal("expected quota error on active account")
	}
	assertCalls(t, exec, first)
	idleSingleAccount(manager, 11*time.Minute)

	// Cancel and wait for the wrapped stream to drain so scope.end() has completed.
	cancel()
	for range res.Chunks {
	}

	assertBlockedLocally(t, manager, exec, "immediately after cancelled stream")

	idleSingleAccount(manager, 11*time.Minute)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request 10 minutes after cancelled stream: %v", err)
	}
	assertCalls(t, exec, otherID(first, "sa-cancel-a", "sa-cancel-b"))
}

func TestAntigravitySingleAccount_SwitchFallsBackToFreshColdAccount(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-cold-a")
	cfg := &internalconfig.Config{}
	cfg.Antigravity.SingleAccount = true
	cfg.Antigravity.RefreshMode = "lazy"
	manager.SetConfig(cfg)

	registerAntigravityAuth(t, manager, "sa-cold-c", "other-model-only") // published catalog without model
	registerAntigravityAuth(t, manager, "sa-cold-b")                     // freshly added, unknown catalog

	first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))
	if first != "sa-cold-a" {
		t.Fatalf("first = %s, want sa-cold-a", first)
	}

	var probed []string
	manager.SetLazyAntigravityCatalogResolver(func(ctx context.Context, model string) {
		for _, id := range []string{"sa-cold-a", "sa-cold-b", "sa-cold-c"} {
			if !IsLazyAntigravityCatalogAuthExcluded(ctx, id) {
				probed = append(probed, id)
				if id == "sa-cold-b" {
					registry.GetGlobalRegistry().RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
				}
			}
		}
	})

	idleSingleAccount(manager, 11*time.Minute)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request after idle switch to cold account: %v", err)
	}
	assertCalls(t, exec, "sa-cold-b")
	if !slices.Equal(probed, []string{"sa-cold-b"}) {
		t.Fatalf("discovery probed = %v, want only [sa-cold-b]", probed)
	}
}

func TestAntigravitySingleAccount_FirstPickPrefersUsableColdOverBlockedWarm(t *testing.T) {
	// At startup (no active account), a warm account in a quota cooldown must not
	// win over a freshly added account that lazy discovery can still probe.
	manager, exec := newSingleAccountManager(t, "sa-start-a")
	cfg := &internalconfig.Config{}
	cfg.Antigravity.SingleAccount = true
	cfg.Antigravity.RefreshMode = "lazy"
	manager.SetConfig(cfg)
	registerAntigravityAuth(t, manager, "sa-start-b") // unknown catalog
	putAuthInQuotaCooldown(manager, "sa-start-a", 5*time.Hour)

	var probed []string
	manager.SetLazyAntigravityCatalogResolver(func(ctx context.Context, model string) {
		for _, id := range []string{"sa-start-a", "sa-start-b"} {
			if !IsLazyAntigravityCatalogAuthExcluded(ctx, id) {
				probed = append(probed, id)
				if id == "sa-start-b" {
					registry.GetGlobalRegistry().RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
				}
			}
		}
	})

	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("first request: %v", err)
	}
	assertCalls(t, exec, "sa-start-b")
	if !slices.Equal(probed, []string{"sa-start-b"}) {
		t.Fatalf("discovery probed = %v, want only [sa-start-b]", probed)
	}
}

func TestAntigravitySingleAccount_ZeroWeightActiveIsReplacedAfterIdle(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-weight-a", "sa-weight-b")
	manager.SetSelector(&WeightedRoundRobinSelector{})
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("first request: %v", err)
	}
	first := exec.takeCalls()[0]

	auth, _ := manager.GetByID(first)
	auth.Attributes = map[string]string{AttributeWeight: "0"}
	if _, err := manager.Update(context.Background(), auth); err != nil {
		t.Fatalf("Update(weight 0): %v", err)
	}
	assertBlockedLocally(t, manager, exec, "zero-weight active account within the idle gap")

	idleSingleAccount(manager, 11*time.Minute)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request after idle: %v", err)
	}
	assertCalls(t, exec, otherID(first, "sa-weight-a", "sa-weight-b"))
}

const singleAccountSideModel = "gemini-single-account-flash-lite"

func executeSingleAccountModel(manager *Manager, model string) error {
	_, err := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	return err
}

func TestAntigravitySingleAccount_SideModelTrafficDoesNotPinExhaustedAccount(t *testing.T) {
	// The main model runs out while a side model (flash-lite titles) still has quota
	// on the same account. Side-model requests must not keep renewing the idle gap.
	manager, exec := newSingleAccountManager(t)
	registerAntigravityAuth(t, manager, "sa-side-a", singleAccountModel, singleAccountSideModel)
	registerAntigravityAuth(t, manager, "sa-side-b", singleAccountModel, singleAccountSideModel)
	first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))
	other := otherID(first, "sa-side-a", "sa-side-b")
	exec.setFail(nil)

	for _, model := range []string{singleAccountSideModel, singleAccountModel} {
		if err := executeSingleAccountModel(manager, model); err == nil {
			t.Fatalf("%s request right after exhaustion succeeded, want the drain wait", model)
		}
		assertCalls(t, exec)
	}

	idleSingleAccount(manager, 9*time.Minute)
	if err := executeSingleAccountModel(manager, singleAccountSideModel); err == nil {
		t.Fatal("side request within 10 minutes succeeded, want the drain wait")
	}
	assertCalls(t, exec)

	idleSingleAccount(manager, 2*time.Minute)
	if err := executeSingleAccountModel(manager, singleAccountSideModel); err != nil {
		t.Fatalf("side request after 10 idle minutes: %v", err)
	}
	if err := executeSingleAccountModel(manager, singleAccountModel); err != nil {
		t.Fatalf("main request after the switch: %v", err)
	}
	assertCalls(t, exec, other, other)
}

func TestAntigravitySingleAccount_ExhaustedAccountServesNoModelWithoutAlternative(t *testing.T) {
	// Zero main-pool quota counts as zero quota: side models fail too, even with
	// nowhere to switch.
	manager, exec := newSingleAccountManager(t)
	registerAntigravityAuth(t, manager, "sa-alone", singleAccountModel, singleAccountSideModel)
	putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))
	exec.setFail(nil)

	for _, model := range []string{singleAccountSideModel, singleAccountModel} {
		if err := executeSingleAccountModel(manager, model); err == nil {
			t.Fatalf("%s request on the exhausted only account succeeded, want its cooldown", model)
		}
		assertCalls(t, exec)
	}
}

func TestAntigravitySingleAccount_AllExhaustedDoesNotHopAccounts(t *testing.T) {
	// Every account is out of the main pool; side-model requests must not switch
	// between them after each idle gap.
	manager, exec := newSingleAccountManager(t)
	registerAntigravityAuth(t, manager, "sa-hop-a", singleAccountModel, singleAccountSideModel)
	registerAntigravityAuth(t, manager, "sa-hop-b", singleAccountModel, singleAccountSideModel)
	first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))
	other := otherID(first, "sa-hop-a", "sa-hop-b")
	putAuthInQuotaCooldown(manager, other, 6*time.Hour)
	exec.setFail(nil)

	for range 3 {
		idleSingleAccount(manager, 11*time.Minute)
		for _, model := range []string{singleAccountSideModel, singleAccountModel} {
			if err := executeSingleAccountModel(manager, model); err == nil {
				t.Fatalf("%s request with every account exhausted succeeded, want a cooldown", model)
			}
			assertCalls(t, exec)
		}
	}
	manager.antigravityGuard.mu.Lock()
	active := manager.antigravityGuard.active
	manager.antigravityGuard.mu.Unlock()
	if active != first {
		t.Fatalf("active = %s, want %s (no hop between exhausted accounts)", active, first)
	}
}

func TestAntigravitySingleAccount_IdleSwitchesBackToEarlierDeadlineAfter5hRecovery(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-idle-early", "sa-idle-late")
	now := time.Now()
	SetWeeklyQuotaHint("sa-idle-early", WeeklyQuota{ResetAt: now.Add(24 * time.Hour), UsedPercent: 30}, now)
	SetWeeklyQuotaHint("sa-idle-late", WeeklyQuota{ResetAt: now.Add(5 * 24 * time.Hour), UsedPercent: 10}, now)

	// Early account starts active, then hits a 5h cooldown and drains to late account.
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("first request: %v", err)
	}
	assertCalls(t, exec, "sa-idle-early")

	putAuthInQuotaCooldown(manager, "sa-idle-early", 2*time.Hour)
	idleSingleAccount(manager, 11*time.Minute)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request after 5h failover: %v", err)
	}
	assertCalls(t, exec, "sa-idle-late")

	// Early account recovers from its 5h cooldown while late account is still active.
	if _, _, err := manager.ResetQuota(context.Background(), "sa-idle-early"); err != nil {
		t.Fatalf("ResetQuota: %v", err)
	}

	// Within the 10-minute idle gap, traffic stays on the active late account.
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request while still active: %v", err)
	}
	assertCalls(t, exec, "sa-idle-late")

	// Once idle for >=10 minutes, traffic switches cleanly back to the earlier-deadline account.
	idleSingleAccount(manager, 11*time.Minute)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request after idle gap: %v", err)
	}
	assertCalls(t, exec, "sa-idle-early")
}

func TestAntigravitySingleAccount_IdleDoesNotFlapWithinTieBand(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-band-a", "sa-band-b")
	now := time.Now()
	SetWeeklyQuotaHint("sa-band-a", WeeklyQuota{ResetAt: now.Add(48 * time.Hour), UsedPercent: 20}, now)
	SetWeeklyQuotaHint("sa-band-b", WeeklyQuota{ResetAt: now.Add(48*time.Hour + 30*time.Minute), UsedPercent: 20}, now)
	SetSessionQuotaHint("sa-band-a", SessionQuota{Limited: true, UsedPercent: 0}, now)
	SetSessionQuotaHint("sa-band-b", SessionQuota{Limited: true, UsedPercent: 0}, now)

	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("first request: %v", err)
	}
	assertCalls(t, exec, "sa-band-a")

	// B moves 30 minutes earlier than A (still within WeeklyResetTieBand): stay on A after idle.
	SetWeeklyQuotaHint("sa-band-b", WeeklyQuota{ResetAt: now.Add(47*time.Hour + 30*time.Minute), UsedPercent: 20}, now.Add(time.Second))
	idleSingleAccount(manager, 11*time.Minute)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("request after idle within tie band: %v", err)
	}
	assertCalls(t, exec, "sa-band-a")
}

func TestAntigravitySingleAccount_ColdEarlierDeadlineBeatsWarmLaterDeadline(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-warm-late")
	cfg := &internalconfig.Config{}
	cfg.Antigravity.SingleAccount = true
	cfg.Antigravity.RefreshMode = "lazy"
	manager.SetConfig(cfg)

	// Cold account (unknown catalog) expires sooner via subscription_ends_at.
	registerAntigravityAuth(t, manager, "sa-cold-early")
	now := time.Now()
	SetWeeklyQuotaHint("sa-warm-late", WeeklyQuota{ResetAt: now.Add(6 * 24 * time.Hour), UsedPercent: 0}, now)
	SetWeeklyQuotaHint("sa-cold-early", WeeklyQuota{ResetAt: now.Add(6 * 24 * time.Hour), UsedPercent: 0}, now)
	if auth, ok := manager.GetByID("sa-cold-early"); ok {
		auth.Metadata = map[string]any{MetadataSubscriptionEndsAt: now.Add(48 * time.Hour).Format(time.RFC3339)}
		if _, err := manager.Update(context.Background(), auth); err != nil {
			t.Fatalf("Update(subscription_ends_at): %v", err)
		}
	}

	var probed []string
	manager.SetLazyAntigravityCatalogResolver(func(ctx context.Context, model string) {
		for _, id := range []string{"sa-warm-late", "sa-cold-early"} {
			if !IsLazyAntigravityCatalogAuthExcluded(ctx, id) {
				probed = append(probed, id)
				if id == "sa-cold-early" {
					registry.GetGlobalRegistry().RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
				}
			}
		}
	})

	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("first request: %v", err)
	}
	assertCalls(t, exec, "sa-cold-early")
	if !slices.Equal(probed, []string{"sa-cold-early"}) {
		t.Fatalf("discovery probed = %v, want only [sa-cold-early]", probed)
	}
}

func TestAntigravitySingleAccount_FactorsFiveHourCapDelayIntoPriority(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-cap-tight", "sa-cap-loose")
	now := time.Now()
	// sa-cap-tight resets 4 hours LATER than sa-cap-loose, but has 100% left under heavy drain
	// (10%/h vs 25%/5h = 5%/h cap => ~7.5h capDelay), pulling its effective deadline earlier.
	SetWeeklyQuotaHint("sa-cap-tight", WeeklyQuota{ResetAt: now.Add(52 * time.Hour), UsedPercent: 0}, now)
	SetWeeklyQuotaHint("sa-cap-loose", WeeklyQuota{ResetAt: now.Add(48 * time.Hour), UsedPercent: 85}, now)
	SetSessionQuotaHint("sa-cap-tight", SessionQuota{Limited: true, UsedPercent: 0, ResetAt: now.Add(5 * time.Hour)}, now)
	SetSessionQuotaHint("sa-cap-loose", SessionQuota{Limited: true, UsedPercent: 0, ResetAt: now.Add(5 * time.Hour)}, now)
	SetRoutingStats("sa-cap-tight", RoutingStats{SessionSharePercent: 25, DrainPercentPerHour: 10}, now)
	SetRoutingStats("sa-cap-loose", RoutingStats{SessionSharePercent: 25, DrainPercentPerHour: 10}, now)

	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("first request: %v", err)
	}
	assertCalls(t, exec, "sa-cap-tight")
}

func TestAntigravitySingleAccount_SwitchWaitErrorExplainsPolicy(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-msg-a", "sa-msg-b")
	putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))

	err := executeSingleAccount(manager)
	if err == nil {
		t.Fatal("request succeeded while waiting to switch accounts, want switch wait error")
	}
	assertCalls(t, exec)

	msg := err.Error()
	for _, want := range []string{"single account policy", "10 minutes", "continue as normal"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error = %q, want substring %q", msg, want)
		}
	}
	if strings.Contains(msg, "another Antigravity account was used") {
		t.Fatalf("error = %q, should not contain confusing wording", msg)
	}
}

// failSingleAccountModel sends one request for model that fails upstream with a long quota 429.
func failSingleAccountModel(t *testing.T, manager *Manager, exec *singleAccountExecutor, model string) string {
	t.Helper()
	exec.setFail(func(string) error { return quotaErr(4 * time.Hour) })
	if err := executeSingleAccountModel(manager, model); err == nil {
		t.Fatalf("%s request succeeded, want the quota error", model)
	}
	exec.setFail(nil)
	calls := exec.takeCalls()
	if len(calls) != 1 {
		t.Fatalf("calls = %v, want one", calls)
	}
	return calls[0]
}

func putModelInQuotaCooldown(manager *Manager, authID, model string, d time.Duration) {
	manager.MarkResult(context.Background(), Result{
		AuthID:     authID,
		Provider:   "antigravity",
		Model:      model,
		Error:      &Error{Code: "RESOURCE_EXHAUSTED", HTTPStatus: http.StatusTooManyRequests},
		RetryAfter: &d,
	})
}

func TestAntigravitySingleAccount_SideModelQuotaBlocksOnlyThatModel(t *testing.T) {
	const catalogImageModel = "gemini-volcano-single-account"
	for _, sideModel := range []string{
		"gemini-nano-banana-3",
		"gemini-3.1-flash-image",
		catalogImageModel,
		"gemini-3.5-flash-lite",
		"claude-opus-5-5-high",
		"gpt-oss-120b-medium",
	} {
		for _, accounts := range [][]string{{"sa-own-a"}, {"sa-own-a", "sa-own-b"}} {
			t.Run(fmt.Sprintf("%s/%d", sideModel, len(accounts)), func(t *testing.T) {
				manager, exec := newSingleAccountManager(t)
				for _, id := range accounts {
					auth := registerAntigravityAuth(t, manager, id, singleAccountModel, sideModel)
					if sideModel == catalogImageModel {
						auth.Metadata["antigravity_capability_hints"] = map[string]any{
							"tieredModelIds": map[string]any{"imageGeneration": []any{catalogImageModel}},
						}
						if _, err := manager.Update(context.Background(), auth); err != nil {
							t.Fatalf("Update(%s): %v", id, err)
						}
					}
				}
				active := failSingleAccountModel(t, manager, exec, sideModel)

				// Neither a busy nor an idle account is left for another one: that would
				// move the main model off an account that still has quota for it.
				for _, idle := range []time.Duration{0, 11 * time.Minute} {
					idleSingleAccount(manager, idle)
					err := executeSingleAccountModel(manager, sideModel)
					if err == nil || !strings.Contains(err.Error(), "model_cooldown") {
						t.Fatalf("side request after %v idle: error = %v, want its own cooldown", idle, err)
					}
					assertCalls(t, exec)
					if err := executeSingleAccount(manager); err != nil {
						t.Fatalf("main request after %v idle with only the side quota out: %v", idle, err)
					}
					assertCalls(t, exec, active)
				}
			})
		}
	}
}

func TestAntigravitySingleAccount_SideModelQuotaDoesNotDisqualifyReplacement(t *testing.T) {
	const sideModel = "gemini-nano-banana-3"
	manager, exec := newSingleAccountManager(t)
	registerAntigravityAuth(t, manager, "sa-siderep-a", singleAccountModel, sideModel)
	registerAntigravityAuth(t, manager, "sa-siderep-b", singleAccountModel, sideModel)
	first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))
	exec.setFail(nil)
	other := otherID(first, "sa-siderep-a", "sa-siderep-b")
	putModelInQuotaCooldown(manager, other, sideModel, 4*time.Hour)

	idleSingleAccount(manager, 11*time.Minute)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatalf("main request after the idle gap: %v", err)
	}
	assertCalls(t, exec, other)
}

func TestAntigravitySingleAccount_SharedPoolExhaustionBlocksSideModels(t *testing.T) {
	sideModels := []string{"gemini-nano-banana-3", "gemini-3.5-flash-lite", "claude-opus-5-5-high"}
	manager, exec := newSingleAccountManager(t)
	registerAntigravityAuth(t, manager, "sa-sidepool", append([]string{singleAccountModel}, sideModels...)...)
	putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))
	exec.setFail(nil)
	for _, model := range sideModels {
		if err := executeSingleAccountModel(manager, model); err == nil {
			t.Fatalf("%s request on an account out of the shared pool succeeded, want a cooldown", model)
		}
		assertCalls(t, exec)
	}
}

// cooldownReset returns the reset and message a client sees for a request on model.
func cooldownReset(t *testing.T, manager *Manager, model string) (time.Duration, string) {
	t.Helper()
	err := executeSingleAccountModel(manager, model)
	var cooldown *modelCooldownError
	if !errors.As(err, &cooldown) {
		t.Fatalf("%s request error = %v, want a model cooldown", model, err)
	}
	return cooldown.resetIn, err.Error()
}

func assertResetNear(t *testing.T, model string, got, want time.Duration) {
	t.Helper()
	if got > want || got < want-time.Minute {
		t.Fatalf("%s reset = %s, want about %s", model, got, want)
	}
}

func TestAntigravitySingleAccount_AllExhaustedReportsEarliestReset(t *testing.T) {
	for _, tc := range []struct {
		name                string
		active, other, want time.Duration
	}{
		{"other account first", 5 * time.Hour, time.Hour, time.Hour},
		{"active account first", time.Hour, 5 * time.Hour, time.Hour},
		{"other account within the reset wait", 5 * time.Hour, 20 * time.Minute, 20 * time.Minute},
		{"other account within the idle gap", 5 * time.Hour, 2 * time.Minute, antigravitySingleAccountIdle},
		// By then the active account's reset is close enough to wait out, so it is kept.
		{"other account shortly before the active one", time.Hour, 45 * time.Minute, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, exec := newSingleAccountManager(t, "sa-soon-a", "sa-soon-b")
			first := putActiveInCooldown(t, manager, exec, quotaErr(tc.active))
			putAuthInQuotaCooldown(manager, otherID(first, "sa-soon-a", "sa-soon-b"), tc.other)
			manager.antigravityGuard.mu.Lock()
			manager.antigravityGuard.lastRequest = time.Time{}
			manager.antigravityGuard.mu.Unlock()

			got, _ := cooldownReset(t, manager, singleAccountModel)
			assertResetNear(t, singleAccountModel, got, tc.want)
			assertCalls(t, exec)

			manager.antigravityGuard.mu.Lock()
			active, lastRequest := manager.antigravityGuard.active, manager.antigravityGuard.lastRequest
			manager.antigravityGuard.mu.Unlock()
			if active != first || lastRequest.IsZero() {
				t.Fatalf("active = %s, lastRequest = %s; want %s with the refused request recorded", active, lastRequest, first)
			}
		})
	}
}

func TestAntigravitySingleAccount_EarliestResetIgnoresUnusableAccounts(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-unusable-a", "sa-unusable-b")
	first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))
	other := otherID(first, "sa-unusable-a", "sa-unusable-b")
	putAuthInQuotaCooldown(manager, other, time.Hour)

	auth, _ := manager.GetByID(other)
	auth.Disabled = true
	if _, err := manager.Update(context.Background(), auth); err != nil {
		t.Fatalf("Update: %v", err)
	}
	// This account cannot serve the model, so its reset does not matter.
	registerAntigravityAuth(t, manager, "sa-unusable-c", singleAccountSideModel)
	putAuthInQuotaCooldown(manager, "sa-unusable-c", 2*time.Hour)

	got, _ := cooldownReset(t, manager, singleAccountModel)
	assertResetNear(t, singleAccountModel, got, 5*time.Hour)
}

func TestAntigravitySingleAccount_EarliestResetDropsActiveAccountsResetText(t *testing.T) {
	const upstream = `{"error":{"code":429,"message":"Individual quota reached. Resets in 4h59m59s.","status":"RESOURCE_EXHAUSTED"}}`
	for _, tc := range []struct {
		name     string
		other    time.Duration
		wantText bool
	}{
		{"active account first", 6 * time.Hour, true},
		{"other account first", time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, exec := newSingleAccountManager(t, "sa-text-a", "sa-text-b")
			reset := 5 * time.Hour
			first := putActiveInCooldown(t, manager, exec, singleAccountStatusErr{status: http.StatusTooManyRequests, code: upstream, retryAfter: &reset})
			putAuthInQuotaCooldown(manager, otherID(first, "sa-text-a", "sa-text-b"), tc.other)

			_, message := cooldownReset(t, manager, singleAccountModel)
			if !strings.Contains(message, "Individual quota reached.") {
				t.Fatalf("message = %s, want the upstream quota text", message)
			}
			if got := strings.Contains(message, "4h59m59s"); got != tc.wantText {
				t.Fatalf("message = %s, contains the active account's reset = %t, want %t", message, got, tc.wantText)
			}
		})
	}
}

func TestAntigravitySingleAccount_SideModelReportsActiveAccountsReset(t *testing.T) {
	// A side model's own quota never switches accounts, so another account's earlier
	// reset does not bring the model back.
	manager, exec := newSingleAccountManager(t)
	registerAntigravityAuth(t, manager, "sa-sidereset-a", singleAccountModel, singleAccountSideModel)
	registerAntigravityAuth(t, manager, "sa-sidereset-b", singleAccountModel, singleAccountSideModel)
	active := failSingleAccountModel(t, manager, exec, singleAccountSideModel)
	putModelInQuotaCooldown(manager, otherID(active, "sa-sidereset-a", "sa-sidereset-b"), singleAccountSideModel, time.Hour)

	got, _ := cooldownReset(t, manager, singleAccountSideModel)
	assertResetNear(t, singleAccountSideModel, got, 4*time.Hour)
}

func TestAntigravitySingleAccount_EarliestResetWaitsForSharedPool(t *testing.T) {
	// The side model's own quota resets first on both accounts, but an account serves
	// nothing until its shared pool is within the reset wait.
	for _, tc := range []struct {
		name        string
		other, want time.Duration
	}{
		{"other account first", 3 * time.Hour, 3*time.Hour - antigravitySingleAccountWaitForReset},
		{"active account first", 6 * time.Hour, 5*time.Hour - antigravitySingleAccountWaitForReset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, exec := newSingleAccountManager(t)
			registerAntigravityAuth(t, manager, "sa-poolreset-a", singleAccountModel, singleAccountSideModel)
			registerAntigravityAuth(t, manager, "sa-poolreset-b", singleAccountModel, singleAccountSideModel)
			first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))
			other := otherID(first, "sa-poolreset-a", "sa-poolreset-b")
			putModelInQuotaCooldown(manager, first, singleAccountSideModel, time.Hour)
			putModelInQuotaCooldown(manager, other, singleAccountSideModel, time.Hour)
			putAuthInQuotaCooldown(manager, other, tc.other)

			got, _ := cooldownReset(t, manager, singleAccountSideModel)
			assertResetNear(t, singleAccountSideModel, got, tc.want)
		})
	}
}

func TestAntigravitySingleAccount_PinnedRequestReportsOwnReset(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sa-pinned-a", "sa-pinned-b")
	first := putActiveInCooldown(t, manager, exec, quotaErr(5*time.Hour))
	putAuthInQuotaCooldown(manager, otherID(first, "sa-pinned-a", "sa-pinned-b"), time.Hour)

	_, err := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: singleAccountModel},
		cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: first}})
	var cooldown *modelCooldownError
	if !errors.As(err, &cooldown) {
		t.Fatalf("pinned request error = %v, want a model cooldown", err)
	}
	assertResetNear(t, singleAccountModel, cooldown.resetIn, 5*time.Hour)
}

// otherProviderExecutor serves the same calls as another provider on the same route.
type otherProviderExecutor struct{ *singleAccountExecutor }

func (otherProviderExecutor) Identifier() string { return "gemini" }

func TestAntigravitySingleAccount_OtherProviderKeepsItsReset(t *testing.T) {
	// Antigravity cannot serve the model sooner, so only the other provider's reset counts.
	for _, tc := range []struct {
		name     string
		model    string
		cooldown time.Duration
		halted   string
	}{
		{"active account lacks the model", singleAccountSideModel, 0, ""},
		{"active account exhausted", singleAccountModel, 5 * time.Hour, ""},
		{"halted", singleAccountModel, 0, "sa-other-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, exec := newSingleAccountManager(t, "sa-other-a")
			registerAntigravityAuth(t, manager, "sa-other-b") // no catalog, and not in lazy mode: never served
			manager.RegisterExecutor(otherProviderExecutor{exec})
			if _, err := manager.Register(context.Background(), &Auth{ID: "sa-other-g", Provider: "gemini", Status: StatusActive}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			registry.GetGlobalRegistry().RegisterClient("sa-other-g", "gemini", []*registry.ModelInfo{{ID: tc.model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("sa-other-g") })
			if tc.cooldown > 0 {
				putAuthInQuotaCooldown(manager, "sa-other-a", tc.cooldown)
			}
			reset := 2 * time.Hour
			manager.MarkResult(context.Background(), Result{AuthID: "sa-other-g", Provider: "gemini", Model: tc.model, Error: &Error{Code: "RESOURCE_EXHAUSTED", HTTPStatus: http.StatusTooManyRequests}, RetryAfter: &reset})
			manager.antigravityGuard.mu.Lock()
			manager.antigravityGuard.active, manager.antigravityGuard.halted = "sa-other-a", tc.halted
			manager.antigravityGuard.lastUsed = time.Now().Add(-2 * time.Minute)
			manager.antigravityGuard.mu.Unlock()

			_, err := manager.Execute(context.Background(), []string{"antigravity", "gemini"}, cliproxyexecutor.Request{Model: tc.model}, cliproxyexecutor.Options{})
			var cooldown *modelCooldownError
			if !errors.As(err, &cooldown) {
				t.Fatalf("request error = %v, want a model cooldown", err)
			}
			assertResetNear(t, tc.model, cooldown.resetIn, reset)
		})
	}
}
