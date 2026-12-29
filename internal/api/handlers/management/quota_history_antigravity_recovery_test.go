package management

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// An exhausted inactive account whose early reset nobody saw is read every 6 hours and
// becomes available once it has quota, long before its scheduled weekly reset.
func TestQuotaHistoryCollector_AntigravityRecoveryCheck(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	weeklyReset := now.Add(5 * 24 * time.Hour)
	active, idle := testQuotaHistoryAntigravityAuth(), testQuotaHistoryAntigravityAuth()
	active.ID, active.FileName = "ag-recovery-active.json", "ag-recovery-active.json"
	idle.ID, idle.FileName = "ag-recovery-idle.json", "ag-recovery-idle.json"
	idle.Metadata["expired"] = now.Add(-time.Hour).Format(time.RFC3339)
	setTestQuotaCooldown(idle, weeklyReset)

	manager, exec, collector, clock, doer := newTestAntigravitySingleAccountSetup(t, now, weeklyReset, active, idle)
	model := "gemini-recovery-test"
	registry.GetGlobalRegistry().RegisterClient(active.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(active.ID) })
	if _, err := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	collector.listAuths = func() []*coreauth.Auth {
		current, _ := manager.GetByID(idle.ID)
		return []*coreauth.Auth{current}
	}
	// No windows: a pool-wide reset clears them, so no drop in usage will be visible.
	collector.stateLoaded = true
	collector.state(idle.ID).lastSample = now

	url := quotaHistoryAntigravityQuotaURLs[0]
	step := func(name string, advance time.Duration, status int, remaining float64, wantRequests int, wantBlocked bool) {
		t.Helper()
		clock.Advance(advance)
		doer.set(url, fakeQuotaHistoryResponse{status: status, body: fmt.Sprintf(
			`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":%g,"resetTime":%q}]}]}`,
			remaining, weeklyReset.Format(time.RFC3339))})
		collector.tick(context.Background())
		if got := len(doer.requestsTo(url)); got != wantRequests {
			t.Fatalf("%s: requests = %d, want %d", name, got, wantRequests)
		}
		current, _ := manager.GetByID(idle.ID)
		if blocked := len(coreauth.CooldownSnapshotForAuth(current, time.Now())) != 0; blocked != wantBlocked {
			t.Fatalf("%s: blocked = %v, want %v", name, blocked, wantBlocked)
		}
	}
	step("too soon", 5*time.Hour, http.StatusOK, 1, 0, true)
	step("still exhausted", time.Hour, http.StatusOK, 0, 1, true)
	step("waits for the interval", 5*time.Hour, http.StatusOK, 1, 1, true)
	step("failed read", time.Hour, http.StatusServiceUnavailable, 0, 2, true)
	step("has quota", 3*time.Hour, http.StatusOK, 1, 3, false)
	step("no longer checked", 7*time.Hour, http.StatusOK, 1, 3, false)
	if len(exec.refreshedIDs) == 0 {
		t.Fatal("expired token of the idle account was not refreshed")
	}
}
