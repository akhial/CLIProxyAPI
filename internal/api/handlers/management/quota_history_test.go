package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func registerTestQuotaHistoryCollector(t *testing.T, h *Handler, collector *quotaHistoryCollector) {
	t.Helper()
	quotaHistoryCollectors.Lock()
	quotaHistoryCollectors.byHandler[h] = collector
	quotaHistoryCollectors.Unlock()
	t.Cleanup(func() {
		quotaHistoryCollectors.Lock()
		delete(quotaHistoryCollectors.byHandler, h)
		quotaHistoryCollectors.Unlock()
	})
}

func serveTestQuotaHistory(t *testing.T, h *Handler, query string) (int, map[string]any) {
	t.Helper()
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/quota/history?"+query, nil)
	h.GetQuotaHistory(ctx)
	var body map[string]any
	if errDecode := json.Unmarshal(recorder.Body.Bytes(), &body); errDecode != nil {
		t.Fatalf("decode %s: %v", recorder.Body.String(), errDecode)
	}
	return recorder.Code, body
}

func TestGetQuotaHistory_DisabledShape(t *testing.T) {
	status, body := serveTestQuotaHistory(t, &Handler{}, "")
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if body["enabled"] != false || body["poll_interval_seconds"] != float64(0) {
		t.Fatalf("body = %v", body)
	}
	if accounts, ok := body["accounts"].([]any); !ok || len(accounts) != 0 {
		t.Fatalf("accounts = %#v, want an empty array", body["accounts"])
	}
	if now, ok := body["now"].(float64); !ok || now <= 0 {
		t.Fatalf("now = %v", body["now"])
	}
}

func TestGetQuotaHistory_RejectsBadParams(t *testing.T) {
	for _, query := range []string{"from=abc", "to=1.5", "to=-1", "to=0", "from=-5", "from=2000&to=1000"} {
		status, body := serveTestQuotaHistory(t, &Handler{}, query)
		if status != http.StatusBadRequest || body["error"] == nil {
			t.Errorf("%s: status = %d body = %v, want 400 with error", query, status, body)
		}
	}
}

func TestParseQuotaHistoryRange(t *testing.T) {
	now := time.UnixMilli(10_000_000_000)
	day := (24 * time.Hour).Milliseconds()
	tests := []struct {
		from, to         string
		wantFrom, wantTo int64
	}{
		{"", "", now.UnixMilli() - 14*day, now.UnixMilli()},
		{"", "9000000000", 9000000000 - 14*day, 9000000000},
		{"5", "", 10_000_000_000 - 45*day, now.UnixMilli()},
		{"9999999000", "", 9999999000, now.UnixMilli()},
		{"100", "100", 100, 100},
		{"", "1000", 0, 1000},
	}
	for _, tc := range tests {
		from, to, errRange := parseQuotaHistoryRange(tc.from, tc.to, now)
		if errRange != nil || from != tc.wantFrom || to != tc.wantTo {
			t.Errorf("from=%q to=%q: got %d..%d (%v), want %d..%d", tc.from, tc.to, from, to, errRange, tc.wantFrom, tc.wantTo)
		}
	}
}

func TestGetQuotaHistory_ResponseShape(t *testing.T) {
	clock := &fakeQuotaHistoryClock{now: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)}
	collector := newQuotaHistoryCollector(nil, newQuotaHistoryStore(t.TempDir()), 10*time.Minute)
	collector.nowFunc = clock.Now
	h := &Handler{}
	registerTestQuotaHistoryCollector(t, h, collector)

	now := clock.Now()
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	for _, sample := range []quotaHistorySample{
		// Outside the default 14-day range.
		{T: ms(-15 * 24 * time.Hour), AuthID: "claude-a", Provider: "claude", Plan: "free", Windows: []quotaHistoryWindow{{ID: "seven_day", PeriodS: 604800, Used: 99}}},
		{T: ms(-2 * time.Hour), AuthID: "claude-a", AuthIndex: "idx-old", FileName: "claude-a.json", Provider: "claude", Label: "old", Email: "a@x.com", Plan: "pro", Src: "poll",
			Windows: []quotaHistoryWindow{
				{ID: "seven_day_opus", PeriodS: 604800, Used: 3},
				{ID: "seven_day", PeriodS: 604800, Used: 41, ResetAt: 1761900000000},
				{ID: "five_hour", PeriodS: 18000, Used: 10},
			}},
		{T: ms(-time.Hour), AuthID: "claude-a", AuthIndex: "idx-new", FileName: "claude-a.json", Provider: "claude", Label: "new", Email: "a@x.com", Plan: "max", Src: "header",
			Windows: []quotaHistoryWindow{{ID: "seven_day", PeriodS: 604800, Used: 42}, {ID: "five_hour", PeriodS: 18000, Used: 20, ResetAt: 1761600000000}}},
		// Same timestamp recorded twice: the later line wins.
		{T: ms(-time.Hour), AuthID: "claude-a", AuthIndex: "idx-new", FileName: "claude-a.json", Provider: "claude", Label: "new", Email: "a@x.com", Plan: "max", Src: "header",
			Windows: []quotaHistoryWindow{{ID: "seven_day", PeriodS: 604800, Used: 42.5}}},
		{T: ms(-30 * time.Minute), AuthID: "codex-removed", AuthIndex: "idx-c", FileName: "codex-gone.json", Provider: "codex", Plan: "plus", Src: "poll",
			Windows: []quotaHistoryWindow{{ID: "monthly", PeriodS: 2592000, Used: 5, ResetAt: 1763000000000}}},
		// After "to".
		{T: ms(time.Hour), AuthID: "claude-a", Provider: "claude", Windows: []quotaHistoryWindow{{ID: "seven_day", PeriodS: 604800, Used: 1}}},
	} {
		if errAppend := collector.store.Append(sample); errAppend != nil {
			t.Fatal(errAppend)
		}
	}

	status, body := serveTestQuotaHistory(t, h, "")
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %v", status, body)
	}
	if body["enabled"] != true || body["now"] != float64(now.UnixMilli()) || body["poll_interval_seconds"] != float64(600) {
		t.Fatalf("envelope = %v", body)
	}

	raw, errMarshal := json.Marshal(body["accounts"])
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	var accounts []struct {
		AuthID    string `json:"auth_id"`
		AuthIndex string `json:"auth_index"`
		FileName  string `json:"file_name"`
		Provider  string `json:"provider"`
		Label     string `json:"label"`
		Email     string `json:"email"`
		Plan      string `json:"plan"`
		Windows   []struct {
			ID            string  `json:"id"`
			PeriodSeconds int64   `json:"period_seconds"`
			Points        [][]any `json:"points"`
		} `json:"windows"`
	}
	if errDecode := json.Unmarshal(raw, &accounts); errDecode != nil {
		t.Fatal(errDecode)
	}
	if len(accounts) != 2 || accounts[0].Provider != "claude" || accounts[1].Provider != "codex" {
		t.Fatalf("accounts = %+v", accounts)
	}

	claude := accounts[0]
	if claude.AuthID != "claude-a" || claude.AuthIndex != "idx-new" || claude.Label != "new" || claude.Plan != "max" ||
		claude.FileName != "claude-a.json" || claude.Email != "a@x.com" {
		t.Fatalf("claude metadata = %+v, want values from the latest sample", claude)
	}
	var windowIDs []string
	for _, window := range claude.Windows {
		windowIDs = append(windowIDs, window.ID)
	}
	if !reflect.DeepEqual(windowIDs, []string{"five_hour", "seven_day", "seven_day_opus"}) {
		t.Fatalf("window order = %v", windowIDs)
	}
	sevenDay := claude.Windows[1]
	wantPoints := [][]any{
		{float64(ms(-2 * time.Hour)), float64(41), float64(1761900000000)},
		{float64(ms(-time.Hour)), 42.5, nil},
	}
	if sevenDay.PeriodSeconds != 604800 || !reflect.DeepEqual(sevenDay.Points, wantPoints) {
		t.Fatalf("seven_day = %+v, want points %v", sevenDay, wantPoints)
	}
	if fiveHour := claude.Windows[0]; len(fiveHour.Points) != 2 || fiveHour.Points[1][2] != float64(1761600000000) {
		t.Fatalf("five_hour = %+v", fiveHour)
	}

	codex := accounts[1]
	if codex.AuthID != "codex-removed" || len(codex.Windows) != 1 || codex.Windows[0].ID != "monthly" || codex.Windows[0].PeriodSeconds != 2592000 {
		t.Fatalf("codex = %+v", codex)
	}

	// An explicit range narrows the points; a 45-day clamp keeps the request bounded.
	_, narrowed := serveTestQuotaHistory(t, h, "from="+strconv.FormatInt(ms(-90*time.Minute), 10)+"&to="+strconv.FormatInt(ms(-45*time.Minute), 10))
	if got := len(narrowed["accounts"].([]any)); got != 1 {
		t.Fatalf("narrowed accounts = %d, want 1", got)
	}
	_, wide := serveTestQuotaHistory(t, h, "from=0")
	if got := len(wide["accounts"].([]any)); got != 2 {
		t.Fatalf("wide accounts = %d, want 2", got)
	}
}

func TestBuildQuotaHistoryAccounts_DroppedWindows(t *testing.T) {
	window := func(id string, used float64) quotaHistoryWindow {
		return quotaHistoryWindow{ID: id, PeriodS: 604800, Used: used}
	}
	exempt := func() []quotaHistorySample {
		return []quotaHistorySample{
			// Exempted from the 5-hour limit between the first and second poll.
			{T: 1000, AuthID: "exempt", Provider: "claude", Src: "poll", Windows: []quotaHistoryWindow{window("five_hour", 5), window("seven_day", 10), window("seven_day_fable", 1)}},
			{T: 2000, AuthID: "exempt", Provider: "claude", Src: "header", Windows: []quotaHistoryWindow{window("five_hour", 6), window("seven_day", 11)}},
			{T: 3000, AuthID: "exempt", Provider: "claude", Src: "poll", Windows: []quotaHistoryWindow{window("seven_day", 12), window("seven_day_fable", 2)}},
			{T: 4000, AuthID: "exempt", Provider: "claude", Src: "header", Windows: []quotaHistoryWindow{window("seven_day", 13)}},
		}
	}
	samples := append(exempt(), []quotaHistorySample{
		// Headers never carry fable, and the newest header has the 5-hour window.
		{T: 1000, AuthID: "busy", Provider: "claude", Src: "poll", Windows: []quotaHistoryWindow{window("five_hour", 5), window("seven_day", 10), window("seven_day_fable", 1)}},
		{T: 2000, AuthID: "busy", Provider: "claude", Src: "header", Windows: []quotaHistoryWindow{window("five_hour", 6), window("seven_day", 11)}},
		// Two lines of one header sample: together they still report five_hour.
		{T: 3000, AuthID: "busy", Provider: "claude", Src: "header", Windows: []quotaHistoryWindow{window("five_hour", 7), window("seven_day", 12)}},
		{T: 3000, AuthID: "busy", Provider: "claude", Src: "header", Windows: []quotaHistoryWindow{window("seven_day", 12)}},
		// A newer poll lacks the window, but a header at the same instant has it.
		{T: 1000, AuthID: "tie", Provider: "claude", Src: "poll", Windows: []quotaHistoryWindow{window("five_hour", 5), window("seven_day", 10)}},
		{T: 2000, AuthID: "tie", Provider: "claude", Src: "poll", Windows: []quotaHistoryWindow{window("seven_day", 11)}},
		{T: 2000, AuthID: "tie", Provider: "claude", Src: "header", Windows: []quotaHistoryWindow{window("five_hour", 6), window("seven_day", 11)}},
	}...)
	dropped := map[string]map[string]int64{}
	for _, account := range buildQuotaHistoryAccounts(samples) {
		dropped[account.AuthID] = map[string]int64{}
		for _, series := range account.Windows {
			dropped[account.AuthID][series.ID] = series.DroppedAt
		}
	}
	want := map[string]map[string]int64{
		"exempt": {"five_hour": 4000, "seven_day": 0, "seven_day_fable": 0},
		"busy":   {"five_hour": 0, "seven_day": 0, "seven_day_fable": 0},
		"tie":    {"five_hour": 0, "seven_day": 0},
	}
	if !reflect.DeepEqual(dropped, want) {
		t.Fatalf("dropped_at = %v, want %v", dropped, want)
	}

	raw, errMarshal := json.Marshal(buildQuotaHistoryAccounts(exempt()))
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	if got := strings.Count(string(raw), `"dropped_at":4000`); got != 1 || strings.Count(string(raw), "dropped_at") != 1 {
		t.Fatalf("json = %s, want dropped_at only on five_hour", raw)
	}
}

func TestQuotaHistoryPointMarshalJSON(t *testing.T) {
	data, errMarshal := json.Marshal([]quotaHistoryPoint{{T: 1761500000000, Used: 41, ResetAt: 1761900000000}, {T: 1761500600000, Used: 42.5}})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	if got, want := string(data), `[[1761500000000,41,1761900000000],[1761500600000,42.5,null]]`; got != want {
		t.Fatalf("points = %s, want %s", got, want)
	}
}

func TestBuildQuotaHistoryAccounts_PlanChanges(t *testing.T) {
	weekly := []quotaHistoryWindow{{ID: "seven_day", Used: 10}}
	samples := []quotaHistorySample{
		{T: 1000, AuthID: "a", Provider: "claude", Src: "poll", Windows: weekly},
		{T: 2000, AuthID: "a", Provider: "claude", Plan: "pro", Src: "poll", Windows: weekly},
		{T: 3000, AuthID: "a", Provider: "claude", Plan: "pro", Src: "poll", Windows: weekly},
		{T: 4000, AuthID: "a", Provider: "claude", Plan: "max5", Src: "poll", Windows: weekly},
		{T: 5000, AuthID: "a", Provider: "claude", Src: "header", Windows: weekly},
	}
	raw, errMarshal := json.Marshal(buildQuotaHistoryAccounts(samples)[0].Plans)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	if got, want := string(raw), `[[2000,"pro"],[4000,"max5"]]`; got != want {
		t.Fatalf("plans = %s, want %s", got, want)
	}
}

func TestBuildQuotaHistoryAccounts_MergesCodexPlanUpgradeFilenames(t *testing.T) {
	email := "alice@example.com"
	proFile := "codex-d16fe322-alice@example.com-pro.json"
	promaxFile := "codex-d16fe322-alice@example.com-promax.json"
	otherWorkspaceFile := "codex-deadbeef-alice@example.com-team.json"

	samples := []quotaHistorySample{
		{
			T: 1000, AuthID: proFile, AuthIndex: "idx-pro", FileName: proFile,
			Provider: "codex", Label: email, Email: email, Plan: "pro", Src: "poll",
			Windows: []quotaHistoryWindow{{ID: "seven_day", PeriodS: 604800, Used: 80, ResetAt: 50000}},
		},
		{
			T: 2000, AuthID: proFile, AuthIndex: "idx-pro", FileName: proFile,
			Provider: "codex", Label: email, Email: email, Plan: "pro", Src: "poll",
			Windows: []quotaHistoryWindow{{ID: "seven_day", PeriodS: 604800, Used: 100, ResetAt: 50000}},
		},
		{
			T: 3000, AuthID: promaxFile, AuthIndex: "idx-promax", FileName: promaxFile,
			Provider: "codex", Label: email, Email: email, Plan: "promax", Src: "poll",
			Windows: []quotaHistoryWindow{{ID: "seven_day", PeriodS: 604800, Used: 0, ResetAt: 90000}},
		},
		// Distinct ChatGPT workspace sharing the same email must remain a separate account.
		{
			T: 2500, AuthID: otherWorkspaceFile, AuthIndex: "idx-team", FileName: otherWorkspaceFile,
			Provider: "codex", Label: email, Email: email, Plan: "team", Src: "poll",
			Windows: []quotaHistoryWindow{{ID: "seven_day", PeriodS: 604800, Used: 15, ResetAt: 60000}},
		},
	}

	accounts := buildQuotaHistoryAccounts(samples)
	if len(accounts) != 2 {
		t.Fatalf("got %d accounts, want 2: %+v", len(accounts), accounts)
	}

	var upgraded, team *quotaHistoryAccount
	for i := range accounts {
		switch accounts[i].AuthID {
		case promaxFile:
			upgraded = &accounts[i]
		case otherWorkspaceFile:
			team = &accounts[i]
		}
	}
	if upgraded == nil || team == nil {
		t.Fatalf("accounts = %+v, want %s and %s", accounts, promaxFile, otherWorkspaceFile)
	}
	if upgraded.AuthIndex != "idx-promax" || upgraded.FileName != promaxFile || upgraded.Plan != "promax" {
		t.Fatalf("upgraded metadata = %+v, want newest promax fields", upgraded)
	}
	rawPlans, errMarshal := json.Marshal(upgraded.Plans)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	if got, want := string(rawPlans), `[[1000,"pro"],[3000,"promax"]]`; got != want {
		t.Fatalf("upgraded plans = %s, want %s", got, want)
	}
	if len(upgraded.Windows) != 1 || len(upgraded.Windows[0].Points) != 3 {
		t.Fatalf("upgraded windows = %+v, want 1 window with 3 continuous points", upgraded.Windows)
	}
	if len(team.Windows) != 1 || len(team.Windows[0].Points) != 1 {
		t.Fatalf("team windows = %+v, want 1 separate point", team.Windows)
	}
}

func TestAddQuotaHistoryRouting_IncludesSubscriptionEndsAt(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	endsAt := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	weeklyReset := now.Add(6 * 24 * time.Hour)

	expiring := &coreauth.Auth{
		ID:         "expiring",
		Provider:   "claude",
		Attributes: map[string]string{"path": "/tmp/expiring.json"},
		Metadata: map[string]any{
			coreauth.MetadataSubscriptionEndsAt: endsAt.Format(time.RFC3339),
		},
		Quota: coreauth.QuotaState{
			ObservedAt: now,
			Signals: map[string]string{
				"Anthropic-Ratelimit-Unified-7d-Reset":       strconv.FormatInt(weeklyReset.Unix(), 10),
				"Anthropic-Ratelimit-Unified-7d-Utilization": "0.2",
			},
		},
	}
	active := &coreauth.Auth{
		ID:         "active",
		Provider:   "claude",
		Attributes: map[string]string{"path": "/tmp/active.json"},
		Quota: coreauth.QuotaState{
			ObservedAt: now,
			Signals: map[string]string{
				"Anthropic-Ratelimit-Unified-7d-Reset":       strconv.FormatInt(weeklyReset.Unix(), 10),
				"Anthropic-Ratelimit-Unified-7d-Utilization": "0.2",
			},
		},
	}

	accounts := []quotaHistoryAccount{
		{AuthID: expiring.ID, Provider: "claude"},
		{AuthID: active.ID, Provider: "claude"},
	}
	addQuotaHistoryRouting(accounts, []*coreauth.Auth{expiring, active}, now)

	if accounts[0].Routing == nil {
		t.Fatal("expiring routing is nil")
	}
	if accounts[0].Routing.SubscriptionEndsAt != endsAt.UnixMilli() {
		t.Fatalf("expiring subscription_ends_at = %d, want %d", accounts[0].Routing.SubscriptionEndsAt, endsAt.UnixMilli())
	}
	if got := accounts[0].Routing.SubscriptionState; got != coreauth.SubscriptionEnding {
		t.Fatalf("expiring subscription_state = %q, want ending", got)
	}
	if accounts[0].Routing.Deadline != endsAt.UnixMilli() {
		t.Fatalf("expiring deadline = %d, want %d", accounts[0].Routing.Deadline, endsAt.UnixMilli())
	}
	if accounts[1].Routing == nil {
		t.Fatal("active routing is nil")
	}
	if accounts[1].Routing.SubscriptionEndsAt != 0 {
		t.Fatalf("active subscription_ends_at = %d, want 0", accounts[1].Routing.SubscriptionEndsAt)
	}
	if accounts[1].Routing.Deadline != weeklyReset.UnixMilli() {
		t.Fatalf("active deadline = %d, want %d", accounts[1].Routing.Deadline, weeklyReset.UnixMilli())
	}

	// GET /v8/management/credentials also surfaces subscription_ends_at on v8 entries.
	h := NewHandlerWithoutConfigFilePath(nil, nil)
	expiringEntry := h.buildAuthFileEntry(expiring, authFileQuotaContext{v8: true})
	if got := expiringEntry[coreauth.MetadataSubscriptionEndsAt]; got != endsAt.Format(time.RFC3339) {
		t.Fatalf("v8 credential entry subscription_ends_at = %#v, want %q", got, endsAt.Format(time.RFC3339))
	}
	activeEntry := h.buildAuthFileEntry(active, authFileQuotaContext{v8: true})
	if _, exists := activeEntry[coreauth.MetadataSubscriptionEndsAt]; exists {
		t.Fatalf("active v8 credential entry unexpectedly had subscription_ends_at = %#v", activeEntry[coreauth.MetadataSubscriptionEndsAt])
	}

	// Once it has ended the account keeps its end date but has no place in the routing order.
	addQuotaHistoryRouting(accounts, []*coreauth.Auth{expiring, active}, endsAt.Add(6*24*time.Hour))
	if got := accounts[0].Routing; got.SubscriptionState != coreauth.SubscriptionEnded || got.Deadline != 0 || got.SubscriptionEndsAt != endsAt.UnixMilli() {
		t.Fatalf("ended routing = %+v, want state ended, no deadline and the end date", got)
	}
	expiring.Metadata[coreauth.MetadataSubscriptionEndsAt] = time.Now().Add(-48 * time.Hour).Format(time.RFC3339)
	if got := h.buildAuthFileEntry(expiring, authFileQuotaContext{v8: true})["subscription_state"]; got != coreauth.SubscriptionEnded {
		t.Fatalf("v8 credential entry subscription_state = %#v, want ended", got)
	}
}

func TestQuotaHistoryCollector_StopsOnceSubscriptionEnded(t *testing.T) {
	auth := testQuotaHistoryClaudeAuth()
	collector, clock, doer := newTestQuotaHistoryCollector(t, 10*time.Minute, auth)
	auth.Metadata[coreauth.MetadataSubscriptionEndsAt] = clock.Now().Add(-time.Hour).Format(time.RFC3339)
	collector.tick(context.Background())
	if got := len(doer.requestsTo(quotaHistoryClaudeUsageURL)); got != 1 {
		t.Fatalf("usage polls in the grace period = %d, want 1", got)
	}
	polled := doer.total()
	clock.Advance(24 * time.Hour)
	collector.tick(context.Background())
	if got := doer.total(); got != polled {
		t.Fatalf("requests after the subscription ended = %d, want %d", got, polled)
	}
	auth.Metadata[coreauth.MetadataSubscriptionEndsAt] = clock.Now().Add(30 * 24 * time.Hour).Format(time.RFC3339)
	collector.tick(context.Background())
	if got := len(doer.requestsTo(quotaHistoryClaudeUsageURL)); got != 2 {
		t.Fatalf("usage polls after renewal = %d, want 2", got)
	}
}

func TestBuildQuotaHistoryAccounts_AntigravityTransientRefill(t *testing.T) {
	minute := time.Minute.Milliseconds()
	reset := 3 * 24 * 60 * minute
	next := reset + 7*24*60*minute
	for _, tc := range []struct {
		name      string
		provider  string
		points    []quotaHistoryPoint
		removeDip bool
	}{
		{"temporary 30 point refill", "antigravity", []quotaHistoryPoint{
			{10 * minute, 30, reset}, {20 * minute, 0, next}, {30 * minute, 30.4, reset},
		}, true},
		{"two polls then recovery", "antigravity", []quotaHistoryPoint{
			{10 * minute, 30, reset}, {20 * minute, 0, reset}, {30 * minute, 1, reset}, {40 * minute, 31, reset + minute},
		}, true},
		{"unconfirmed latest poll", "antigravity", []quotaHistoryPoint{
			{10 * minute, 30, reset}, {20 * minute, 0, next},
		}, false},
		{"sustained manual refill", "antigravity", []quotaHistoryPoint{
			{10 * minute, 30, reset}, {20 * minute, 0, reset}, {30 * minute, 2, reset},
		}, false},
		{"new window", "antigravity", []quotaHistoryPoint{
			{10 * minute, 30, reset}, {20 * minute, 0, next}, {30 * minute, 31, next},
		}, false},
		{"late recovery", "antigravity", []quotaHistoryPoint{
			{10 * minute, 30, reset}, {20 * minute, 0, reset}, {80 * minute, 31, reset},
		}, false},
		{"other provider", "claude", []quotaHistoryPoint{
			{10 * minute, 30, reset}, {20 * minute, 0, next}, {30 * minute, 31, reset},
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var samples []quotaHistorySample
			for _, p := range tc.points {
				samples = append(samples, quotaHistorySample{
					AuthID: "account", Provider: tc.provider, T: p.T,
					Windows: []quotaHistoryWindow{
						{ID: quotaHistoryWindowFiveHour, Used: p.Used, ResetAt: p.ResetAt},
						{ID: quotaHistoryWindowSevenDay, Used: p.Used, ResetAt: p.ResetAt},
					},
				})
			}
			windows := buildQuotaHistoryAccounts(samples)[0].Windows
			if !reflect.DeepEqual(windows[0].Points, tc.points) {
				t.Errorf("five-hour history changed: %v", windows[0].Points)
			}
			want := tc.points
			if tc.removeDip {
				want = []quotaHistoryPoint{tc.points[0], tc.points[len(tc.points)-1]}
			}
			if !reflect.DeepEqual(windows[1].Points, want) {
				t.Errorf("weekly points = %v, want %v", windows[1].Points, want)
			}
		})
	}
}
