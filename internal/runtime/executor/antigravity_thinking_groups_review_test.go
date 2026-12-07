package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	reviewGroup = "gemini-review"
	reviewHigh  = reviewGroup + "-high"
	reviewLow   = reviewGroup + "-low"
)

func reviewThinkingGroupAuth(t *testing.T) *cliproxyauth.Auth {
	t.Helper()
	client := newFakeAntigravityKVClient()
	useFakeAntigravityKVClient(t, client, true, nil)
	auth := newIssue7865TestAuth(t.Name())
	setReviewThinkingGroupSnapshot(t, client, auth, strings.Repeat("d", 64), nil)
	return auth
}

func setReviewThinkingGroupSnapshot(t *testing.T, client *fakeAntigravityKVClient, auth *cliproxyauth.Auth, scope string, webSearch map[string]bool) {
	t.Helper()
	auth.Attributes = map[string]string{cliproxyauth.AntigravityModelEnumHomeScopeAttribute: scope}
	key := "antigravity:model-enums:v1:" + kvstore.HashKeyPart(auth.ID) + ":" + scope
	client.values[key] = mustAntigravityJSON(t, map[string]any{"scope": scope, "models": map[string]string{reviewHigh: "HIGH_ENUM", reviewLow: "LOW_ENUM"}, "thinkingGroups": map[string]map[string]int{reviewGroup: {"low": 50000, "high": 60000}}, "thinkingWebSearch": webSearch})
}

func TestAntigravityThinkingGroupsReviewLocalSearchCredentialReplacement(t *testing.T) {
	manager := cliproxyauth.NewManager(nil, nil, nil)
	auth := newIssue7865TestAuth(t.Name())
	first, errRegister := manager.Register(t.Context(), auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	models := map[string]string{reviewHigh: "HIGH", reviewLow: "LOW"}
	groups := map[string]map[string]int{reviewGroup: {"low": 50000, "high": 60000}}
	if !manager.StoreAntigravityModelCatalog(t.Context(), first, models, groups, map[string]bool{reviewLow: true}) {
		t.Fatal("failed to publish first catalog")
	}
	check := func(auth *cliproxyauth.Auth, model string, wantSearch bool) {
		t.Helper()
		got := cliproxyauth.SelectAntigravityModel(t.Context(), auth, reviewHigh, "low", nil)
		if got.ID != model || got.WebSearch != wantSearch {
			t.Fatalf("selection = %+v, want %s with search %v", got, model, wantSearch)
		}
	}
	check(first, reviewLow, true)
	auth.Metadata["refresh_token"] = "replacement-grant"
	replacement, errReplace := manager.Register(t.Context(), auth)
	if errReplace != nil {
		t.Fatal(errReplace)
	}
	check(replacement, reviewHigh, false)
	if !manager.StoreAntigravityModelCatalog(t.Context(), replacement, models, groups, nil) {
		t.Fatal("failed to publish replacement catalog")
	}
	check(replacement, reviewLow, false)
	check(first, reviewHigh, false)
}

func runAntigravityThinkingGroupsReviewGenericFeedback(t *testing.T, mode string, delayStreamUsage bool) {
	t.Helper()
	cfg := &config.Config{}
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(0, 0, 1)
	manager.RegisterExecutor(NewAntigravityExecutor(cfg))
	auth, errRegister := manager.Register(t.Context(), newIssue7865TestAuth(t.Name()))
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	high, low := reviewHigh, reviewLow
	if mode == "claude" {
		high, low = "claude-review-high", "claude-review-low"
	}
	groups := map[string]map[string]int{strings.TrimSuffix(high, "-high"): {"low": 50000, "high": 60000}}
	wantModel := low
	if mode == "no-groups" {
		groups, wantModel = nil, high
	}
	if !manager.StoreAntigravityModelCatalog(t.Context(), auth, map[string]string{high: "HIGH_ENUM", low: "LOW_ENUM"}, groups, nil) {
		t.Fatal("failed to publish local catalog")
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: high}, {ID: low}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	calls := 0
	var readyForSuccess bool
	var highCooldown time.Time
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			return nil, errRead
		}
		if got := ojson.GetBytes(body, "model").Str; got != wantModel {
			t.Errorf("upstream model = %q, want %q", got, wantModel)
		}
		if readyForSuccess {
			// Simulate an independent high attempt failing while low is in flight.
			manager.MarkResult(t.Context(), cliproxyauth.Result{AuthID: auth.ID, Provider: "antigravity", Model: high, CredentialVersion: auth.CredentialVersion, Error: &cliproxyauth.Error{HTTPStatus: http.StatusServiceUnavailable}})
			current, _ := manager.GetByID(auth.ID)
			highCooldown = current.ModelStates[high].NextRetryAfter
			const success = `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}}`
			out := success
			if r.URL.Path == antigravityStreamPath {
				out = "data: " + success + "\n\n"
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(out))}, nil
		}
		if mode == "stream-in-band" {
			const failure = `{"error":{"code":503,"message":"temporarily unavailable"},"response":{"modelVersion":"untrusted-model"}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data: " + failure + "\n\n"))}, nil
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"temporarily unavailable"},"modelVersion":"untrusted-model"}`))}, nil
	}))
	req := cliproxyexecutor.Request{Model: high, Payload: []byte(`{"reasoning_effort":"low","messages":[{"role":"user","content":"hi"}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Metadata: map[string]any{cliproxyexecutor.RequestedModelMetadataKey: "public-alias"}}
	if mode == "claude" {
		req.Payload = []byte(`{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"hi"}]}`)
		opts.SourceFormat = sdktranslator.FormatClaude
	}
	call := func() error {
		if strings.HasPrefix(mode, "stream") {
			callCtx := ctx
			var finishDelivery func(error)
			if delayStreamUsage {
				callCtx, finishDelivery = usage.WithStreamDelivery(ctx)
			}
			beforeCalls := calls
			result, errStream := manager.ExecuteStream(callCtx, []string{"antigravity"}, req, opts)
			if errStream == nil && result != nil {
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						errStream = chunk.Err
					}
				}
			}
			if finishDelivery != nil {
				if calls > beforeCalls {
					timer := time.AfterFunc(25*time.Millisecond, func() { finishDelivery(nil) })
					t.Cleanup(func() {
						timer.Stop()
						finishDelivery(nil)
					})
				} else {
					finishDelivery(nil)
				}
			}
			return errStream
		}
		_, errExecute := manager.Execute(ctx, []string{"antigravity"}, req, opts)
		return errExecute
	}
	capture := &antigravityUsageCapture{authID: auth.ID, records: make(chan usage.Record, 8)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() { usage.RegisterNamedPlugin(t.Name(), antigravityUsageNoop{}) })
	if errCall := call(); errCall == nil || calls != 1 {
		t.Fatalf("upstream failure: calls=%d err=%v", calls, errCall)
	}
	records := waitThinkingGroupUsage(t, capture, 1)
	if len(records) != 1 || !records[0].Failed || records[0].Model != wantModel || records[0].Alias != "public-alias" || records[0].Fail.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("503 usage = %+v, want one %s failure preserving the alias", records, wantModel)
	}
	current, _ := manager.GetByID(auth.ID)
	state := current.ModelStates[wantModel]
	if len(current.ModelStates) != 1 || state == nil || state.LastError == nil || state.LastError.HTTPStatus != http.StatusServiceUnavailable || !state.NextRetryAfter.After(time.Now()) {
		t.Errorf("503 model states = %+v, want only %s cooling", current.ModelStates, wantModel)
	}
	errBlocked := call()
	if errBlocked == nil || calls != 1 {
		t.Errorf("pre-existing target cooldown did not prevent a second upstream attempt: calls=%d err=%v", calls, errBlocked)
	}
	if mode != "no-groups" {
		var hint interface{ RetryAfter() *time.Duration }
		if !errors.As(errBlocked, &hint) || hint.RetryAfter() == nil || *hint.RetryAfter() <= 0 {
			t.Errorf("blocked target did not supply a retry delay: %v", errBlocked)
		}
	}
	if got := drainThinkingGroupUsage(t, capture); len(got) != 0 {
		t.Errorf("preflight rejection published usage: %+v", got)
	}
	current, _ = manager.GetByID(auth.ID)
	if state != nil && (len(current.ModelStates) != 1 || current.ModelStates[wantModel] == nil || !current.ModelStates[wantModel].NextRetryAfter.Equal(state.NextRetryAfter)) {
		t.Errorf("preflight changed model cooldown: %+v", current.ModelStates)
	}
	if mode == "no-groups" {
		return
	}
	manager.MarkResult(t.Context(), cliproxyauth.Result{AuthID: auth.ID, Provider: "antigravity", Model: low, CredentialVersion: auth.CredentialVersion, Success: true})
	current, _ = manager.GetByID(auth.ID)
	if lowState := current.ModelStates[low]; lowState == nil || lowState.Unavailable {
		t.Fatalf("test failed to clear low before success: %+v", lowState)
	}
	readyForSuccess = true
	if errCall := call(); errCall != nil || calls != 2 {
		t.Fatalf("successful retry: calls=%d err=%v", calls, errCall)
	}
	current, _ = manager.GetByID(auth.ID)
	if state := current.ModelStates[high]; highCooldown.IsZero() || state == nil || !state.NextRetryAfter.Equal(highCooldown) {
		t.Errorf("successful low attempt cleared or changed high cooldown: %+v", state)
	}
	if got := waitThinkingGroupUsage(t, capture, 1); len(got) != 1 || got[0].Failed || got[0].Model != low || got[0].Alias != "public-alias" {
		t.Errorf("success usage = %+v, want one %s success preserving the alias", got, low)
	}
}

func waitThinkingGroupUsage(t *testing.T, capture *antigravityUsageCapture, minRecords int) []usage.Record {
	t.Helper()
	var out []usage.Record
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for len(out) < minRecords {
		select {
		case record := <-capture.records:
			out = append(out, record)
		case <-timeout.C:
			t.Fatalf("usage queue produced %d/%d expected records before timeout", len(out), minRecords)
		}
	}
	return append(out, drainThinkingGroupUsage(t, capture)...)
}

func drainThinkingGroupUsage(t *testing.T, capture *antigravityUsageCapture) []usage.Record {
	t.Helper()
	const fence = "test-usage-fence"
	usage.PublishRecord(t.Context(), usage.Record{Provider: "antigravity", AuthID: capture.authID, Model: fence})
	var out []usage.Record
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case record := <-capture.records:
			if record.Model == fence {
				return out
			}
			out = append(out, record)
		case <-timeout.C:
			t.Fatal("usage queue did not reach the fence")
		}
	}
}
