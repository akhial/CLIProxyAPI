package management

import (
	"context"
	"errors"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	testClaudeUsageBody   = `{"five_hour":{"utilization":42.5,"resets_at":"2026-10-27T15:00:00Z"},"seven_day":{"utilization":16,"resets_at":"2026-11-01T09:00:00Z"}}`
	testClaudeProfileBody = `{"account":{"has_claude_max":true,"has_claude_pro":false}}`
	testCodexUsageBody    = `{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":12,"limit_window_seconds":18000,"reset_after_seconds":3600},"secondary_window":{"used_percent":30,"limit_window_seconds":604800,"reset_at":1762000000}}}`
)

type fakeQuotaHistoryClock struct{ now time.Time }

func (c *fakeQuotaHistoryClock) Now() time.Time          { return c.now }
func (c *fakeQuotaHistoryClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

type fakeQuotaHistoryResponse struct {
	status int
	body   string
	err    error
}

type fakeQuotaHistoryDoer struct {
	mu        sync.Mutex
	requests  []*http.Request
	responses map[string]fakeQuotaHistoryResponse
}

func (d *fakeQuotaHistoryDoer) Do(_ *coreauth.Auth, req *http.Request) (int, []byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests = append(d.requests, req)
	response, ok := d.responses[req.URL.String()]
	if !ok {
		return http.StatusNotFound, nil, nil
	}
	if response.err != nil {
		return 0, nil, response.err
	}
	return response.status, []byte(response.body), nil
}

func (d *fakeQuotaHistoryDoer) set(url string, response fakeQuotaHistoryResponse) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.responses[url] = response
}

func (d *fakeQuotaHistoryDoer) requestsTo(url string) []*http.Request {
	d.mu.Lock()
	defer d.mu.Unlock()
	var matched []*http.Request
	for _, req := range d.requests {
		if req.URL.String() == url {
			matched = append(matched, req)
		}
	}
	return matched
}

// total counts usage requests; the Antigravity settings read that rides along
// with a quota poll is checked separately.
func (d *fakeQuotaHistoryDoer) total() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	count := 0
	for _, req := range d.requests {
		if req.URL.String() != quotaHistoryAntigravityUserInfoURL {
			count++
		}
	}
	return count
}

func newTestQuotaHistoryCollector(t *testing.T, pollInterval time.Duration, auths ...*coreauth.Auth) (*quotaHistoryCollector, *fakeQuotaHistoryClock, *fakeQuotaHistoryDoer) {
	t.Helper()
	clock := &fakeQuotaHistoryClock{now: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)}
	doer := &fakeQuotaHistoryDoer{responses: map[string]fakeQuotaHistoryResponse{
		quotaHistoryClaudeUsageURL:       {status: http.StatusOK, body: testClaudeUsageBody},
		quotaHistoryClaudeProfileURL:     {status: http.StatusOK, body: testClaudeProfileBody},
		quotaHistoryCodexUsageURL:        {status: http.StatusOK, body: testCodexUsageBody},
		quotaHistoryClaudeResetGrantsURL: {status: http.StatusOK, body: testClaudeResetGrantsBody},
	}}
	// A nil handler still resolves Claude/Codex tokens from metadata, like APICall.
	collector := newQuotaHistoryCollector(nil, newQuotaHistoryStore(t.TempDir()), pollInterval)
	collector.nowFunc = clock.Now
	collector.listAuths = func() []*coreauth.Auth { return auths }
	collector.do = doer.Do
	return collector, clock, doer
}

func testQuotaHistoryClaudeAuth() *coreauth.Auth {
	return &coreauth.Auth{
		ID:       "claude-a@x.com.json",
		Provider: "claude",
		FileName: "claude-a@x.com.json",
		Label:    "claude-a",
		Metadata: map[string]any{"type": "claude", "access_token": "claude-token", "email": "a@x.com"},
	}
}

func testQuotaHistoryCodexAuth() *coreauth.Auth {
	claims := `{"email":"b@x.com","https://api.openai.com/auth":{"chatgpt_account_id":"acct-123","chatgpt_plan_type":"team"}}`
	idToken := "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
	return &coreauth.Auth{
		ID:       "codex-b.json",
		Provider: "codex",
		FileName: filepath.Join("auths", "codex-b.json"),
		Metadata: map[string]any{"type": "codex", "access_token": "codex-token", "email": "b@x.com", "id_token": idToken},
	}
}

func readTestQuotaHistorySamples(t *testing.T, collector *quotaHistoryCollector) []quotaHistorySample {
	t.Helper()
	now := collector.nowFunc()
	samples, errRead := collector.store.Read(now.Add(-72*time.Hour), now.Add(72*time.Hour))
	if errRead != nil {
		t.Fatalf("Read: %v", errRead)
	}
	return samples
}

func TestQuotaHistoryCollector_PollSchedule(t *testing.T) {
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, testQuotaHistoryClaudeAuth(), testQuotaHistoryCodexAuth())
	ctx := context.Background()
	start := clock.Now()

	collector.tick(ctx)
	if got := len(doer.requestsTo(quotaHistoryClaudeUsageURL)); got != 1 {
		t.Fatalf("claude usage requests = %d, want 1", got)
	}
	if got := len(doer.requestsTo(quotaHistoryClaudeProfileURL)); got != 1 {
		t.Fatalf("claude profile requests = %d, want 1", got)
	}
	if got := len(doer.requestsTo(quotaHistoryCodexUsageURL)); got != 1 {
		t.Fatalf("codex usage requests = %d, want 1", got)
	}

	usageReq := doer.requestsTo(quotaHistoryClaudeUsageURL)[0]
	for key, want := range map[string]string{
		"Authorization":  "Bearer claude-token",
		"User-Agent":     quotaHistoryClaudeUserAgent,
		"Anthropic-Beta": "oauth-2025-04-20",
		"Content-Type":   "application/json",
		"Accept":         "application/json",
	} {
		if got := usageReq.Header.Get(key); got != want {
			t.Errorf("claude usage header %s = %q, want %q", key, got, want)
		}
	}
	if got := doer.requestsTo(quotaHistoryClaudeProfileURL)[0].Header.Get("Accept"); got != "" {
		t.Errorf("claude profile Accept = %q, want unset like the management UI", got)
	}
	codexReq := doer.requestsTo(quotaHistoryCodexUsageURL)[0]
	for key, want := range map[string]string{
		"Authorization":      "Bearer codex-token",
		"User-Agent":         quotaHistoryCodexUserAgent,
		"Chatgpt-Account-Id": "acct-123",
	} {
		if got := codexReq.Header.Get(key); got != want {
			t.Errorf("codex usage header %s = %q, want %q", key, got, want)
		}
	}

	samples := readTestQuotaHistorySamples(t, collector)
	if len(samples) != 2 {
		t.Fatalf("samples = %+v, want 2", samples)
	}
	byProvider := map[string]quotaHistorySample{}
	for _, sample := range samples {
		byProvider[sample.Provider] = sample
	}
	claude := byProvider["claude"]
	if claude.Src != "poll" || claude.Plan != "max" || claude.FileName != "claude-a@x.com.json" ||
		claude.Email != "a@x.com" || claude.Label != "claude-a" || claude.AuthIndex == "" || claude.T != start.UnixMilli() || len(claude.Windows) != 2 {
		t.Fatalf("claude sample = %+v", claude)
	}
	codex := byProvider["codex"]
	if codex.Src != "poll" || codex.Plan != "pro" || codex.FileName != "codex-b.json" || len(codex.Windows) != 2 ||
		codex.Windows[0].ResetAt != start.Add(time.Hour).UnixMilli() {
		t.Fatalf("codex sample = %+v", codex)
	}

	clock.Advance(5 * time.Minute)
	collector.tick(ctx)
	// Profile, reset grants, Claude usage and Codex usage from the first tick.
	if got := doer.total(); got != 4 {
		t.Fatalf("requests after 5 minutes = %d, want 4 (no new polls)", got)
	}

	clock.Advance(5 * time.Minute)
	collector.tick(ctx)
	if got := len(doer.requestsTo(quotaHistoryClaudeUsageURL)); got != 2 {
		t.Fatalf("claude usage requests after poll interval = %d, want 2", got)
	}
	if got := len(doer.requestsTo(quotaHistoryClaudeProfileURL)); got != 1 {
		t.Fatalf("claude profile requests = %d, want 1 (once per day)", got)
	}

	clock.Advance(24 * time.Hour)
	collector.tick(ctx)
	if got := len(doer.requestsTo(quotaHistoryClaudeProfileURL)); got != 2 {
		t.Fatalf("claude profile requests after a day = %d, want 2", got)
	}
	if got := len(doer.requestsTo(quotaHistoryClaudeResetGrantsURL)); got != 2 {
		t.Fatalf("reset grant reads after a day = %d, want 2 (first tick and refresh)", got)
	}
}

func TestQuotaHistoryCollector_PassiveHeadersBeforePolling(t *testing.T) {
	auth := testQuotaHistoryCodexAuth()
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	ctx := context.Background()
	observed := clock.Now().Add(-time.Minute)
	auth.Quota.ObservedAt = observed
	auth.Quota.Signals = map[string]string{
		"X-Codex-Plan-Type":                "plus",
		"X-Codex-Primary-Used-Percent":     "20",
		"X-Codex-Primary-Window-Minutes":   "300",
		"X-Codex-Primary-Reset-At":         "1761600000",
		"X-Codex-Secondary-Used-Percent":   "40",
		"X-Codex-Secondary-Window-Minutes": "10080",
		"X-Codex-Secondary-Reset-At":       "1762000000",
	}

	collector.tick(ctx)
	if got := doer.total(); got != 0 {
		t.Fatalf("requests = %d, want 0 while passive headers are fresh", got)
	}

	// An observation less than 5 minutes after the last sample is skipped, and
	// the poll interval has not elapsed either.
	clock.Advance(3 * time.Minute)
	auth.Quota.ObservedAt = observed.Add(3 * time.Minute)
	collector.tick(ctx)

	clock.Advance(3 * time.Minute)
	auth.Quota.ObservedAt = observed.Add(6 * time.Minute)
	collector.tick(ctx)
	if got := doer.total(); got != 0 {
		t.Fatalf("requests = %d, want 0", got)
	}

	// No newer observation: poll once the interval since the last sample elapses.
	clock.Advance(8 * time.Minute)
	collector.tick(ctx)
	if got := doer.total(); got != 0 {
		t.Fatalf("requests = %d, want 0 before the poll interval", got)
	}
	clock.Advance(time.Minute)
	collector.tick(ctx)
	if got := len(doer.requestsTo(quotaHistoryCodexUsageURL)); got != 1 {
		t.Fatalf("codex usage requests = %d, want 1", got)
	}

	samples := readTestQuotaHistorySamples(t, collector)
	if len(samples) != 3 {
		t.Fatalf("samples = %+v, want 3", samples)
	}
	wantSources := []string{"header", "header", "poll"}
	wantTimes := []int64{observed.UnixMilli(), observed.Add(6 * time.Minute).UnixMilli(), clock.Now().UnixMilli()}
	for i, sample := range samples {
		if sample.Src != wantSources[i] || sample.T != wantTimes[i] {
			t.Errorf("sample %d src=%s t=%d, want src=%s t=%d", i, sample.Src, sample.T, wantSources[i], wantTimes[i])
		}
	}
	if samples[0].Plan != "plus" || samples[0].Windows[0].Used != 20 || samples[0].Windows[1].ID != "seven_day" {
		t.Fatalf("header sample = %+v", samples[0])
	}
}

func TestQuotaHistoryCollector_BackoffOnFailure(t *testing.T) {
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, testQuotaHistoryCodexAuth())
	ctx := context.Background()
	doer.set(quotaHistoryCodexUsageURL, fakeQuotaHistoryResponse{status: http.StatusUnauthorized, body: `{"error":"expired"}`})

	// Expected poll attempts (minutes after start): 0, 10 (+10), 30 (+20), 70 (+40).
	attemptsAt := map[int]bool{0: true, 10: true, 30: true, 70: true}
	attempts := 0
	for minute := 0; minute <= 75; minute++ {
		if minute == 70 {
			doer.set(quotaHistoryCodexUsageURL, fakeQuotaHistoryResponse{status: http.StatusOK, body: testCodexUsageBody})
		}
		collector.tick(ctx)
		if attemptsAt[minute] {
			attempts++
		}
		if got := len(doer.requestsTo(quotaHistoryCodexUsageURL)); got != attempts {
			t.Fatalf("minute %d: requests = %d, want %d", minute, got, attempts)
		}
		clock.Advance(time.Minute)
	}
	samples := readTestQuotaHistorySamples(t, collector)
	if len(samples) != 1 || samples[0].Src != "poll" {
		t.Fatalf("samples = %+v, want only the successful poll", samples)
	}
	state := collector.states["codex-b.json"]
	if state.failures != 0 || !state.nextPollAt.IsZero() {
		t.Fatalf("state after success = %+v, want reset backoff", state)
	}
}

func TestQuotaHistoryCollector_TransportErrorAndEmptyPayloadBackOff(t *testing.T) {
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, testQuotaHistoryCodexAuth(), testQuotaHistoryClaudeAuth())
	ctx := context.Background()
	doer.set(quotaHistoryCodexUsageURL, fakeQuotaHistoryResponse{err: errors.New("dial tcp: connection refused")})
	doer.set(quotaHistoryClaudeUsageURL, fakeQuotaHistoryResponse{status: http.StatusOK, body: `{"extra_usage":{"utilization":5}}`})

	collector.tick(ctx)
	clock.Advance(time.Minute)
	collector.tick(ctx)
	if got := len(doer.requestsTo(quotaHistoryCodexUsageURL)); got != 1 {
		t.Fatalf("codex requests = %d, want 1", got)
	}
	if got := len(doer.requestsTo(quotaHistoryClaudeUsageURL)); got != 1 {
		t.Fatalf("claude requests = %d, want 1", got)
	}
	if samples := readTestQuotaHistorySamples(t, collector); len(samples) != 0 {
		t.Fatalf("samples = %+v, want none", samples)
	}
}

func TestQuotaHistoryCollector_PollingDisabledKeepsPassive(t *testing.T) {
	auth := testQuotaHistoryClaudeAuth()
	auth.Quota.ObservedAt = time.Date(2026, 10, 27, 11, 59, 0, 0, time.UTC)
	auth.Quota.Signals = map[string]string{
		"Anthropic-Ratelimit-Unified-5h-Utilization": "0.25",
		"Anthropic-Ratelimit-Unified-5h-Reset":       "1761580800",
	}
	collector, clock, doer := newTestQuotaHistoryCollector(t, 0, auth, testQuotaHistoryCodexAuth())
	for i := 0; i < 30; i++ {
		collector.tick(context.Background())
		clock.Advance(time.Minute)
	}
	if got := doer.total(); got != 0 {
		t.Fatalf("requests = %d, want 0 with polling disabled", got)
	}
	samples := readTestQuotaHistorySamples(t, collector)
	if len(samples) != 1 || samples[0].Src != "header" || samples[0].Windows[0].Used != 25 {
		t.Fatalf("samples = %+v", samples)
	}
}

func TestQuotaHistoryCollector_SkipsIneligibleCredentials(t *testing.T) {
	disabled := testQuotaHistoryClaudeAuth()
	disabled.ID, disabled.Disabled = "disabled", true
	statusDisabled := testQuotaHistoryCodexAuth()
	statusDisabled.ID, statusDisabled.Status = "status-disabled", coreauth.StatusDisabled
	apiKey := &coreauth.Auth{ID: "claude-key", Provider: "claude", Attributes: map[string]string{"api_key": "sk-ant-xyz"}}
	gemini := &coreauth.Auth{ID: "gemini", Provider: "gemini", Metadata: map[string]any{"access_token": "g"}}
	collector, _, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, disabled, statusDisabled, apiKey, gemini, nil)
	collector.tick(context.Background())
	if got := doer.total(); got != 0 {
		t.Fatalf("requests = %d, want 0", got)
	}
}

func TestQuotaHistoryCollector_RestoresScheduleFromStore(t *testing.T) {
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, testQuotaHistoryCodexAuth())
	if errAppend := collector.store.Append(quotaHistorySample{
		T:        clock.Now().Add(-3 * time.Minute).UnixMilli(),
		AuthID:   "codex-b.json",
		Provider: "codex",
		Plan:     "enterprise",
		Src:      "poll",
		Windows:  []quotaHistoryWindow{{ID: "seven_day", PeriodS: 604800, Used: 1}},
	}); errAppend != nil {
		t.Fatal(errAppend)
	}
	collector.tick(context.Background())
	if got := doer.total(); got != 0 {
		t.Fatalf("requests = %d, want 0 right after a restart", got)
	}
	if plan := collector.states["codex-b.json"].plan; plan != "enterprise" {
		t.Fatalf("restored plan = %q", plan)
	}
	clock.Advance(7 * time.Minute)
	collector.tick(context.Background())
	if got := doer.total(); got != 1 {
		t.Fatalf("requests = %d, want 1 once the interval since the stored sample elapsed", got)
	}
}

func TestQuotaHistoryCollector_CodexPlanFallsBackToIDToken(t *testing.T) {
	collector, _, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, testQuotaHistoryCodexAuth())
	doer.set(quotaHistoryCodexUsageURL, fakeQuotaHistoryResponse{status: http.StatusOK, body: `{"rate_limit":{"primary_window":{"used_percent":3,"limit_window_seconds":604800}}}`})
	collector.tick(context.Background())
	samples := readTestQuotaHistorySamples(t, collector)
	if len(samples) != 1 || samples[0].Plan != "team" {
		t.Fatalf("samples = %+v, want plan from id_token", samples)
	}
}

func TestResolveQuotaHistoryDir(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "config.yaml")
	authDir := filepath.Join(root, "auths")

	dir, errDir := resolveQuotaHistoryDir("", configPath, authDir)
	if errDir != nil || dir != filepath.Join(root, "quota-history") {
		t.Fatalf("default dir = %q, %v", dir, errDir)
	}
	override := filepath.Join(root, "elsewhere")
	if dir, errDir = resolveQuotaHistoryDir("  "+override+"  ", configPath, authDir); errDir != nil || dir != override {
		t.Fatalf("override dir = %q, %v", dir, errDir)
	}
	if _, errDir = resolveQuotaHistoryDir(filepath.Join(authDir, "history"), configPath, authDir); errDir == nil {
		t.Fatal("expected a directory inside the auth dir to be rejected")
	}
	if _, errDir = resolveQuotaHistoryDir("", configPath, root); errDir == nil {
		t.Fatal("expected the default dir to be rejected when the auth dir is the config dir")
	}
	if dir, errDir = resolveQuotaHistoryDir("", configPath, filepath.Join(root, "quota")); errDir != nil || dir != filepath.Join(root, "quota-history") {
		t.Fatalf("sibling auth dir with a shared prefix: %q, %v", dir, errDir)
	}
	if _, errDir = resolveQuotaHistoryDir("", "", authDir); errDir == nil {
		t.Fatal("expected an error without a config path or override")
	}
}

func TestQuotaHistoryPollIntervalFromEnv(t *testing.T) {
	tests := map[string]time.Duration{
		"":       quotaHistoryDefaultPollInterval,
		"0":      0,
		"15m":    15 * time.Minute,
		"-1m":    quotaHistoryDefaultPollInterval,
		"often":  quotaHistoryDefaultPollInterval,
		" 90s  ": 90 * time.Second,
	}
	for raw, want := range tests {
		t.Setenv(quotaHistoryPollIntervalEnv, raw)
		if got := quotaHistoryPollIntervalFromEnv(); got != want {
			t.Errorf("%s=%q: interval = %s, want %s", quotaHistoryPollIntervalEnv, raw, got, want)
		}
	}
}

func TestHandlerStartStopQuotaHistory(t *testing.T) {
	root := t.TempDir()
	h := &Handler{configFilePath: filepath.Join(root, "config.yaml")}

	t.Setenv(quotaHistoryDisableEnv, "1")
	h.StartQuotaHistory()
	if quotaHistoryCollectorFor(h) != nil {
		t.Fatal("collector started although QUOTA_HISTORY_DISABLE=1")
	}

	t.Setenv(quotaHistoryDisableEnv, "")
	t.Setenv(quotaHistoryDirEnv, filepath.Join(root, "history"))
	t.Setenv(quotaHistoryPollIntervalEnv, "0")
	h.StartQuotaHistory()
	collector := quotaHistoryCollectorFor(h)
	if collector == nil {
		t.Fatal("collector not started")
	}
	if collector.store.dir != filepath.Join(root, "history") || collector.pollInterval != 0 {
		t.Fatalf("collector dir=%q poll=%s", collector.store.dir, collector.pollInterval)
	}
	h.StartQuotaHistory()
	if quotaHistoryCollectorFor(h) != collector {
		t.Fatal("second start replaced the running collector")
	}

	h.StopQuotaHistory()
	if quotaHistoryCollectorFor(h) != nil {
		t.Fatal("collector still registered after stop")
	}
	select {
	case <-collector.done:
	default:
		t.Fatal("collector goroutine still running after stop")
	}
	h.StopQuotaHistory()
	(*Handler)(nil).StartQuotaHistory()
	(*Handler)(nil).StopQuotaHistory()
}

func TestHandlerStartQuotaHistoryRestoresRoutingHintsBeforeReturning(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "history")
	h := &Handler{configFilePath: filepath.Join(root, "config.yaml")}
	t.Setenv(quotaHistoryDisableEnv, "")
	t.Setenv(quotaHistoryDirEnv, dir)
	t.Setenv(quotaHistoryPollIntervalEnv, "0")

	exemptID := "start-restore-exempt-" + t.Name()
	limitedID := "start-restore-limited-" + t.Name()
	sampledAt := time.UnixMilli(time.Now().Add(-time.Hour).UnixMilli())
	resetAt := time.UnixMilli(sampledAt.Add(20 * time.Hour).UnixMilli())
	weekly := quotaHistoryWindow{ID: quotaHistoryWindowSevenDay, PeriodS: quotaHistoryWeekSeconds, Used: 40, ResetAt: resetAt.UnixMilli()}
	fiveHour := quotaHistoryWindow{ID: quotaHistoryWindowFiveHour, PeriodS: quotaHistoryFiveHourSeconds, Used: 10}
	store := newQuotaHistoryStore(dir)
	for _, sample := range []quotaHistorySample{
		{T: sampledAt.UnixMilli(), AuthID: exemptID, Provider: "claude", Src: quotaHistorySourcePoll, Windows: []quotaHistoryWindow{weekly}},
		{T: sampledAt.UnixMilli(), AuthID: limitedID, Provider: "claude", Src: quotaHistorySourcePoll, Windows: []quotaHistoryWindow{fiveHour, weekly}},
	} {
		if errAppend := store.Append(sample); errAppend != nil {
			t.Fatal(errAppend)
		}
	}

	h.StartQuotaHistory()
	t.Cleanup(h.StopQuotaHistory)

	// The first tick runs quotaHistoryStartDelay later; the hints must be there already.
	if got, gotObserved, ok := coreauth.WeeklyQuotaHint(exemptID); !ok || !got.ResetAt.Equal(resetAt) || !gotObserved.Equal(sampledAt) {
		t.Fatalf("weekly hint = %+v, %v, %v; want reset %v observed %v", got, gotObserved, ok, resetAt, sampledAt)
	}
	if session, _, ok := coreauth.SessionQuotaHint(exemptID); !ok || session.Limited {
		t.Fatalf("exempt session hint = %+v, %v; want known exempt", session, ok)
	}
	if session, _, ok := coreauth.SessionQuotaHint(limitedID); !ok || !session.Limited {
		t.Fatalf("limited session hint = %+v, %v; want known limited", session, ok)
	}
	// The routing stats are measured before returning too.
	if _, _, ok := coreauth.RoutingStatsFor(limitedID); !ok {
		t.Fatal("routing stats not measured at start")
	}
}

func TestHandlerQuotaHistoryDoUsesConfigSnapshot(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	h := &Handler{cfg: &config.Config{}}
	req, errRequest := http.NewRequest(http.MethodGet, upstream.URL, nil)
	if errRequest != nil {
		t.Fatal(errRequest)
	}
	req.Header.Set("Authorization", "Bearer token")
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Concurrent config writes must not race the background request.
		h.SetConfig(&config.Config{})
	}()
	status, body, errDo := h.quotaHistoryDo(testQuotaHistoryClaudeAuth(), req)
	wg.Wait()
	if errDo != nil || status != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("status=%d body=%s err=%v", status, body, errDo)
	}
}

// Claude headers carry no Fable window, so Claude is polled every interval even while
// fresh header samples keep arriving.
func TestQuotaHistoryCollector_ClaudePollsDespiteHeaderTraffic(t *testing.T) {
	auth := testQuotaHistoryClaudeAuth()
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	ctx := context.Background()
	for step := 0; step < 30; step++ {
		auth.Quota.ObservedAt = clock.Now()
		auth.Quota.Signals = map[string]string{
			"Anthropic-Ratelimit-Unified-7d-Utilization": "0.4",
			"Anthropic-Ratelimit-Unified-7d-Reset":       "1762000000",
		}
		collector.tick(ctx)
		clock.Advance(time.Minute)
	}
	// One poll on the first tick without a header sample, then one per 10 minutes.
	if got := len(doer.requestsTo(quotaHistoryClaudeUsageURL)); got < 2 {
		t.Fatalf("claude usage polls in 30 min of header traffic = %d, want at least 2", got)
	}
}

func TestQuotaHistoryCollector_EarlyResetRefreshesPlanAndLiftsCooldown(t *testing.T) {
	auth := testQuotaHistoryClaudeAuth()
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	var lifted []string
	collector.resetCooldown = func(_ context.Context, auth *coreauth.Auth) { lifted = append(lifted, auth.ID) }
	ctx := context.Background()
	doer.set(quotaHistoryClaudeProfileURL, fakeQuotaHistoryResponse{status: http.StatusOK, body: `{"account":{"has_claude_max":false,"has_claude_pro":true}}`})
	collector.tick(ctx)

	// Usage that grows is no early reset.
	doer.set(quotaHistoryClaudeUsageURL, fakeQuotaHistoryResponse{status: http.StatusOK, body: `{"five_hour":{"utilization":100,"resets_at":"2026-10-27T15:00:00Z"},"seven_day":{"utilization":54,"resets_at":"2026-11-01T09:00:00Z"}}`})
	clock.Advance(10 * time.Minute)
	collector.tick(ctx)
	if got := len(doer.requestsTo(quotaHistoryClaudeProfileURL)); got != 1 || len(lifted) != 0 {
		t.Fatalf("after growing usage: profile reads = %d, lifted = %v; want 1 and none", got, lifted)
	}

	// Upgraded to Max 5x: both windows start over before their resets.
	doer.set(quotaHistoryClaudeProfileURL, fakeQuotaHistoryResponse{status: http.StatusOK, body: `{"account":{"has_claude_max":true},"organization":{"rate_limit_tier":"default_claude_max_5x"}}`})
	doer.set(quotaHistoryClaudeUsageURL, fakeQuotaHistoryResponse{status: http.StatusOK, body: `{"five_hour":{"utilization":0,"resets_at":null},"seven_day":{"utilization":0,"resets_at":"2026-11-01T09:00:00Z"}}`})
	clock.Advance(10 * time.Minute)
	collector.tick(ctx)
	if got := len(doer.requestsTo(quotaHistoryClaudeProfileURL)); got != 2 {
		t.Fatalf("profile reads after the early reset = %d, want 2", got)
	}
	if len(lifted) != 1 || lifted[0] != auth.ID {
		t.Fatalf("lifted cooldowns = %v, want [%s]", lifted, auth.ID)
	}
	samples := readTestQuotaHistorySamples(t, collector)
	if got := samples[len(samples)-1].Plan; got != "max5" {
		t.Fatalf("plan of the sample after the upgrade = %q, want max5", got)
	}
}

func TestQuotaHistoryCollector_PollRequestSkipsInterval(t *testing.T) {
	auth := testQuotaHistoryClaudeAuth()
	h := &Handler{}
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	registerTestQuotaHistoryCollector(t, h, collector)
	ctx := context.Background()
	collector.tick(ctx)
	clock.Advance(time.Minute)
	collector.tick(ctx)
	if got := len(doer.requestsTo(quotaHistoryClaudeUsageURL)); got != 1 {
		t.Fatalf("usage polls before the request = %d, want 1", got)
	}
	h.RequestQuotaHistoryPoll(auth.ID)
	clock.Advance(time.Minute)
	collector.tick(ctx)
	clock.Advance(time.Minute)
	collector.tick(ctx)
	if got := len(doer.requestsTo(quotaHistoryClaudeUsageURL)); got != 2 {
		t.Fatalf("usage polls after one request = %d, want 2", got)
	}
}

func TestQuotaHistoryResetEarly(t *testing.T) {
	at := time.UnixMilli(1_000_000)
	window := func(id string, used float64, resetAt int64) quotaHistoryWindow {
		return quotaHistoryWindow{ID: id, Used: used, ResetAt: resetAt}
	}
	cases := []struct {
		name              string
		previous, current []quotaHistoryWindow
		want              bool
	}{
		{"weekly drop before reset", []quotaHistoryWindow{window("seven_day", 54, 2_000_000)}, []quotaHistoryWindow{window("seven_day", 0, 2_000_000)}, true},
		{"5-hour drop before reset", []quotaHistoryWindow{window("five_hour", 100, 2_000_000)}, []quotaHistoryWindow{window("five_hour", 0, 0)}, true},
		{"drop after the reset passed", []quotaHistoryWindow{window("five_hour", 100, 900_000)}, []quotaHistoryWindow{window("five_hour", 0, 0)}, false},
		{"source noise", []quotaHistoryWindow{window("seven_day", 48, 2_000_000)}, []quotaHistoryWindow{window("seven_day", 47, 2_000_000)}, false},
		{"fable window only", []quotaHistoryWindow{window("seven_day_fable", 80, 2_000_000)}, []quotaHistoryWindow{window("seven_day_fable", 0, 2_000_000)}, false},
		{"no previous sample", nil, []quotaHistoryWindow{window("seven_day", 0, 2_000_000)}, false},
	}
	for _, tc := range cases {
		if got := quotaHistoryResetEarly(tc.previous, tc.current, at); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHandlerQuotaHistoryResetCooldownLiftsQuotaCooldown(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	next := time.Now().Add(3 * time.Hour)
	auth := testQuotaHistoryClaudeAuth()
	auth.Status = coreauth.StatusError
	auth.Unavailable = true
	auth.NextRetryAfter = next
	auth.Quota = coreauth.QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: next}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register: %v", errRegister)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	listed, _ := manager.GetByID(auth.ID)
	h.quotaHistoryResetCooldown(context.Background(), listed)
	updated, _ := manager.GetByID(auth.ID)
	if views := coreauth.CooldownSnapshotForAuth(updated, time.Now()); len(views) != 0 {
		t.Fatalf("cooldowns after an early reset = %+v, want none", views)
	}
}

const (
	testAntigravityPartialBody = `{"groups":[{"displayName":"Claude and GPT models","buckets":[{"bucketId":"claude-weekly","window":"weekly","remainingFraction":0.1}]}]}`
	testAntigravityGeminiBody  = `{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.42,"resetTime":"2026-11-02T09:00:00Z"},{"bucketId":"gemini-5h","window":"5h","remainingFraction":"0.9","resetTime":"2026-10-27T16:00:00Z"}]}]}`
)

func testQuotaHistoryAntigravityAuth() *coreauth.Auth {
	return &coreauth.Auth{
		ID:       "antigravity-c@x.com.json",
		Provider: "antigravity",
		FileName: "antigravity-c@x.com.json",
		Metadata: map[string]any{
			"type":          "antigravity",
			"access_token":  "ag-token",
			"refresh_token": "ag-refresh",
			"expired":       "2099-01-01T00:00:00Z",
			"email":         "c@x.com",
			"project_id":    "proj-123",
		},
	}
}

func TestQuotaHistoryEligible_Antigravity(t *testing.T) {
	if !quotaHistoryEligible(testQuotaHistoryAntigravityAuth()) {
		t.Fatal("antigravity OAuth credential should be eligible")
	}
	apiKey := &coreauth.Auth{ID: "ag-key", Provider: "antigravity", Attributes: map[string]string{"api_key": "k"}}
	if quotaHistoryEligible(apiKey) {
		t.Fatal("antigravity API-key credential should not be eligible")
	}
	disabled := testQuotaHistoryAntigravityAuth()
	disabled.Disabled = true
	if quotaHistoryEligible(disabled) {
		t.Fatal("disabled antigravity credential should not be eligible")
	}
}

func TestQuotaHistoryCollector_AntigravityUsesOnlyDailyHost(t *testing.T) {
	if len(quotaHistoryAntigravityQuotaURLs) != 1 ||
		quotaHistoryAntigravityQuotaURLs[0] != "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary" {
		t.Fatalf("quotaHistoryAntigravityQuotaURLs = %v, want only daily-cloudcode-pa", quotaHistoryAntigravityQuotaURLs)
	}
	collector, _, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, testQuotaHistoryAntigravityAuth())
	doer.set(quotaHistoryAntigravityQuotaURLs[0], fakeQuotaHistoryResponse{status: http.StatusOK, body: testAntigravityGeminiBody})
	collector.tick(context.Background())

	requests := doer.requestsTo(quotaHistoryAntigravityQuotaURLs[0])
	if len(requests) != 1 {
		t.Fatalf("requests to %s = %d, want 1", quotaHistoryAntigravityQuotaURLs[0], len(requests))
	}
	req := requests[0]
	if req.Method != http.MethodPost || req.Header.Get("Authorization") != "Bearer ag-token" ||
		req.Header.Get("Content-Type") != "application/json" ||
		!strings.HasPrefix(req.Header.Get("User-Agent"), "antigravity/") {
		t.Fatalf("request = %s %v", req.Method, req.Header)
	}
	body, errBody := req.GetBody()
	if errBody != nil {
		t.Fatal(errBody)
	}
	payload, _ := io.ReadAll(body)
	if string(payload) != `{"project":"proj-123"}` {
		t.Fatalf("payload = %s", payload)
	}
	samples := readTestQuotaHistorySamples(t, collector)
	if len(samples) != 1 {
		t.Fatalf("samples = %+v, want 1", samples)
	}
	sample := samples[0]
	if sample.Provider != "antigravity" || sample.Src != "poll" || sample.Plan != "" || sample.Email != "c@x.com" {
		t.Fatalf("sample = %+v", sample)
	}
	want := []quotaHistoryWindow{
		{ID: "five_hour", PeriodS: quotaHistoryFiveHourSeconds, Used: 10, ResetAt: time.Date(2026, 10, 27, 16, 0, 0, 0, time.UTC).UnixMilli()},
		{ID: "seven_day", PeriodS: quotaHistoryWeekSeconds, Used: 58, ResetAt: time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC).UnixMilli()},
	}
	if !reflect.DeepEqual(sample.Windows, want) {
		t.Fatalf("windows = %+v, want %+v", sample.Windows, want)
	}
	accounts := buildQuotaHistoryAccounts(samples)
	if len(accounts) != 1 || accounts[0].Provider != "antigravity" || len(accounts[0].Windows) != 2 {
		t.Fatalf("accounts = %+v", accounts)
	}
}

func TestQuotaHistoryCollector_AntigravityStopsAtFirstGeminiHost(t *testing.T) {
	collector, _, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, testQuotaHistoryAntigravityAuth())
	doer.set(quotaHistoryAntigravityQuotaURLs[0], fakeQuotaHistoryResponse{status: http.StatusOK, body: testAntigravityGeminiBody})
	collector.tick(context.Background())
	if got := doer.total(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
	if samples := readTestQuotaHistorySamples(t, collector); len(samples) != 1 {
		t.Fatalf("samples = %+v", samples)
	}
}

func TestQuotaHistoryCollector_AntigravityFailuresBackOff(t *testing.T) {
	noProject := testQuotaHistoryAntigravityAuth()
	delete(noProject.Metadata, "project_id")
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, noProject)
	collector.tick(context.Background())
	if got := doer.total(); got != 0 {
		t.Fatalf("requests = %d, want 0 without a project", got)
	}
	state := collector.states[noProject.ID]
	if state.failures != 1 || !state.nextPollAt.Equal(clock.Now().Add(10*time.Minute)) {
		t.Fatalf("state = %+v", state)
	}

	// Every host answering without Gemini is a failed poll too.
	partial := testQuotaHistoryAntigravityAuth()
	collector, _, doer = newTestQuotaHistoryCollector(t, 10*time.Minute, partial)
	for _, url := range quotaHistoryAntigravityQuotaURLs {
		doer.set(url, fakeQuotaHistoryResponse{status: http.StatusOK, body: testAntigravityPartialBody})
	}
	collector.tick(context.Background())
	if got := doer.total(); got != len(quotaHistoryAntigravityQuotaURLs) {
		t.Fatalf("requests = %d, want one per host", got)
	}
	if samples := readTestQuotaHistorySamples(t, collector); len(samples) != 0 {
		t.Fatalf("samples = %+v, want none", samples)
	}
	if got := collector.states[partial.ID].failures; got != 1 {
		t.Fatalf("failures = %d, want 1", got)
	}
}

func TestQuotaHistoryCollector_AntigravitySkipsExpiredIdleAuth(t *testing.T) {
	expired := testQuotaHistoryAntigravityAuth()
	expired.Metadata["expired"] = "2020-01-01T00:00:00Z"

	nearExpiry := testQuotaHistoryAntigravityAuth()
	nearExpiry.ID = "antigravity-near-expiry.json"
	nearExpiry.FileName = "antigravity-near-expiry.json"

	noExpiry := testQuotaHistoryAntigravityAuth()
	noExpiry.ID = "antigravity-no-expiry.json"
	noExpiry.FileName = "antigravity-no-expiry.json"
	delete(noExpiry.Metadata, "expired")

	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, expired, nearExpiry, noExpiry)
	nearExpiry.Metadata["expired"] = clock.Now().Add(20 * time.Second).Format(time.RFC3339)

	resolveCalls := 0
	collector.resolveToken = func(_ context.Context, _ *coreauth.Auth) (string, error) {
		resolveCalls++
		return "should-not-refresh", nil
	}

	collector.tick(context.Background())
	if resolveCalls != 0 {
		t.Fatalf("resolveToken calls = %d, want 0 for idle expired/near-expiry/missing-expiry Antigravity auths", resolveCalls)
	}
	if got := doer.total(); got != 0 {
		t.Fatalf("quota requests = %d, want 0 for idle expired/near-expiry/missing-expiry Antigravity auths", got)
	}
}

func TestQuotaHistoryCollector_AntigravityBackgroundPollUsesCachedTokenReadOnly(t *testing.T) {
	// Even with expires_at (instead of expired), background polling must read
	// the cached access_token directly without invoking resolveToken/OAuth refresh.
	auth := testQuotaHistoryAntigravityAuth()
	delete(auth.Metadata, "expired")
	auth.Metadata["expires_at"] = "2099-01-01T00:00:00Z"

	collector, _, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	doer.set(quotaHistoryAntigravityQuotaURLs[0], fakeQuotaHistoryResponse{status: http.StatusOK, body: testAntigravityGeminiBody})

	resolveCalls := 0
	collector.resolveToken = func(_ context.Context, _ *coreauth.Auth) (string, error) {
		resolveCalls++
		return "should-not-be-called", nil
	}

	collector.tick(context.Background())
	if resolveCalls != 0 {
		t.Fatalf("resolveToken calls = %d, want 0 on background Antigravity quota poll", resolveCalls)
	}
	if got := doer.total(); got != 1 {
		t.Fatalf("quota requests = %d, want 1", got)
	}
	if got := doer.requestsTo(quotaHistoryAntigravityQuotaURLs[0])[0].Header.Get("Authorization"); got != "Bearer ag-token" {
		t.Fatalf("Authorization = %q, want Bearer ag-token", got)
	}
}

func TestQuotaHistoryCollector_AntigravitySkipsWhenIdleBetweenPolls(t *testing.T) {
	auth := testQuotaHistoryAntigravityAuth()
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	doer.set(quotaHistoryAntigravityQuotaURLs[0], fakeQuotaHistoryResponse{status: http.StatusOK, body: testAntigravityGeminiBody})

	// Initial baseline sample runs once for a credential with no stored history.
	collector.tick(context.Background())
	if got := doer.total(); got != 1 {
		t.Fatalf("initial baseline requests = %d, want 1", got)
	}

	// Advancing past multiple poll intervals without new Antigravity requests must not poll.
	clock.Advance(30 * time.Minute)
	collector.tick(context.Background())
	if got := doer.total(); got != 1 {
		t.Fatalf("idle requests after 30m = %d, want 1", got)
	}

	// Recording real request activity unblocks the next due poll.
	auth.Success++
	auth.LastInferenceVerifiedAt = clock.Now()
	collector.tick(context.Background())
	if got := doer.total(); got != 2 {
		t.Fatalf("requests after activity = %d, want 2", got)
	}

	// Going idle again suppresses further polls even while the token stays valid.
	clock.Advance(20 * time.Minute)
	collector.tick(context.Background())
	if got := doer.total(); got != 2 {
		t.Fatalf("idle requests after second sample = %d, want 2", got)
	}

	// Local failures without completed inference must not trigger background polling.
	auth.Failed += 3
	clock.Advance(15 * time.Minute)
	collector.tick(context.Background())
	if got := doer.total(); got != 2 {
		t.Fatalf("requests after failures without successful inference = %d, want 2", got)
	}

	// Explicit manual refresh (pollNow) bypasses the idle gate and must also run
	// immediately when triggered inside the active jittered scheduledPollAt window.
	collector.resolveToken = func(context.Context, *coreauth.Auth) (string, error) { return "ag-token", nil }
	h := &Handler{}
	registerTestQuotaHistoryCollector(t, h, collector)
	h.RequestQuotaHistoryPoll(auth.ID)
	collector.tick(context.Background())
	if got := doer.total(); got != 3 {
		t.Fatalf("requests after first manual poll = %d, want 3", got)
	}
	clock.Advance(1 * time.Minute)
	if !clock.Now().Before(collector.states[auth.ID].scheduledPollAt) {
		t.Fatalf("expected clock %v to be before scheduledPollAt %v", clock.Now(), collector.states[auth.ID].scheduledPollAt)
	}
	h.RequestQuotaHistoryPoll(auth.ID)
	collector.tick(context.Background())
	if got := doer.total(); got != 4 {
		t.Fatalf("requests after manual poll inside active scheduled window = %d, want 4", got)
	}

	// Restoring persisted history on a fresh collector (restart) must stay quiet until new activity.
	restarted := newQuotaHistoryCollector(nil, collector.store, 10*time.Minute)
	restarted.nowFunc = clock.Now
	restarted.jitterFunc = nil
	restarted.listAuths = func() []*coreauth.Auth { return []*coreauth.Auth{auth} }
	restarted.do = doer.Do
	auth.Success = 0
	auth.Failed = 0
	auth.LastInferenceVerifiedAt = time.Time{}
	restarted.tick(context.Background())
	if got := doer.total(); got != 4 {
		t.Fatalf("post-restart idle requests = %d, want 4", got)
	}

	// Manual refresh (pollNow) still bypasses the idle activity gate after restart.
	restarted.resolveToken = func(context.Context, *coreauth.Auth) (string, error) { return "ag-token", nil }
	restarted.pollRequests = map[string]bool{auth.ID: true}
	restarted.tick(context.Background())
	if got := doer.total(); got != 5 {
		t.Fatalf("requests after explicit poll request = %d, want 5", got)
	}
}

func TestQuotaHistoryCollector_AntigravityFailedBaselineDoesNotRetryWhileIdle(t *testing.T) {
	auth := testQuotaHistoryAntigravityAuth()
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	for _, url := range quotaHistoryAntigravityQuotaURLs {
		doer.set(url, fakeQuotaHistoryResponse{status: http.StatusOK, body: testAntigravityPartialBody})
	}

	// First tick attempts the one-time baseline and fails across both hosts.
	collector.tick(context.Background())
	if got := doer.total(); got != len(quotaHistoryAntigravityQuotaURLs) {
		t.Fatalf("initial baseline attempt requests = %d, want %d", got, len(quotaHistoryAntigravityQuotaURLs))
	}

	// After failure backoff expires, an idle credential must not retry.
	doer.set(quotaHistoryAntigravityQuotaURLs[0], fakeQuotaHistoryResponse{status: http.StatusOK, body: testAntigravityGeminiBody})
	clock.Advance(30 * time.Minute)
	collector.tick(context.Background())
	if got := doer.total(); got != len(quotaHistoryAntigravityQuotaURLs) {
		t.Fatalf("requests after failed baseline while idle = %d, want %d", got, len(quotaHistoryAntigravityQuotaURLs))
	}

	// Once real inference succeeds, polling unblocks.
	auth.Success++
	collector.tick(context.Background())
	if got := doer.total(); got != len(quotaHistoryAntigravityQuotaURLs)+1 {
		t.Fatalf("requests after inference activity = %d, want %d", got, len(quotaHistoryAntigravityQuotaURLs)+1)
	}
}

func TestQuotaHistoryCollector_AntigravityRetainedHistoryOlderThanLookbackSkipsBaselineOnRestart(t *testing.T) {
	auth := testQuotaHistoryAntigravityAuth()
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	doer.set(quotaHistoryAntigravityQuotaURLs[0], fakeQuotaHistoryResponse{status: http.StatusOK, body: testAntigravityGeminiBody})

	// Write a retained sample 10 days ago (older than 7d state lookback, within 35d retention).
	tenDaysAgo := clock.Now().Add(-10 * 24 * time.Hour)
	if errAppend := collector.store.Append(quotaHistorySample{
		T:        tenDaysAgo.UnixMilli(),
		AuthID:   auth.ID,
		Provider: "antigravity",
		Src:      quotaHistorySourcePoll,
		Windows:  []quotaHistoryWindow{{ID: "seven_day", PeriodS: quotaHistoryWeekSeconds, Used: 20}},
	}); errAppend != nil {
		t.Fatalf("Append: %v", errAppend)
	}

	// Startup tick must detect the retained sample and skip the idle baseline poll.
	collector.tick(context.Background())
	if got := doer.total(); got != 0 {
		t.Fatalf("requests for idle credential with 3-day-old retained history = %d, want 0", got)
	}

	// Subsequent idle ticks stay quiet too.
	clock.Advance(20 * time.Minute)
	collector.tick(context.Background())
	if got := doer.total(); got != 0 {
		t.Fatalf("subsequent idle requests = %d, want 0", got)
	}

	// Real inference unblocks polling.
	auth.Success++
	collector.tick(context.Background())
	if got := doer.total(); got != 1 {
		t.Fatalf("requests after inference activity = %d, want 1", got)
	}
}

func TestQuotaHistoryCollector_AntigravityJitteredPollInterval(t *testing.T) {
	if got := quotaHistoryDefaultJitter(0); got != 0 {
		t.Fatalf("quotaHistoryDefaultJitter(0) = %v, want 0", got)
	}
	base := 10 * time.Minute
	maxJitter := base / 5
	for i := range 64 {
		j := quotaHistoryDefaultJitter(base)
		if j < -maxJitter || j > maxJitter {
			t.Fatalf("sample %d: quotaHistoryDefaultJitter(%v) = %v, want within [%v, %v]", i, base, j, -maxJitter, maxJitter)
		}
	}

	auth := testQuotaHistoryAntigravityAuth()
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	doer.set(quotaHistoryAntigravityQuotaURLs[0], fakeQuotaHistoryResponse{status: http.StatusOK, body: testAntigravityGeminiBody})

	// Negative jitter (-2m on 10m -> 8m): next poll is allowed at +8m once active.
	collector.jitterFunc = func(time.Duration) time.Duration { return -2 * time.Minute }
	collector.tick(context.Background())
	if got := doer.total(); got != 1 {
		t.Fatalf("initial requests = %d, want 1", got)
	}
	auth.Success++
	clock.Advance(7 * time.Minute)
	collector.tick(context.Background())
	if got := doer.total(); got != 1 {
		t.Fatalf("requests at +7m (before -2m jittered 8m) = %d, want 1", got)
	}
	clock.Advance(1 * time.Minute)
	// Switch to extreme positive jitter (+10m, must clamp to +2m -> 12m) for the following cycle.
	collector.jitterFunc = func(time.Duration) time.Duration { return 10 * time.Minute }
	collector.tick(context.Background())
	if got := doer.total(); got != 2 {
		t.Fatalf("requests at +8m = %d, want 2", got)
	}

	auth.Success++
	clock.Advance(11 * time.Minute)
	collector.tick(context.Background())
	if got := doer.total(); got != 2 {
		t.Fatalf("requests at +11m (before clamped +2m jittered 12m) = %d, want 2", got)
	}
	clock.Advance(1 * time.Minute)
	collector.tick(context.Background())
	if got := doer.total(); got != 3 {
		t.Fatalf("requests at +12m = %d, want 3", got)
	}
}

func TestAntigravityQuotaHistoryTransportDisablesHTTP2(t *testing.T) {
	base := &http.Transport{ForceAttemptHTTP2: true}
	wrapped, ok := antigravityQuotaHistoryTransport(base).(*http.Transport)
	if !ok || wrapped == nil {
		t.Fatalf("expected *http.Transport, got %T", wrapped)
	}
	if wrapped.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 = true, want false")
	}
	if wrapped.TLSNextProto == nil || len(wrapped.TLSNextProto) != 0 {
		t.Fatalf("TLSNextProto = %#v, want empty non-nil map", wrapped.TLSNextProto)
	}
	if wrapped.TLSClientConfig == nil || !slices.Equal(wrapped.TLSClientConfig.NextProtos, []string{"http/1.1"}) {
		t.Fatalf("TLSClientConfig.NextProtos = %#v, want [http/1.1]", wrapped.TLSClientConfig)
	}
}

type testAntigravityRefreshExecutor struct {
	mu           sync.Mutex
	refreshedIDs []string
}

func (e *testAntigravityRefreshExecutor) Identifier() string { return "antigravity" }
func (e *testAntigravityRefreshExecutor) Execute(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}
func (e *testAntigravityRefreshExecutor) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("not implemented")
}
func (e *testAntigravityRefreshExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}
func (e *testAntigravityRefreshExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}
func (e *testAntigravityRefreshExecutor) Refresh(_ context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
	e.mu.Lock()
	e.refreshedIDs = append(e.refreshedIDs, a.ID)
	e.mu.Unlock()
	cloned := a.Clone()
	cloned.Metadata["access_token"] = "refreshed-ag-token"
	cloned.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	return cloned, nil
}

func setTestQuotaCooldown(auth *coreauth.Auth, until time.Time) {
	auth.Status = coreauth.StatusError
	auth.Unavailable = true
	auth.NextRetryAfter = until
	auth.Quota = coreauth.QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: until}
}

func newTestAntigravitySingleAccountSetup(t *testing.T, now, newReset time.Time, auths ...*coreauth.Auth) (*coreauth.Manager, *testAntigravityRefreshExecutor, *quotaHistoryCollector, *fakeQuotaHistoryClock, *fakeQuotaHistoryDoer) {
	t.Helper()
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	cfg := &config.Config{AuthDir: t.TempDir()}
	cfg.Antigravity.SingleAccount = true
	manager.SetConfig(cfg)
	exec := &testAntigravityRefreshExecutor{}
	manager.RegisterExecutor(exec)
	for _, a := range auths {
		if _, err := manager.Register(context.Background(), a); err != nil {
			t.Fatalf("Register(%s): %v", a.ID, err)
		}
	}
	h := NewHandlerWithoutConfigFilePath(cfg, manager)
	collector := newQuotaHistoryCollector(h, newQuotaHistoryStore(t.TempDir()), 10*time.Minute)
	clock := &fakeQuotaHistoryClock{now: now}
	collector.nowFunc = clock.Now
	collector.jitterFunc = func(time.Duration) time.Duration { return 0 }
	collector.resets = nil
	doer := &fakeQuotaHistoryDoer{responses: map[string]fakeQuotaHistoryResponse{
		quotaHistoryAntigravityQuotaURLs[0]: {
			status: http.StatusOK,
			body:   `{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":1.0,"resetTime":"` + newReset.Format(time.RFC3339) + `"}]}]}`,
		},
	}}
	collector.do = doer.Do
	return manager, exec, collector, clock, doer
}

func TestQuotaHistoryCollector_AntigravitySingleAccountEarlyResetPropagatesPoolWide(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	oldReset, newReset := now.Add(48*time.Hour), now.Add(7*24*time.Hour)

	authA := testQuotaHistoryAntigravityAuth()
	authA.ID, authA.FileName = "ag-early-a.json", "ag-early-a.json"
	authB := testQuotaHistoryAntigravityAuth()
	authB.ID, authB.FileName = "ag-early-b.json", "ag-early-b.json"
	setTestQuotaCooldown(authB, now.Add(5*time.Hour))
	claude := testQuotaHistoryClaudeAuth()
	claude.ID, claude.FileName = "claude-early-untouched.json", "claude-early-untouched.json"
	setTestQuotaCooldown(claude, now.Add(3*time.Hour))

	manager, _, collector, _, doer := newTestAntigravitySingleAccountSetup(t, now, newReset, authA, authB, claude)
	model := "gemini-early-reset-test"
	registry.GetGlobalRegistry().RegisterClient(authA.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authA.ID) })

	// Warm A as the active account so AntigravityQuotaPollAllowed permits only A.
	if _, err := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("Execute(A): %v", err)
	}
	coreauth.SetWeeklyQuotaHint(authB.ID, coreauth.WeeklyQuota{ResetAt: oldReset, UsedPercent: 100}, now)
	coreauth.SetWeeklyQuotaHint(claude.ID, coreauth.WeeklyQuota{ResetAt: oldReset, UsedPercent: 100}, now)

	collector.states[authA.ID] = &quotaHistoryAuthState{
		lastSample: now.Add(-15 * time.Minute),
		windows:    []quotaHistoryWindow{{ID: quotaHistoryWindowSevenDay, Used: 62, ResetAt: oldReset.UnixMilli()}},
	}
	collector.states[authB.ID] = &quotaHistoryAuthState{
		lastSample: now.Add(-15 * time.Minute),
		windows:    []quotaHistoryWindow{{ID: quotaHistoryWindowSevenDay, Used: 100, ResetAt: oldReset.UnixMilli()}},
	}
	collector.states[claude.ID] = &quotaHistoryAuthState{
		lastSample:    now,
		lastPoll:      now,
		planCheckedAt: now,
		windows:       []quotaHistoryWindow{{ID: quotaHistoryWindowSevenDay, Used: 100, ResetAt: oldReset.UnixMilli()}},
	}

	collector.tick(context.Background())

	if got := len(doer.requestsTo(quotaHistoryAntigravityQuotaURLs[0])); got != 1 {
		t.Fatalf("antigravity quota requests = %d, want 1 (active account only)", got)
	}
	if updatedB, _ := manager.GetByID(authB.ID); len(coreauth.CooldownSnapshotForAuth(updatedB, now)) != 0 {
		t.Fatalf("authB cooldowns = %+v, want none after early reset", coreauth.CooldownSnapshotForAuth(updatedB, now))
	}
	if _, _, ok := coreauth.WeeklyQuotaHint(authB.ID); ok {
		t.Fatal("authB weekly hint still present after early reset")
	}
	if len(collector.states[authB.ID].windows) != 0 {
		t.Fatalf("authB cached windows = %+v, want cleared", collector.states[authB.ID].windows)
	}
	if hintA, _, ok := coreauth.WeeklyQuotaHint(authA.ID); !ok || hintA.UsedPercent != 0 || !hintA.ResetAt.Equal(newReset) {
		t.Fatalf("authA weekly hint = (%+v, %v), want 0%% reset at %v", hintA, ok, newReset)
	}
	if updatedClaude, _ := manager.GetByID(claude.ID); len(coreauth.CooldownSnapshotForAuth(updatedClaude, now)) == 0 {
		t.Fatal("claude cooldown was lifted by Antigravity early reset")
	}
	if len(collector.states[claude.ID].windows) == 0 {
		t.Fatal("claude cached windows were cleared by Antigravity early reset")
	}
}

func TestQuotaHistoryCollector_AntigravityRechecksRateLimitedActiveAccountAndRefreshesExpiredToken(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	oldReset, newReset := now.Add(48*time.Hour), now.Add(7*24*time.Hour)

	authA := testQuotaHistoryAntigravityAuth()
	authA.ID, authA.FileName = "ag-recheck-a.json", "ag-recheck-a.json"
	authA.Metadata["expired"] = now.Add(time.Hour).Format(time.RFC3339)

	authB := testQuotaHistoryAntigravityAuth()
	authB.ID, authB.FileName = "ag-recheck-b.json", "ag-recheck-b.json"
	setTestQuotaCooldown(authB, now.Add(5*time.Hour))
	authB.Metadata["expired"] = now.Add(-time.Hour).Format(time.RFC3339)

	manager, exec, collector, clock, doer := newTestAntigravitySingleAccountSetup(t, now, newReset, authA, authB)
	model := "gemini-recheck-test"
	registry.GetGlobalRegistry().RegisterClient(authA.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
	registry.GetGlobalRegistry().RegisterClient(authB.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(authA.ID)
		registry.GetGlobalRegistry().UnregisterClient(authB.ID)
	})

	// Warm A as active, then put A in a long quota cooldown with an expired token.
	if _, err := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("initial Execute: %v", err)
	}
	storedA, _ := manager.GetByID(authA.ID)
	setTestQuotaCooldown(storedA, now.Add(5*time.Hour))
	storedA.Metadata["expired"] = now.Add(-time.Hour).Format(time.RFC3339)
	if _, err := manager.Update(context.Background(), storedA); err != nil {
		t.Fatalf("Update(A): %v", err)
	}
	// Locally refused request records lastRequest so recheck becomes eligible.
	if _, err := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); err == nil {
		t.Fatal("expected cooldown error on rate-limited A")
	}

	curA, _ := manager.GetByID(authA.ID)
	collector.states[authA.ID] = &quotaHistoryAuthState{
		lastSample:        now.Add(-5 * time.Minute),
		scheduledPollAt:   now.Add(5 * time.Minute),
		lastActivityCount: curA.Success,
		lastInferenceAt:   curA.LastInferenceVerifiedAt,
		windows:           []quotaHistoryWindow{{ID: quotaHistoryWindowSevenDay, Used: 100, ResetAt: oldReset.UnixMilli()}},
	}
	collector.states[authB.ID] = &quotaHistoryAuthState{
		lastSample: now.Add(-15 * time.Minute),
		windows:    []quotaHistoryWindow{{ID: quotaHistoryWindowSevenDay, Used: 100, ResetAt: oldReset.UnixMilli()}},
	}

	// Before scheduledPollAt: must not refresh or poll.
	collector.tick(context.Background())
	if doer.total() != 0 || len(exec.refreshedIDs) != 0 {
		t.Fatalf("before scheduledPollAt: requests=%d, refreshed=%v; want 0, []", doer.total(), exec.refreshedIDs)
	}

	// At scheduledPollAt: refresh A through manager, poll A, detect early reset, lift cooldowns.
	clock.Advance(5 * time.Minute)
	collector.tick(context.Background())
	reqs := doer.requestsTo(quotaHistoryAntigravityQuotaURLs[0])
	if len(reqs) != 1 || reqs[0].Header.Get("Authorization") != "Bearer refreshed-ag-token" {
		t.Fatalf("antigravity requests = %d (auth=%q), want 1 with refreshed token", len(reqs), func() string {
			if len(reqs) == 0 {
				return ""
			}
			return reqs[0].Header.Get("Authorization")
		}())
	}
	if len(exec.refreshedIDs) != 1 || exec.refreshedIDs[0] != authA.ID {
		t.Fatalf("refreshedIDs = %v, want [%s] (never inactive B)", exec.refreshedIDs, authA.ID)
	}
	if updatedA, _ := manager.GetByID(authA.ID); len(coreauth.CooldownSnapshotForAuth(updatedA, now)) != 0 {
		t.Fatalf("authA cooldowns = %+v, want none after early reset recheck", coreauth.CooldownSnapshotForAuth(updatedA, now))
	}
	if updatedB, _ := manager.GetByID(authB.ID); len(coreauth.CooldownSnapshotForAuth(updatedB, now)) != 0 {
		t.Fatalf("authB cooldowns = %+v, want none after pool-wide early reset", coreauth.CooldownSnapshotForAuth(updatedB, now))
	}
}

func TestAntigravityAPICallUserAgent(t *testing.T) {
	antigravity := &coreauth.Auth{Provider: "antigravity"}
	for _, tc := range []struct {
		name   string
		auth   *coreauth.Auth
		rawURL string
		want   string
		ok     bool
	}{
		{"cloud code quota", antigravity, "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary", misc.AntigravityUserAgent(), true},
		{"userinfo uses Go default", antigravity, "https://www.googleapis.com/oauth2/v2/userinfo", "", true},
		{"other provider untouched", &coreauth.Auth{Provider: "claude"}, "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist", "", false},
		{"non-Google host untouched", antigravity, "https://example.com/x", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, _ := url.Parse(tc.rawURL)
			got, ok := antigravityAPICallUserAgent(tc.auth, u)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("antigravityAPICallUserAgent() = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestQuotaHistoryCollector_AntigravityLearnsTelemetrySetting(t *testing.T) {
	auth := testQuotaHistoryAntigravityAuth()
	auth.ID = "antigravity-telemetry-test"
	t.Cleanup(func() { misc.SetAntigravityTelemetryEnabled(auth.ID, false) })
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	doer.set(quotaHistoryAntigravityQuotaURLs[0], fakeQuotaHistoryResponse{status: http.StatusOK, body: testAntigravityGeminiBody})
	doer.set(quotaHistoryAntigravityUserInfoURL, fakeQuotaHistoryResponse{status: http.StatusOK, body: `{"userSettings":{"telemetryEnabled":true}}`})
	optedOut := strings.Contains(misc.AntigravityUserAgentForAuth(auth.ID), "datacollection_opt_in=false")
	if !optedOut {
		t.Fatalf("unknown account must default to the opt-out User-Agent")
	}

	collector.tick(context.Background())
	if got := len(doer.requestsTo(quotaHistoryAntigravityUserInfoURL)); got != 1 {
		t.Fatalf("fetchUserInfo requests = %d, want 1", got)
	}
	if ua := misc.AntigravityUserAgentForAuth(auth.ID); strings.Contains(ua, "datacollection_opt_in") {
		t.Fatalf("User-Agent for a telemetry-enabled account = %q, want no opt-out field", ua)
	}

	// A later poll within the refresh window does not reread the setting.
	collector.pollRequestsMu.Lock()
	collector.pollRequests = map[string]bool{auth.ID: true}
	collector.pollRequestsMu.Unlock()
	clock.Advance(time.Hour)
	collector.tick(context.Background())
	if got := len(doer.requestsTo(quotaHistoryAntigravityUserInfoURL)); got != 1 {
		t.Fatalf("fetchUserInfo requests after 1h = %d, want 1", got)
	}
}

func TestIsAntigravityQuotaSummaryRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		rawURL string
		want   bool
	}{
		{"daily quota summary", http.MethodPost, "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary", true},
		{"daily quota summary with trailing slash", http.MethodPost, "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary/", true},
		{"legacy cloudcode host rejected", http.MethodPost, "https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary", false},
		{"sandbox host rejected", http.MethodPost, "https://daily-cloudcode-pa.sandbox.googleapis.com/v1internal:retrieveUserQuotaSummary", false},
		{"GET rejected", http.MethodGet, "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary", false},
		{"other endpoint rejected", http.MethodPost, "https://daily-cloudcode-pa.googleapis.com/v1internal:fetchUserInfo", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, _ := url.Parse(tc.rawURL)
			if got := isAntigravityQuotaSummaryRead(tc.method, u); got != tc.want {
				t.Fatalf("isAntigravityQuotaSummaryRead(%q, %q) = %v, want %v", tc.method, tc.rawURL, got, tc.want)
			}
		})
	}
}

func TestRecordAntigravityAPICallQuota(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	oldReset, newReset := now.Add(48*time.Hour), now.Add(7*24*time.Hour)

	authA := testQuotaHistoryAntigravityAuth()
	authA.ID, authA.FileName = "ag-manual-a.json", "ag-manual-a.json"
	authB := testQuotaHistoryAntigravityAuth()
	authB.ID, authB.FileName = "ag-manual-b.json", "ag-manual-b.json"
	setTestQuotaCooldown(authB, now.Add(5*time.Hour))

	manager, _, collector, _, doer := newTestAntigravitySingleAccountSetup(t, now, newReset, authA, authB)
	h := &Handler{authManager: manager}
	quotaHistoryCollectors.Lock()
	quotaHistoryCollectors.byHandler[h] = collector
	quotaHistoryCollectors.Unlock()
	t.Cleanup(func() {
		quotaHistoryCollectors.Lock()
		delete(quotaHistoryCollectors.byHandler, h)
		quotaHistoryCollectors.Unlock()
	})

	// StartQuotaHistory restores state on startup before serving requests.
	collector.restoreState(now)

	// Seed authA as having been exhausted earlier so the manual 100% read triggers early-reset propagation.
	collector.states[authA.ID] = &quotaHistoryAuthState{
		lastSample: now.Add(-15 * time.Minute),
		windows:    []quotaHistoryWindow{{ID: quotaHistoryWindowSevenDay, Used: 100, ResetAt: oldReset.UnixMilli()}},
	}
	collector.states[authB.ID] = &quotaHistoryAuthState{
		lastSample: now.Add(-15 * time.Minute),
		windows:    []quotaHistoryWindow{{ID: quotaHistoryWindowSevenDay, Used: 100, ResetAt: oldReset.UnixMilli()}},
	}
	coreauth.SetWeeklyQuotaHint(authB.ID, coreauth.WeeklyQuota{ResetAt: oldReset, UsedPercent: 100}, now)

	// Partial Claude/GPT-only summary must be ignored.
	h.RecordAntigravityAPICallQuota(authA, []byte(`{"groups":[{"displayName":"Claude and GPT models","buckets":[{"bucketId":"claude-weekly","window":"weekly","remainingFraction":1.0}]}]}`))
	if samples, errRead := collector.store.Read(now.Add(-time.Hour), now.Add(time.Hour)); errRead != nil || len(samples) != 0 {
		t.Fatalf("partial summary recorded samples = %d (err=%v), want 0", len(samples), errRead)
	}

	// Real Gemini summary is persisted immediately with routing hints and zero extra upstream calls.
	body := `{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.75,"resetTime":"` + now.Add(3*time.Hour).Format(time.RFC3339) + `"},{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":1.0,"resetTime":"` + newReset.Format(time.RFC3339) + `"}]}]}`
	h.RecordAntigravityAPICallQuota(authA, []byte(body))

	samples, errRead := collector.store.Read(now.Add(-time.Hour), now.Add(time.Hour))
	if errRead != nil {
		t.Fatalf("store.Read: %v", errRead)
	}
	if len(samples) != 1 || samples[0].AuthID != authA.ID || samples[0].Src != quotaHistorySourcePoll || len(samples[0].Windows) != 2 {
		t.Fatalf("recorded samples = %+v, want 1 sample with 2 windows for %s", samples, authA.ID)
	}
	if hint, _, ok := coreauth.WeeklyQuotaHint(authA.ID); !ok || hint.UsedPercent != 0 || !hint.ResetAt.Equal(newReset) {
		t.Fatalf("authA weekly hint immediately after manual read = (%+v, %v), want 0%% at %v", hint, ok, newReset)
	}
	if doer.total() != 0 {
		t.Fatalf("upstream requests = %d, want 0 (must record passively)", doer.total())
	}

	// Next tick reconciles collector state without polling and propagates the early reset while preserving authA's hint.
	collector.tick(context.Background())
	if doer.total() != 0 {
		t.Fatalf("upstream requests after tick = %d, want 0", doer.total())
	}
	if !collector.states[authA.ID].baselineAttempted || !collector.states[authA.ID].lastSample.Equal(now) {
		t.Fatalf("authA state after tick = %+v, want baselineAttempted=true and lastSample=%v", collector.states[authA.ID], now)
	}
	if updatedB, _ := manager.GetByID(authB.ID); len(coreauth.CooldownSnapshotForAuth(updatedB, now)) != 0 {
		t.Fatalf("authB cooldowns = %+v, want cleared after early reset", coreauth.CooldownSnapshotForAuth(updatedB, now))
	}
	if hint, _, ok := coreauth.WeeklyQuotaHint(authA.ID); !ok || hint.UsedPercent != 0 || !hint.ResetAt.Equal(newReset) {
		t.Fatalf("authA weekly hint after tick = (%+v, %v), want preserved 0%% at %v", hint, ok, newReset)
	}
}

func TestApplyManualSample_RejectsStaleAndAdvancesSchedule(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	futureReset := now.Add(48 * time.Hour)

	authA := testQuotaHistoryAntigravityAuth()
	authA.ID, authA.FileName = "ag-manual-sched-a.json", "ag-manual-sched-a.json"
	authA.Success = 5
	authA.LastInferenceVerifiedAt = now.Add(-time.Minute)
	authB := testQuotaHistoryAntigravityAuth()
	authB.ID, authB.FileName = "ag-manual-sched-b.json", "ag-manual-sched-b.json"
	setTestQuotaCooldown(authB, now.Add(5*time.Hour))

	manager, _, collector, _, doer := newTestAntigravitySingleAccountSetup(t, now, futureReset, authA, authB)
	collector.restoreState(now)

	// Stale manual observation (older than lastSample with lower usage) must NOT trigger an early reset.
	collector.states[authA.ID] = &quotaHistoryAuthState{
		lastSample:      now,
		windows:         []quotaHistoryWindow{{ID: quotaHistoryWindowSevenDay, Used: 50, ResetAt: futureReset.UnixMilli()}},
		scheduledPollAt: now.Add(-time.Minute),
	}
	collector.states[authB.ID] = &quotaHistoryAuthState{
		lastSample:        now,
		baselineAttempted: true,
	}
	collector.pollRequestsMu.Lock()
	collector.manualSamples = map[string]quotaHistoryManualSample{
		authA.ID: {
			at:      now.Add(-5 * time.Minute),
			windows: []quotaHistoryWindow{{ID: quotaHistoryWindowSevenDay, Used: 20, ResetAt: futureReset.UnixMilli()}},
		},
	}
	collector.pollRequestsMu.Unlock()

	collector.applyManualSample(context.Background(), authA, "antigravity", collector.states[authA.ID], func() quotaHistoryManualSample {
		s, _ := collector.takeManualSample(authA.ID)
		return s
	}())
	if updatedB, _ := manager.GetByID(authB.ID); len(coreauth.CooldownSnapshotForAuth(updatedB, now)) == 0 {
		t.Fatal("stale manual sample wrongly lifted authB cooldown")
	}
	if collector.states[authA.ID].windows[0].Used != 50 {
		t.Fatalf("stale manual sample overwrote usage to %v, want 50", collector.states[authA.ID].windows[0].Used)
	}

	// Fresh manual sample on an active account with due scheduledPollAt + activity advances the schedule so tick does not repoll.
	collector.states[authA.ID].lastSample = now.Add(-15 * time.Minute)
	collector.states[authA.ID].scheduledPollAt = now.Add(-time.Minute)
	collector.states[authA.ID].lastActivityCount = 1
	collector.pollRequestsMu.Lock()
	collector.manualSamples = map[string]quotaHistoryManualSample{
		authA.ID: {
			at:      now,
			windows: []quotaHistoryWindow{{ID: quotaHistoryWindowSevenDay, Used: 55, ResetAt: futureReset.UnixMilli()}},
		},
	}
	collector.pollRequestsMu.Unlock()

	collector.tick(context.Background())
	if doer.total() != 0 {
		t.Fatalf("upstream requests after fresh manual sample = %d, want 0", doer.total())
	}
	if !collector.states[authA.ID].scheduledPollAt.After(now) {
		t.Fatalf("scheduledPollAt = %v, want advanced past %v", collector.states[authA.ID].scheduledPollAt, now)
	}
	if collector.states[authA.ID].lastActivityCount != authA.Success {
		t.Fatalf("lastActivityCount = %d, want %d", collector.states[authA.ID].lastActivityCount, authA.Success)
	}
}

func TestQuotaHistoryCollector_RestoresWeeklyAndSessionHintsOlderThan48Hours(t *testing.T) {
	auth := testQuotaHistoryAntigravityAuth()
	auth.ID = "antigravity-idle-restore-7d.json"
	collector, clock, _ := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)

	fourDaysAgo := clock.Now().Add(-4 * 24 * time.Hour)
	weeklyReset := clock.Now().Add(3 * 24 * time.Hour).Truncate(time.Second)
	sessionReset := fourDaysAgo.Add(5 * time.Hour).Truncate(time.Second)
	if errAppend := collector.store.Append(quotaHistorySample{
		T:        fourDaysAgo.UnixMilli(),
		AuthID:   auth.ID,
		Provider: "antigravity",
		Src:      quotaHistorySourcePoll,
		Windows: []quotaHistoryWindow{
			{ID: quotaHistoryWindowSevenDay, PeriodS: quotaHistoryWeekSeconds, Used: 15, ResetAt: weeklyReset.UnixMilli()},
			{ID: quotaHistoryWindowFiveHour, PeriodS: quotaHistoryFiveHourSeconds, Used: 25, ResetAt: sessionReset.UnixMilli()},
		},
	}); errAppend != nil {
		t.Fatalf("Append: %v", errAppend)
	}

	if restored := collector.restoreState(clock.Now()); restored != 1 {
		t.Fatalf("restoreState() = %d, want 1", restored)
	}
	deadline, limited := coreauth.WeeklyResetRouting(auth, clock.Now())
	if !limited {
		t.Fatal("WeeklyResetRouting limited = false, want true from 4-day-old 5h window")
	}
	if !deadline.Equal(weeklyReset) {
		t.Fatalf("WeeklyResetRouting deadline = %v, want %v", deadline, weeklyReset)
	}
}
