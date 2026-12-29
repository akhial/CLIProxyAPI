package cliproxy

import (
	"context"
	"fmt"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestWeeklyResetRoutingStrategyNormalization(t *testing.T) {
	for _, input := range []string{"weekly-reset-weighted-round-robin", "weeklyresetweightedroundrobin", "weekly-reset-wrr", " Weekly-Reset-WRR "} {
		state := normalizedRoutingRuntimeState(&internalconfig.Config{
			Routing: internalconfig.RoutingConfig{Strategy: input},
		})
		if state.strategy != "weekly-reset-weighted-round-robin" {
			t.Fatalf("strategy for %q = %q, want weekly-reset-weighted-round-robin", input, state.strategy)
		}
		if _, ok := newRoutingSelector(state).(*coreauth.WeightedRoundRobinSelector); !ok {
			t.Fatalf("selector type for %q = %T, want *auth.WeightedRoundRobinSelector", input, newRoutingSelector(state))
		}
	}
}

// weeklyResetRoutingAuths returns a credential whose weekly quota resets in 12 hours,
// according to a registered hint, and one without a known reset.
func weeklyResetRoutingAuths(t *testing.T) []*coreauth.Auth {
	t.Helper()
	now := time.Now()
	soon := &coreauth.Auth{ID: "service-weekly-soon-" + t.Name(), Provider: "claude"}
	unknown := &coreauth.Auth{ID: "service-weekly-unknown-" + t.Name(), Provider: "claude"}
	coreauth.SetWeeklyQuotaHint(soon.ID, coreauth.WeeklyQuota{ResetAt: now.Add(12 * time.Hour), UsedPercent: -1}, now)
	return []*coreauth.Auth{soon, unknown}
}

func countRoutingPicks(t *testing.T, selector coreauth.Selector, auths []*coreauth.Auth, picks int, sessions bool) map[string]int {
	t.Helper()
	counts := make(map[string]int)
	for index := 0; index < picks; index++ {
		opts := cliproxyexecutor.Options{}
		if sessions {
			opts.OriginalRequest = []byte(fmt.Sprintf(`{"session_id":"weekly-session-%d"}`, index))
		}
		picked, errPick := selector.Pick(context.Background(), "claude", "claude-model", opts, auths)
		if errPick != nil {
			t.Fatalf("Pick() #%d error = %v", index, errPick)
		}
		counts[picked.ID]++
	}
	return counts
}

func TestWeeklyResetRoutingSelectorBoostsCredentialNearReset(t *testing.T) {
	auths := weeklyResetRoutingAuths(t)
	soonID, unknownID := auths[0].ID, auths[1].ID

	weighted := newRoutingSelector(normalizedRoutingRuntimeState(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{Strategy: "weighted-round-robin"},
	}))
	if counts := countRoutingPicks(t, weighted, auths, 20, false); counts[soonID] != 10 || counts[unknownID] != 10 {
		t.Fatalf("weighted-round-robin picks = %#v, want 10 each", counts)
	}

	weeklyReset := newRoutingSelector(normalizedRoutingRuntimeState(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{Strategy: "weekly-reset-wrr"},
	}))
	if counts := countRoutingPicks(t, weeklyReset, auths, 20, false); counts[soonID] != 20 {
		t.Fatalf("weekly-reset picks = %#v, want all on %s", counts, soonID)
	}
}

func TestWeeklyResetRoutingSelectorWithSessionAffinity(t *testing.T) {
	auths := weeklyResetRoutingAuths(t)
	soonID := auths[0].ID

	selector := newRoutingSelector(normalizedRoutingRuntimeState(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{Strategy: "weekly-reset-weighted-round-robin", SessionAffinity: true},
	}))
	if stoppable, ok := selector.(coreauth.StoppableSelector); ok {
		defer stoppable.Stop()
	}
	if _, ok := selector.(*coreauth.SessionAffinitySelector); !ok {
		t.Fatalf("selector type = %T, want *auth.SessionAffinitySelector", selector)
	}
	if counts := countRoutingPicks(t, selector, auths, 20, true); counts[soonID] != 20 {
		t.Fatalf("new session picks = %#v, want all on %s", counts, soonID)
	}
}

func TestApplyManagerConfigSwitchesToWeeklyResetStrategy(t *testing.T) {
	auths := weeklyResetRoutingAuths(t)
	soonID := auths[0].ID
	service := &Service{coreManager: coreauth.NewManager(nil, &coreauth.WeightedRoundRobinSelector{}, nil)}

	commit := configCommit{cfg: &internalconfig.Config{
		Routing: internalconfig.RoutingConfig{Strategy: "weekly-reset-wrr"},
	}, sequence: 1}
	if !service.applyManagerConfig(context.Background(), commit) {
		t.Fatal("applyManagerConfig failed")
	}
	if counts := countRoutingPicks(t, service.coreManager.Selector(), auths, 20, false); counts[soonID] != 20 {
		t.Fatalf("picks after switching strategy = %#v, want all on %s", counts, soonID)
	}
}

func TestApplyManagerConfigSwitchesFromWeeklyResetStrategy(t *testing.T) {
	auths := weeklyResetRoutingAuths(t)
	soonID, unknownID := auths[0].ID, auths[1].ID
	service := &Service{coreManager: coreauth.NewManager(nil, coreauth.NewWeeklyResetWeightedRoundRobinSelector(), nil)}

	// Upstream keeps the weighted selector across routing changes; a weekly-reset one must
	// not be kept for plain weighted-round-robin.
	commit := configCommit{cfg: &internalconfig.Config{
		Routing: internalconfig.RoutingConfig{Strategy: "weighted-round-robin"},
	}, sequence: 1}
	if !service.applyManagerConfig(context.Background(), commit) {
		t.Fatal("applyManagerConfig failed")
	}
	if counts := countRoutingPicks(t, service.coreManager.Selector(), auths, 20, false); counts[soonID] != 10 || counts[unknownID] != 10 {
		t.Fatalf("picks after switching to weighted-round-robin = %#v, want 10 each", counts)
	}
}

func TestReuseWeightedRoundRobinSelectorKeepsMatchingRanking(t *testing.T) {
	weekly := coreauth.NewWeeklyResetWeightedRoundRobinSelector()
	plain := &coreauth.WeightedRoundRobinSelector{}
	affinity := coreauth.NewSessionAffinitySelector(weekly)
	defer affinity.Stop()

	if got := coreauth.ReuseWeightedRoundRobinSelector(affinity, coreauth.NewWeeklyResetWeightedRoundRobinSelector()); got != weekly {
		t.Fatal("weekly-reset selector was not reused for weekly-reset routing")
	}
	if got := coreauth.ReuseWeightedRoundRobinSelector(plain, &coreauth.WeightedRoundRobinSelector{}); got != plain {
		t.Fatal("plain weighted selector was not reused for weighted-round-robin")
	}
	want := &coreauth.WeightedRoundRobinSelector{}
	if got := coreauth.ReuseWeightedRoundRobinSelector(weekly, want); got != want {
		t.Fatal("weekly-reset selector was reused for plain weighted-round-robin")
	}
	want = coreauth.NewWeeklyResetWeightedRoundRobinSelector()
	if got := coreauth.ReuseWeightedRoundRobinSelector(plain, want); got != want {
		t.Fatal("plain weighted selector was reused for weekly-reset routing")
	}
	fable := coreauth.NewFableResetWeightedRoundRobinSelector()
	if got := coreauth.ReuseWeightedRoundRobinSelector(weekly, fable); got != fable {
		t.Fatal("weekly-reset selector without the Fable target was reused with fable-reset-target on")
	}
	want = coreauth.NewWeeklyResetWeightedRoundRobinSelector()
	if got := coreauth.ReuseWeightedRoundRobinSelector(fable, want); got != want {
		t.Fatal("Fable-target selector was reused with fable-reset-target off")
	}
	if got := coreauth.ReuseWeightedRoundRobinSelector(fable, coreauth.NewFableResetWeightedRoundRobinSelector()); got != fable {
		t.Fatal("Fable-target selector was not reused with fable-reset-target on")
	}
}

func TestFableResetTargetNeedsWeeklyResetStrategy(t *testing.T) {
	for _, tc := range []struct {
		strategy string
		want     bool
	}{{"weekly-reset-wrr", true}, {"round-robin", false}, {"weighted-round-robin", false}} {
		state := normalizedRoutingRuntimeState(&internalconfig.Config{
			Routing: internalconfig.RoutingConfig{Strategy: tc.strategy, FableResetTarget: true},
		})
		if state.fableResetTarget != tc.want {
			t.Fatalf("fable-reset-target with %s = %v, want %v", tc.strategy, state.fableResetTarget, tc.want)
		}
	}
}

func TestOpusReserveConfigAndReload(t *testing.T) {
	cfg := &internalconfig.Config{Routing: internalconfig.RoutingConfig{Strategy: "weekly-reset-wrr", SessionAffinity: true, FableResetTarget: true}}
	off := normalizedRoutingRuntimeState(cfg)
	cfg.Routing.OpusSessionReserve = true
	on := normalizedRoutingRuntimeState(cfg)
	if off.equal(on) || !on.opusSessionReserve {
		t.Fatal("reserve toggle was ignored")
	}
	a := newRoutingSelector(off)
	b := newRoutingSelectorWithExisting(on, a)
	defer a.(coreauth.StoppableSelector).Stop()
	defer b.(coreauth.StoppableSelector).Stop()
	if coreauth.UnwrapWeightedRoundRobinSelector(a) == coreauth.UnwrapWeightedRoundRobinSelector(b) {
		t.Fatal("obsolete selector reused")
	}
	pool := weeklyResetRoutingAuths(t)
	now := time.Now().Add(time.Second)
	for i, p := range []float64{96, 20} {
		coreauth.SetWeeklyQuotaHint(pool[i].ID, coreauth.WeeklyQuota{ResetAt: now.Add(time.Duration(i+1) * 24 * time.Hour), UsedPercent: p}, now)
	}
	for i, s := range []coreauth.Selector{a, b} {
		// The first session goes to the draining account either way. The reserve keeps the second off.
		for session, want := range []int{0, i} {
			opts := cliproxyexecutor.Options{OriginalRequest: []byte(fmt.Sprintf(`{"session_id":"reserve-check-%d"}`, session))}
			got, err := s.Pick(context.Background(), "claude", "claude-opus-5-6", opts, pool)
			if err != nil || got == nil || got.ID != pool[want].ID {
				t.Fatalf("reserve=%d session=%d, got %v, %v", i, session, got, err)
			}
		}
	}
	cfg.Routing.SessionAffinity = false
	if normalizedRoutingRuntimeState(cfg).opusSessionReserve {
		t.Fatal("reserve without affinity")
	}
	cfg.Routing.SessionAffinity = true
	cfg.Routing.Strategy = "weighted-round-robin"
	if normalizedRoutingRuntimeState(cfg).opusSessionReserve {
		t.Fatal("reserve without weekly strategy")
	}
}
