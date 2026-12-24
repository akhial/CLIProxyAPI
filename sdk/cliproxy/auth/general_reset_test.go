package auth

import (
	"context"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// generalResetTestAuth is a Claude credential without a 5-hour limit whose week resets in
// weekLeft with weekly (a 0..1 fraction) used, and whose unused general reset expires in
// resetLeft (0 for none).
func generalResetTestAuth(boost *weeklyResetBoost, id string, weekLeft time.Duration, weekly float64, resetLeft time.Duration) *Auth {
	now := boost.clock()
	if resetLeft > 0 {
		boost.generalResets.set(id, now.Add(resetLeft), now)
	}
	return weeklyResetTestAuth(id, "claude", "1", claudeQuota(now.Add(weekLeft), now, weekly, -1))
}

func TestGeneralReset_ExpiringResetClosestToLimitGoesFirst(t *testing.T) {
	boost, _ := newFableTargetTestBoost()
	const day = 24 * time.Hour
	low := generalResetTestAuth(boost, "low", 4*day+4*time.Hour, 0.87, day)
	some := generalResetTestAuth(boost, "some", 4*day+13*time.Hour, 0.10, day)
	freshA := generalResetTestAuth(boost, "fresh-a", 5*day+23*time.Hour, 0, day)
	freshB := generalResetTestAuth(boost, "fresh-b", 5*day+17*time.Hour, 0, day)
	spent := generalResetTestAuth(boost, "spent", 3*day+21*time.Hour, 0.79, 0)

	for _, model := range []string{"claude-opus-5-6", "claude-fable-5-2"} {
		assertWeights(t, rankModelWeights(boost, model, spent, freshA, freshB, some, low), map[string]int64{"low": 1})
		assertWeights(t, rankModelWeights(boost, model, spent, freshA, freshB, some), map[string]int64{"some": 1})
		// Equal resets go one at a time instead of sharing traffic.
		assertWeights(t, rankModelWeights(boost, model, spent, freshB, freshA), map[string]int64{"fresh-a": 1})
	}
}

func TestGeneralReset_OnlyExpiringResetsWithWeekLeftCount(t *testing.T) {
	const day = 24 * time.Hour
	cases := []struct {
		name      string
		weekly    float64
		resetLeft time.Duration
		want      string
	}{
		{"expires before the week ends", 0.5, day, "reset"},
		{"outlives the week", 0.5, 20 * day, "plain"},
		{"week used up, waiting for the claim", 1, day, "plain"},
	}
	for _, tc := range cases {
		boost, _ := newWeeklyResetTestBoost()
		reset := generalResetTestAuth(boost, "reset", 5*day, tc.weekly, tc.resetLeft)
		plain := generalResetTestAuth(boost, "plain", 3*day, 0.2, 0)
		t.Log(tc.name)
		assertWeights(t, rankWeights(boost, reset, plain), map[string]int64{tc.want: 1})
	}

	boost, clock := newWeeklyResetTestBoost()
	reset := generalResetTestAuth(boost, "reset", 5*day, 0.5, day)
	plain := generalResetTestAuth(boost, "plain", 3*day, 0.2, 0)
	clock.Advance(day)
	assertWeights(t, rankWeights(boost, reset, plain), map[string]int64{"plain": 1})
}

func TestGeneralReset_FableSkipsAccountWithoutFableLeft(t *testing.T) {
	boost, clock := newFableTargetTestBoost()
	reset := generalResetTestAuth(boost, "reset", 5*24*time.Hour, 0.6, 24*time.Hour)
	boost.fableUsage.set("reset", FableUsage{UsedPercent: 100, ResetAt: clock.now.Add(5 * 24 * time.Hour)}, clock.now)
	plain := generalResetTestAuth(boost, "plain", 3*24*time.Hour, 0.2, 0)

	assertWeights(t, rankModelWeights(boost, "claude-fable-5-2", reset, plain), map[string]int64{"plain": 1})
	assertWeights(t, rankModelWeights(boost, "claude-opus-5-6", reset, plain), map[string]int64{"reset": 1})
}

// A general reset outranks the Fable target, for Fable requests too.
func TestGeneralReset_OutranksFableTarget(t *testing.T) {
	boost, clock := newFableTargetTestBoost()
	general := generalResetTestAuth(boost, "general", 4*24*time.Hour, 0.3, 24*time.Hour)
	fable := fableTestAuth(boost, "fable", clock.now.Add(5*24*time.Hour), 0.2, 10, true)

	assertWeights(t, rankModelWeights(boost, "claude-fable-5-2", general, fable), map[string]int64{"general": 1})
	boost.generalResets.set("general", time.Time{}, clock.now)
	assertWeights(t, rankModelWeights(boost, "claude-fable-5-2", general, fable), map[string]int64{"fable": 1})
}

// Sessions already bound to an account without a reset move to the expiring one, also
// without the Fable target; "never" keeps them.
func TestGeneralReset_RebindsSessions(t *testing.T) {
	for rebindOn, want := range map[string]string{SessionAffinityRebindOnAny: "reset", SessionAffinityRebindOnNever: "plain"} {
		boost, clock := newWeeklyResetTestBoost()
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &WeightedRoundRobinSelector{resetBoost: boost},
			TTL:      time.Hour,
			RebindOn: rebindOn,
		})
		plain := generalResetTestAuth(boost, "plain", 3*24*time.Hour, 0.2, 0)
		reset := generalResetTestAuth(boost, "reset", 4*24*time.Hour, 0.87, 0)
		pick := func() string {
			opts := cliproxyexecutor.Options{OriginalRequest: []byte(`{"session_id":"s"}`)}
			picked, errPick := selector.Pick(context.Background(), "claude", "claude-opus-5-6", opts, []*Auth{plain, reset})
			if errPick != nil {
				t.Fatalf("Pick() error = %v", errPick)
			}
			return picked.ID
		}
		if got := pick(); got != "plain" {
			t.Fatalf("first pick = %s, want plain (earliest weekly reset)", got)
		}
		boost.generalResets.set("reset", clock.now.Add(24*time.Hour), clock.now)
		if got := pick(); got != want {
			t.Errorf("rebind-on %s: pick with an expiring reset = %s, want %s", rebindOn, got, want)
		}
		selector.Stop()
	}
}
