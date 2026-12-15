package management

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestQuotaHistoryCollector_AntigravityWeeklyResetWarmup(t *testing.T) {
	baseTime := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	expiredReset := time.Date(2026, 12, 12, 21, 51, 34, 0, time.UTC)
	oldSampleTime := time.Date(2026, 12, 10, 10, 22, 0, 0, time.UTC) // 5 days ago (> 48h startup lookback)
	newReset := baseTime.Add(7 * 24 * time.Hour)

	auth := testQuotaHistoryAntigravityAuth()
	auth.ID = "antigravity-example@example.com.json"

	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	clock.now = baseTime

	// Persist a 5-day-old sample in the store (outside 48h startup window).
	if err := collector.store.Append(quotaHistorySample{
		T:        oldSampleTime.UnixMilli(),
		AuthID:   auth.ID,
		Provider: "antigravity",
		Src:      quotaHistorySourcePoll,
		Windows: []quotaHistoryWindow{
			{ID: quotaHistoryWindowSevenDay, PeriodS: quotaHistoryWeekSeconds, Used: 100, ResetAt: expiredReset.UnixMilli()},
		},
	}); err != nil {
		t.Fatalf("append old sample: %v", err)
	}

	agyCfg := &config.Config{
		Antigravity: config.AntigravityConfig{
			WeeklyResetWarmup:      true,
			WeeklyResetWarmupDelay: "10m",
			WeeklyResetWarmupModel: "gemini-4-neon",
		},
	}
	collector.cfgSnapshot = func() *config.Config { return agyCfg }

	var warmups []string
	collector.warmupFunc = func(_ context.Context, a *coreauth.Auth, model, msg string) (string, error) {
		warmups = append(warmups, fmt.Sprintf("%s|%s|%s", a.ID, model, msg))
		return "tok-fresh", nil
	}
	doer.set(quotaHistoryAntigravityQuotaURLs[0], fakeQuotaHistoryResponse{
		status: http.StatusOK,
		body: fmt.Sprintf(
			`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.999,"resetTime":"%s"}]}]}`,
			newReset.Format(time.RFC3339),
		),
	})

	collector.tick(context.Background())
	if len(warmups) != 1 {
		t.Fatalf("warmups = %v, want 1 call", warmups)
	}
	wantCall := auth.ID + "|gemini-4-neon|Hi Neon!"
	if warmups[0] != wantCall {
		t.Fatalf("warmup call = %q, want %q", warmups[0], wantCall)
	}

	st := collector.state(auth.ID)
	w, ok := findSevenDayWindow(st.windows)
	if !ok || w.ResetAt != newReset.UnixMilli() {
		t.Fatalf("state seven_day after warmup = %+v (ok=%v), want resetAt=%d", w, ok, newReset.UnixMilli())
	}

	// Next tick must not re-trigger warmup.
	clock.Advance(5 * time.Minute)
	collector.tick(context.Background())
	if len(warmups) != 1 {
		t.Fatalf("unexpected second warmup: %v", warmups)
	}
}

func TestQuotaHistoryCollector_AntigravityWarmupRespectsDelayAndBackoff(t *testing.T) {
	resetAt := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
	auth := testQuotaHistoryAntigravityAuth()
	auth.ID = "antigravity-delay-test"

	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	clock.now = resetAt.Add(5 * time.Minute) // only 5m past reset, delay is 10m

	collector.cfgSnapshot = func() *config.Config {
		return &config.Config{
			Antigravity: config.AntigravityConfig{
				WeeklyResetWarmup:      true,
				WeeklyResetWarmupDelay: "10m",
			},
		}
	}
	st := collector.state(auth.ID)
	st.lastSample = resetAt.Add(-time.Hour)
	st.windows = []quotaHistoryWindow{
		{ID: quotaHistoryWindowSevenDay, PeriodS: quotaHistoryWeekSeconds, Used: 100, ResetAt: resetAt.UnixMilli()},
	}

	calls := 0
	failNext := true
	collector.warmupFunc = func(_ context.Context, _ *coreauth.Auth, _, _ string) (string, error) {
		calls++
		if failNext {
			return "", errors.New("temporary 503")
		}
		return "tok-ok", nil
	}
	nextReset := resetAt.Add(7*24*time.Hour + 20*time.Minute)
	doer.set(quotaHistoryAntigravityQuotaURLs[0], fakeQuotaHistoryResponse{
		status: http.StatusOK,
		body: fmt.Sprintf(
			`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.998,"resetTime":"%s"}]}]}`,
			nextReset.Format(time.RFC3339),
		),
	})

	// At +5m: too early.
	collector.tick(context.Background())
	if calls != 0 {
		t.Fatalf("warmup fired too early at +5m (calls=%d)", calls)
	}

	// At +11m: fires and fails, schedules 5m backoff.
	clock.Advance(6 * time.Minute)
	collector.tick(context.Background())
	if calls != 1 {
		t.Fatalf("expected 1 warmup attempt at +11m, got %d", calls)
	}

	// At +13m (inside 5m backoff): skipped.
	clock.Advance(2 * time.Minute)
	collector.tick(context.Background())
	if calls != 1 {
		t.Fatalf("warmup fired during backoff (calls=%d)", calls)
	}

	// At +17m (after 5m backoff): succeeds and records new reset_at.
	failNext = false
	clock.Advance(4 * time.Minute)
	collector.tick(context.Background())
	if calls != 2 {
		t.Fatalf("expected retry after backoff (calls=%d)", calls)
	}
	if w, ok := findSevenDayWindow(st.windows); !ok || w.ResetAt != nextReset.UnixMilli() {
		t.Fatalf("state seven_day after retry = %+v, want %d", w, nextReset.UnixMilli())
	}
}

func TestQuotaHistoryCollector_AntigravityWarmupSkipsExpiredSubscription(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	expiredReset := now.Add(-2 * time.Hour)

	auth := testQuotaHistoryAntigravityAuth()
	auth.ID = "antigravity-expired-sub"
	auth.Metadata[coreauth.MetadataSubscriptionEndsAt] = "2026-12-22T00:00:00Z"

	collector, clock, _ := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	clock.now = now
	collector.cfgSnapshot = func() *config.Config {
		return &config.Config{
			Antigravity: config.AntigravityConfig{WeeklyResetWarmup: true},
		}
	}
	st := collector.state(auth.ID)
	st.lastSample = expiredReset.Add(-time.Hour)
	st.windows = []quotaHistoryWindow{
		{ID: quotaHistoryWindowSevenDay, PeriodS: quotaHistoryWeekSeconds, Used: 100, ResetAt: expiredReset.UnixMilli()},
	}

	calls := 0
	collector.warmupFunc = func(_ context.Context, _ *coreauth.Auth, _, _ string) (string, error) {
		calls++
		return "tok", nil
	}

	collector.tick(context.Background())
	if calls != 0 {
		t.Fatalf("warmup called %d times for expired subscription", calls)
	}
}
