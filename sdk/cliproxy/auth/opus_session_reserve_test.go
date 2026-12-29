package auth

import (
	"context"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const reserveTestModel = "claude-opus-5-6"

func TestOpusReserveThresholdAndDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name        string
		used        float64
		week, grant time.Duration
		want        string
	}{
		{"below threshold", .949, 8 * time.Hour, 0, "first"},
		{"exact threshold", .95, 8 * time.Hour, 0, "other"},
		{"five hours", .95, 5 * time.Hour, 0, "other"},
		{"four hours three points left", .97, 4 * time.Hour, 0, "other"},
		{"four hours four points left", .96, 4 * time.Hour, 0, "first"},
		{"one hour one point left", .99, time.Hour, 0, "first"},
		{"expiring banked reset", .99, 48 * time.Hour, time.Hour, "first"},
		{"grant deadline is not its ranking offset", .97, 48 * time.Hour, 264 * time.Minute, "other"},
		{"spent account", 1, time.Hour, 0, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := newWeeklyResetTestBoost()
			b.opusSessionReserve = true
			first := generalResetTestAuth(b, "first", tc.week, tc.used, tc.grant)
			other := generalResetTestAuth(b, "other", 72*time.Hour, .2, 0)
			b.notePick("first")
			assertWeights(t, rankModelWeights(b, reserveTestModel, first, other), map[string]int64{tc.want: 1})
			for _, m := range []string{"claude-sonnet-5-6", "claude-fable-5-2", "gemini-4-neon"} {
				assertWeights(t, rankModelWeights(b, m, first, other), map[string]int64{"first": 1})
			}
		})
	}
}

func TestOpusReserveFallbackAndRefresh(t *testing.T) {
	b, clock := newWeeklyResetTestBoost()
	b.opusSessionReserve = true
	a := generalResetTestAuth(b, "a", 8*time.Hour, .99, 0)
	c := generalResetTestAuth(b, "c", 24*time.Hour, .98, 0)
	unknown := &Auth{ID: "unknown", Provider: "claude"}
	b.notePick("a")
	b.notePick("c")
	for _, pool := range [][]*Auth{{a}, {a, c}, {a, unknown}} {
		assertWeights(t, rankModelWeights(b, reserveTestModel, pool...), map[string]int64{"a": 1})
	}
	b.weeklyHints.set("c", WeeklyQuota{ResetAt: clock.now.Add(24 * time.Hour), UsedPercent: 20}, clock.now.Add(time.Second))
	assertWeights(t, rankModelWeights(b, reserveTestModel, a, c), map[string]int64{"c": 1})
	a.Metadata = map[string]any{MetadataSubscriptionEndsAt: clock.now.Add(time.Hour)}
	assertWeights(t, rankModelWeights(b, reserveTestModel, a, c), map[string]int64{"a": 1})
	a.Metadata = nil
	clock.Advance(9 * time.Hour)
	b.notePick("c")
	// The old 99% reading expired. With no other headroom it can now take a new session.
	b.weeklyHints.set("c", WeeklyQuota{ResetAt: clock.now.Add(24 * time.Hour), UsedPercent: 96}, clock.now)
	assertWeights(t, rankModelWeights(b, reserveTestModel, a, c), map[string]int64{"a": 1})
}

func TestOpusReserveWarmAndCold(t *testing.T) {
	b, clock := newFableTargetTestBoost()
	b.opusSessionReserve = true
	s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &WeightedRoundRobinSelector{resetBoost: b}, TTL: time.Hour})
	defer s.Stop()
	a := generalResetTestAuth(b, "a", 24*time.Hour, .90, 8*time.Hour)
	c := generalResetTestAuth(b, "c", 48*time.Hour, .25, 0)
	pick := func(session, want string) {
		t.Helper()
		opts := cliproxyexecutor.Options{OriginalRequest: []byte(`{"session_id":"` + session + `"}`)}
		got, err := s.Pick(context.Background(), "claude", reserveTestModel, opts, []*Auth{a, c})
		if err != nil || got == nil || got.ID != want {
			t.Fatalf("session %s: got %v err %v, want %s", session, got, err, want)
		}
	}
	pick("warm", "a")
	a.Quota = claudeQuota(clock.now.Add(24*time.Hour), clock.now.Add(time.Second), .96, -1)
	pick("new", "c")
	pick("warm", "a")
	// A grant on A must not steal C's active session, even after its reserve opens.
	clock.Advance(6 * time.Hour)
	pick("new", "c")
	pick("later", "a")
	a.Disabled = true
	pick("warm", "c")
}

func TestOpusReserveKeepsFableRoom(t *testing.T) {
	b, clock := newFableTargetTestBoost()
	b.opusSessionReserve = true
	a := fableTestAuth(b, "a", clock.now.Add(12*time.Hour), .66, 40, true)
	c := fableTestAuth(b, "c", clock.now.Add(48*time.Hour), .2, 0, false)
	b.notePick("a")
	// 30 points belong to Fable. Only four remain for Opus.
	assertWeights(t, rankModelWeights(b, reserveTestModel, a, c), map[string]int64{"c": 1})
	assertWeights(t, rankModelWeights(b, "claude-fable-5-2", a, c), map[string]int64{"a": 1})
	assertWeights(t, rankModelWeights(b, "claude-sonnet-5", a, c), map[string]int64{"a": 1})
	// Do not spend Fable's protected room when the only other account is draining.
	a.Quota = claudeQuota(clock.now.Add(12*time.Hour), clock.now, .70, -1)
	c.Quota = claudeQuota(clock.now.Add(48*time.Hour), clock.now, .97, -1)
	assertWeights(t, rankModelWeights(b, reserveTestModel, a, c), map[string]int64{"c": 1})
}

func TestOpusReserveIdleAccountTakesOneSession(t *testing.T) {
	b, clock := newWeeklyResetTestBoost()
	b.opusSessionReserve = true
	s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &WeightedRoundRobinSelector{resetBoost: b}, TTL: time.Hour})
	defer s.Stop()
	a := generalResetTestAuth(b, "a", 10*time.Hour+44*time.Minute, .95, 0)
	c := generalResetTestAuth(b, "c", 128*time.Hour, .57, 0)
	pick := func(session, want string, countTokens bool) {
		t.Helper()
		opts := cliproxyexecutor.Options{OriginalRequest: []byte(`{"session_id":"` + session + `"}`)}
		if countTokens {
			opts.Metadata = map[string]any{countTokensOperationMetadataKey: true}
		}
		got, err := s.Pick(context.Background(), "claude", reserveTestModel, opts, []*Auth{a, c})
		if err != nil || got == nil || got.ID != want {
			t.Fatalf("session %s: got %v err %v, want %s", session, got, err, want)
		}
	}
	// Counting tokens does not use up the opening.
	pick("count", "a", true)
	pick("one", "a", false)
	pick("two", "c", false)
	// The session's own requests keep the reserve closed to others.
	clock.Advance(10 * time.Minute)
	pick("one", "a", false)
	clock.Advance(10 * time.Minute)
	pick("three", "c", false)
	// Once it goes quiet, the next new session takes its place.
	clock.Advance(5 * time.Minute)
	pick("four", "a", false)
	pick("five", "c", false)
	// Without quota left there is nothing to use.
	clock.Advance(time.Hour)
	a.Quota = claudeQuota(clock.now.Add(9*time.Hour), clock.now, 1, -1)
	pick("six", "c", false)
}
