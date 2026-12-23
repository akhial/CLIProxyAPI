package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// newLapsedAccountManager returns a manager whose earliest-deadline account ("lapsed")
// offers only the side model, while "full" offers both.
func newLapsedAccountManager(t *testing.T, lapsed, full string) (*Manager, *singleAccountExecutor) {
	t.Helper()
	manager, exec := newSingleAccountManager(t)
	registerAntigravityAuth(t, manager, lapsed, singleAccountSideModel)
	registerAntigravityAuth(t, manager, full, singleAccountModel, singleAccountSideModel)
	now := time.Now()
	SetWeeklyQuotaHint(lapsed, WeeklyQuota{ResetAt: now.Add(24 * time.Hour), UsedPercent: 10}, now)
	SetWeeklyQuotaHint(full, WeeklyQuota{ResetAt: now.Add(5 * 24 * time.Hour), UsedPercent: 10}, now)
	return manager, exec
}

func requireSingleAccountCall(t *testing.T, manager *Manager, exec *singleAccountExecutor, model, want string) {
	t.Helper()
	if err := executeSingleAccountModel(manager, model); err != nil {
		t.Fatalf("%s request: %v", model, err)
	}
	assertCalls(t, exec, want)
}

func requireSwitchWait(t *testing.T, manager *Manager, exec *singleAccountExecutor, model string) {
	t.Helper()
	err := executeSingleAccountModel(manager, model)
	var authErr *Error
	if !errors.As(err, &authErr) || authErr.Code != "antigravity_account_switch_wait" {
		t.Fatalf("%s request error = %v, want antigravity_account_switch_wait", model, err)
	}
	assertCalls(t, exec)
}

func TestAntigravitySingleAccount_MissingModelSwitchesAfterIdle(t *testing.T) {
	manager, exec := newLapsedAccountManager(t, "sa-miss-lapsed", "sa-miss-full")
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-miss-lapsed")

	requireSwitchWait(t, manager, exec, singleAccountModel)
	// Side requests drain too, so they cannot keep renewing the idle gap.
	idleSingleAccount(manager, 9*time.Minute)
	requireSwitchWait(t, manager, exec, singleAccountSideModel)

	idleSingleAccount(manager, 2*time.Minute)
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-miss-full")
	requireSingleAccountCall(t, manager, exec, singleAccountModel, "sa-miss-full")
}

func TestAntigravitySingleAccount_MissingModelWaitsForRunningRequest(t *testing.T) {
	manager, exec := newLapsedAccountManager(t, "sa-missbusy-lapsed", "sa-missbusy-full")
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-missbusy-lapsed")

	stream := manager.beginInFlight("antigravity")
	idleSingleAccount(manager, 11*time.Minute)
	requireSwitchWait(t, manager, exec, singleAccountModel)
	stream.end()
	requireSwitchWait(t, manager, exec, singleAccountModel)

	idleSingleAccount(manager, 11*time.Minute)
	requireSingleAccountCall(t, manager, exec, singleAccountModel, "sa-missbusy-full")
}

func TestAntigravitySingleAccount_IdleRerankKeepsDemandedModels(t *testing.T) {
	// The lapsed account has the earlier deadline, but going back to it for a side
	// request would leave the main model without an account again.
	manager, exec := newLapsedAccountManager(t, "sa-rerank-lapsed", "sa-rerank-full")
	requireSingleAccountCall(t, manager, exec, singleAccountModel, "sa-rerank-full")

	idleSingleAccount(manager, time.Hour)
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-rerank-full")

	// Once nobody has asked for the main model for a day, the deadline order applies.
	manager.antigravityGuard.mu.Lock()
	manager.antigravityGuard.demand[singleAccountModel] = time.Now().Add(-antigravitySingleAccountKeepDemand - time.Minute)
	manager.antigravityGuard.mu.Unlock()
	idleSingleAccount(manager, time.Hour)
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-rerank-lapsed")
}

func TestAntigravitySingleAccount_ExhaustedSwitchPrefersDemandedModels(t *testing.T) {
	manager, exec := newLapsedAccountManager(t, "sa-exh-lapsed", "sa-exh-full")
	requireSingleAccountCall(t, manager, exec, singleAccountModel, "sa-exh-full")
	registerAntigravityAuth(t, manager, "sa-exh-spare", singleAccountModel, singleAccountSideModel)
	putAuthInQuotaCooldown(manager, "sa-exh-full", 5*time.Hour)

	idleSingleAccount(manager, 11*time.Minute)
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-exh-spare")

	// With no such account left, one that lacks the main model still serves the side model.
	putAuthInQuotaCooldown(manager, "sa-exh-spare", 5*time.Hour)
	idleSingleAccount(manager, 11*time.Minute)
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-exh-lapsed")
}

func TestAntigravitySingleAccount_ModelNobodyOffersDoesNotDrain(t *testing.T) {
	manager, exec := newLapsedAccountManager(t, "sa-typo-lapsed", "sa-typo-full")
	registerAntigravityAuth(t, manager, "sa-typo-cold") // unknown catalog
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-typo-lapsed")

	if err := executeSingleAccountModel(manager, "gemini-no-such-model"); err == nil {
		t.Fatal("request for a model nobody offers succeeded")
	}
	assertCalls(t, exec)
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-typo-lapsed")
}

func TestAntigravitySingleAccount_UnusableAlternativeDoesNotDrain(t *testing.T) {
	manager, exec := newLapsedAccountManager(t, "sa-noalt-lapsed", "sa-noalt-full")
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-noalt-lapsed")
	putAuthInQuotaCooldown(manager, "sa-noalt-full", 5*time.Hour)

	if err := executeSingleAccountModel(manager, singleAccountModel); err == nil {
		t.Fatal("main request succeeded with its only account in cooldown")
	}
	assertCalls(t, exec)
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-noalt-lapsed")
}

func TestAntigravitySingleAccount_DisjointCatalogsDoNotTakeTurns(t *testing.T) {
	manager, exec := newSingleAccountManager(t)
	registerAntigravityAuth(t, manager, "sa-disjoint-a", singleAccountSideModel)
	registerAntigravityAuth(t, manager, "sa-disjoint-b", singleAccountModel)
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-disjoint-a")

	for range 3 {
		if err := executeSingleAccountModel(manager, singleAccountModel); err == nil {
			t.Fatal("main request succeeded, want it refused while the side model is in demand")
		}
		assertCalls(t, exec)
		requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-disjoint-a")
		idleSingleAccount(manager, 11*time.Minute)
	}
}

func TestAntigravitySingleAccount_DiscoveryDroppingModelSwitchesAfterIdle(t *testing.T) {
	// After a restart both accounts carry a fallback catalog; live discovery then
	// shows that the active one no longer offers the main model.
	manager, exec := newLapsedAccountManager(t, "sa-disc-lapsed", "sa-disc-full")
	registry.GetGlobalRegistry().RegisterClient("sa-disc-lapsed", "antigravity", []*registry.ModelInfo{{ID: singleAccountModel}, {ID: singleAccountSideModel}})
	cfg := &internalconfig.Config{}
	cfg.Antigravity.SingleAccount = true
	cfg.Antigravity.RefreshMode = "lazy"
	manager.SetConfig(cfg)
	manager.SetLazyAntigravityCatalogResolver(func(ctx context.Context, _ string) {
		if !IsLazyAntigravityCatalogAuthExcluded(ctx, "sa-disc-lapsed") {
			registry.GetGlobalRegistry().RegisterClient("sa-disc-lapsed", "antigravity", []*registry.ModelInfo{{ID: singleAccountSideModel}})
		}
	})

	requireSwitchWait(t, manager, exec, singleAccountModel)
	// Retries during the wait must not renew the idle gap.
	idleSingleAccount(manager, 9*time.Minute)
	requireSwitchWait(t, manager, exec, singleAccountModel)
	idleSingleAccount(manager, 2*time.Minute)
	requireSingleAccountCall(t, manager, exec, singleAccountModel, "sa-disc-full")
}

func TestAntigravitySingleAccount_MissingModelQueryDoesNotRecordDemand(t *testing.T) {
	manager, exec := newLapsedAccountManager(t, "sa-peek-lapsed", "sa-peek-full")
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-peek-lapsed")
	manager.antigravityQueryExclusions(context.Background(), []string{"antigravity"}, singleAccountModel)
	requireSingleAccountCall(t, manager, exec, singleAccountSideModel, "sa-peek-lapsed")
}
