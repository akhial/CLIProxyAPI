package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const subscriptionTestModel = "claude-subscription-test"

func endingAt(auth *Auth, endsAt time.Time) *Auth {
	if auth.Metadata == nil {
		auth.Metadata = map[string]any{}
	}
	auth.Metadata[MetadataSubscriptionEndsAt] = endsAt.Format(time.RFC3339Nano)
	return auth
}

func TestSubscriptionStateAt(t *testing.T) {
	endsAt := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	failed := func(status int, at time.Time) map[string]*ModelState {
		return map[string]*ModelState{"m": {LastError: &Error{HTTPStatus: status}, UpdatedAt: at}}
	}
	for _, tc := range []struct {
		name   string
		now    time.Time
		states map[string]*ModelState
		want   SubscriptionState
	}{
		{"paid", endsAt.Add(-time.Second), nil, SubscriptionEnding},
		{"refused while paid", endsAt.Add(-time.Second), failed(403, endsAt.Add(-time.Minute)), SubscriptionEnding},
		{"still served", endsAt.Add(17 * time.Hour), nil, SubscriptionGrace},
		{"refusal predates the end", endsAt.Add(time.Hour), failed(403, endsAt.Add(-time.Minute)), SubscriptionGrace},
		{"rate limited", endsAt.Add(time.Hour), failed(429, endsAt.Add(time.Minute)), SubscriptionGrace},
		{"refused", endsAt.Add(time.Hour), failed(403, endsAt.Add(time.Minute)), SubscriptionEnded},
		{"payment required", endsAt.Add(time.Hour), failed(402, endsAt.Add(time.Minute)), SubscriptionEnded},
		{"grace over", endsAt.Add(24 * time.Hour), nil, SubscriptionEnded},
	} {
		auth := endingAt(&Auth{ID: "a", ModelStates: tc.states}, endsAt)
		if got := SubscriptionStateAt(auth, tc.now); got != tc.want {
			t.Errorf("%s: state = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := SubscriptionStateAt(&Auth{ID: "renews"}, endsAt); got != "" {
		t.Errorf("renewing subscription state = %q, want none", got)
	}
}

type subscriptionTestExecutor struct {
	singleAccountExecutor
}

func (*subscriptionTestExecutor) Identifier() string { return "claude" }

func newSubscriptionTestManager(t *testing.T, auths ...*Auth) (*Manager, *subscriptionTestExecutor) {
	t.Helper()
	manager := NewManager(nil, NewWeeklyResetWeightedRoundRobinSelector(), nil)
	exec := &subscriptionTestExecutor{}
	manager.RegisterExecutor(exec)
	for _, auth := range auths {
		registerSchedulerModels(t, "claude", subscriptionTestModel, auth.ID)
		t.Cleanup(func() { clearQuotaHints(auth.ID) })
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatalf("Register(%s): %v", auth.ID, err)
		}
	}
	return manager, exec
}

func executeSubscriptionTest(manager *Manager) error {
	_, err := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: subscriptionTestModel}, cliproxyexecutor.Options{})
	return err
}

// An account past its end date had the earliest deadline of all, so every request tried
// it first again whenever its cooldown was over.
func TestSubscriptionEnded_TakesNoRequestsUntilRenewed(t *testing.T) {
	now := time.Now()
	ended := endingAt(&Auth{ID: "sub-ended", Provider: "claude"}, now.Add(-6*24*time.Hour))
	manager, exec := newSubscriptionTestManager(t, ended, &Auth{ID: "sub-paid", Provider: "claude"})
	SetWeeklyQuotaHint("sub-ended", WeeklyQuota{ResetAt: now.Add(-time.Hour), UsedPercent: 100}, now)
	SetWeeklyQuotaHint("sub-paid", WeeklyQuota{ResetAt: now.Add(4 * 24 * time.Hour), UsedPercent: 70}, now)

	for range 3 {
		if err := executeSubscriptionTest(manager); err != nil {
			t.Fatal(err)
		}
	}
	if got := exec.takeCalls(); !slices.Equal(got, []string{"sub-paid", "sub-paid", "sub-paid"}) {
		t.Fatalf("calls = %v, want only sub-paid", got)
	}

	renewed, _ := manager.GetByID("sub-ended")
	if _, err := manager.Update(context.Background(), endingAt(renewed, now.Add(24*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := executeSubscriptionTest(manager); err != nil {
		t.Fatal(err)
	}
	if got := exec.takeCalls(); !slices.Equal(got, []string{"sub-ended"}) {
		t.Fatalf("calls after renewal = %v, want sub-ended (earliest deadline)", got)
	}
}

func TestSubscriptionGrace_EndsOnFirstRefusal(t *testing.T) {
	now := time.Now()
	grace := endingAt(&Auth{ID: "sub-grace", Provider: "claude"}, now.Add(-time.Hour))
	manager, exec := newSubscriptionTestManager(t, grace, &Auth{ID: "sub-other", Provider: "claude"})
	SetWeeklyQuotaHint("sub-other", WeeklyQuota{ResetAt: now.Add(24 * time.Hour)}, now)

	if err := executeSubscriptionTest(manager); err != nil {
		t.Fatal(err)
	}
	if got := exec.takeCalls(); !slices.Equal(got, []string{"sub-grace"}) {
		t.Fatalf("calls in the grace period = %v, want sub-grace first", got)
	}
	exec.setFail(func(id string) error {
		if id == "sub-grace" {
			return singleAccountStatusErr{status: http.StatusForbidden, code: "permission_error"}
		}
		return nil
	})
	if err := executeSubscriptionTest(manager); err != nil {
		t.Fatalf("refused request was not retried on the other account: %v", err)
	}
	refused, _ := manager.GetByID("sub-grace")
	if got := SubscriptionStateAt(refused, time.Now()); got != SubscriptionEnded {
		t.Fatalf("state after the refusal = %q, want ended", got)
	}
	if blocked, reason, next := ModelAvailability(refused, subscriptionTestModel, time.Now()); !blocked || reason != "subscription_ended" || !next.IsZero() {
		t.Fatalf("availability = %t %q %v, want blocked by subscription_ended without a retry time", blocked, reason, next)
	}
}

// With an ended account around, clients must still learn when the others are back.
func TestSubscriptionEnded_KeepsCooldownError(t *testing.T) {
	now := time.Now()
	ended := endingAt(&Auth{ID: "sub-cd-ended", Provider: "claude"}, now.Add(-48*time.Hour))
	cooling := &Auth{ID: "sub-cd-cooling", Provider: "claude", ModelStates: map[string]*ModelState{
		subscriptionTestModel: {
			Status: StatusError, Unavailable: true, NextRetryAfter: now.Add(time.Hour),
			Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(time.Hour)},
		},
	}}
	registerSchedulerModels(t, "claude", subscriptionTestModel, ended.ID, cooling.ID)
	manager := NewManager(nil, nil, nil)
	_, errManager := manager.availableAuthsForRouteModel([]*Auth{ended, cooling}, "claude", subscriptionTestModel, now)
	_, errSelector := getAvailableAuths([]*Auth{ended, cooling}, "claude", subscriptionTestModel, now)
	_, errScheduler := newSchedulerForTest(&RoundRobinSelector{}, ended, cooling).pickSingle(context.Background(), "claude", subscriptionTestModel, cliproxyexecutor.Options{}, nil)
	for name, err := range map[string]error{"manager": errManager, "selector": errSelector, "scheduler": errScheduler} {
		if cooldown := (*modelCooldownError)(nil); !errors.As(err, &cooldown) {
			t.Errorf("%s error = %v, want a model cooldown", name, err)
		}
	}
}

func TestSchedulerDropsReadyAccountWhenSubscriptionEnds(t *testing.T) {
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	endsAt := now.Add(24 * time.Hour)
	shard := &modelScheduler{entries: make(map[string]*scheduledAuth)}
	shard.upsertEntryLocked(buildScheduledAuthMetaWithModelSet(endingAt(&Auth{ID: "a", Provider: "claude"}, endsAt), nil, 0), now)

	shard.promoteExpiredLocked(endsAt.Add(subscriptionGracePeriod - time.Second))
	if got := shard.entries["a"].state; got != scheduledStateReady {
		t.Fatalf("state in the grace period = %v, want ready", got)
	}
	shard.promoteExpiredLocked(endsAt.Add(subscriptionGracePeriod))
	if got := shard.entries["a"].state; got != scheduledStateBlocked {
		t.Fatalf("state once ended = %v, want blocked", got)
	}
}

func TestAntigravitySingleAccount_LeavesEndedSubscription(t *testing.T) {
	manager, exec := newSingleAccountManager(t, "sub-sa-active", "sub-sa-next")
	now := time.Now()
	SetWeeklyQuotaHint("sub-sa-active", WeeklyQuota{ResetAt: now.Add(24 * time.Hour)}, now)
	SetWeeklyQuotaHint("sub-sa-next", WeeklyQuota{ResetAt: now.Add(72 * time.Hour)}, now)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, exec, "sub-sa-active")

	active, _ := manager.GetByID("sub-sa-active")
	if _, err := manager.Update(context.Background(), endingAt(active, now.Add(-48*time.Hour))); err != nil {
		t.Fatal(err)
	}
	idleSingleAccount(manager, time.Hour)
	if err := executeSingleAccount(manager); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, exec, "sub-sa-next")
}
