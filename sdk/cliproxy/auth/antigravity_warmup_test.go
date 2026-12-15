package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type warmupCaptureExecutor struct {
	lastAuthID string
	lastModel  string
	lastReq    cliproxyexecutor.Request
	lastOpts   cliproxyexecutor.Options
	calls      int
	err        error
}

func (e *warmupCaptureExecutor) Identifier() string { return "antigravity" }

func (e *warmupCaptureExecutor) Execute(_ context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.calls++
	e.lastAuthID = auth.ID
	e.lastModel = req.Model
	e.lastReq = req
	e.lastOpts = opts
	if e.err != nil {
		return cliproxyexecutor.Response{}, e.err
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"candidates":[]}`)}, nil
}

func (e *warmupCaptureExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *warmupCaptureExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *warmupCaptureExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *warmupCaptureExecutor) HttpRequest(_ context.Context, _ *Auth, req *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestExecuteAntigravityWarmup_SendsACPRequestAndLeavesSingleAccountUntouched(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &warmupCaptureExecutor{}
	mgr.RegisterExecutor(exec)

	cfg := &internalconfig.Config{
		Antigravity: internalconfig.AntigravityConfig{SingleAccount: true},
		OAuthModelAlias: map[string][]internalconfig.OAuthModelAlias{
			"antigravity": {{Name: "gemini-4-neon-xhigh", Alias: "gemini-4-neon", Fork: true}},
		},
	}
	mgr.SetConfig(cfg)
	mgr.SetOAuthModelAlias(cfg.OAuthModelAlias)

	activeAuth := &Auth{ID: "agy-active", Provider: "antigravity", Metadata: map[string]any{"type": "antigravity", "access_token": "tok-active"}}
	idleAuth := &Auth{ID: "agy-idle", Provider: "antigravity", Metadata: map[string]any{"type": "antigravity", "access_token": "tok-idle"}}
	if _, err := mgr.Register(context.Background(), activeAuth); err != nil {
		t.Fatalf("register active: %v", err)
	}
	if _, err := mgr.Register(context.Background(), idleAuth); err != nil {
		t.Fatalf("register idle: %v", err)
	}

	activeLastUsed := time.Now().Add(-2 * time.Minute)
	mgr.antigravityGuard.mu.Lock()
	mgr.antigravityGuard.active = "agy-active"
	mgr.antigravityGuard.lastUsed = activeLastUsed
	mgr.antigravityGuard.mu.Unlock()

	tok, err := mgr.ExecuteAntigravityWarmup(context.Background(), "agy-idle", "gemini-4-neon", "Hi Neon!")
	if err != nil {
		t.Fatalf("ExecuteAntigravityWarmup error = %v", err)
	}
	if tok != "tok-idle" {
		t.Fatalf("token = %q, want tok-idle", tok)
	}
	if exec.calls != 1 || exec.lastAuthID != "agy-idle" {
		t.Fatalf("calls=%d authID=%q, want 1 / agy-idle", exec.calls, exec.lastAuthID)
	}
	if exec.lastModel != "gemini-4-neon-xhigh" {
		t.Fatalf("resolved model = %q, want gemini-4-neon-xhigh", exec.lastModel)
	}
	if exec.lastOpts.SourceFormat != sdktranslator.FormatGemini {
		t.Fatalf("source format = %v, want gemini", exec.lastOpts.SourceFormat)
	}
	convID := exec.lastOpts.Headers.Get("X-ACP-Conversation-ID")
	if _, errUUID := uuid.Parse(convID); errUUID != nil {
		t.Fatalf("X-ACP-Conversation-ID = %q, want valid UUID: %v", convID, errUUID)
	}
	if gotStep := exec.lastOpts.Headers.Get("X-ACP-Step"); gotStep != "0" {
		t.Fatalf("X-ACP-Step = %q, want 0", gotStep)
	}
	var body struct {
		Contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if errJSON := json.Unmarshal(exec.lastReq.Payload, &body); errJSON != nil {
		t.Fatalf("unmarshal payload: %v", errJSON)
	}
	if len(body.Contents) != 1 || body.Contents[0].Role != "user" || len(body.Contents[0].Parts) != 1 || body.Contents[0].Parts[0].Text != "Hi Neon!" {
		t.Fatalf("unexpected payload: %s", string(exec.lastReq.Payload))
	}

	// Single-account guard remains pinned to agy-active without lastUsed drift.
	mgr.antigravityGuard.mu.Lock()
	gotActive := mgr.antigravityGuard.active
	gotLastUsed := mgr.antigravityGuard.lastUsed
	mgr.antigravityGuard.mu.Unlock()
	if gotActive != "agy-active" || !gotLastUsed.Equal(activeLastUsed) {
		t.Fatalf("guard changed: active=%q lastUsed=%v", gotActive, gotLastUsed)
	}
}

func TestExecuteAntigravityWarmup_RefusesWhenHalted(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &warmupCaptureExecutor{}
	mgr.RegisterExecutor(exec)
	mgr.SetConfig(&internalconfig.Config{
		Antigravity: internalconfig.AntigravityConfig{SingleAccount: true},
	})
	if _, err := mgr.Register(context.Background(), &Auth{ID: "agy-1", Provider: "antigravity", Metadata: map[string]any{"type": "antigravity"}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	mgr.antigravityGuard.mu.Lock()
	mgr.antigravityGuard.halted = "agy-1"
	mgr.antigravityGuard.mu.Unlock()

	if _, err := mgr.ExecuteAntigravityWarmup(context.Background(), "agy-1", "gemini-4-neon", "Hi Neon!"); err == nil {
		t.Fatal("expected error when single-account guard is halted")
	}
	if exec.calls != 0 {
		t.Fatalf("executor called %d times while halted", exec.calls)
	}
}

func TestExecuteAntigravityWarmup_SkipsExpiredSubscription(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &warmupCaptureExecutor{}
	mgr.RegisterExecutor(exec)
	if _, err := mgr.Register(context.Background(), &Auth{
		ID:       "agy-expired",
		Provider: "antigravity",
		Metadata: map[string]any{
			"type":                     "antigravity",
			MetadataSubscriptionEndsAt: time.Now().Add(-time.Hour).Format(time.RFC3339),
		},
	}); err != nil {
		t.Fatalf("register expired: %v", err)
	}
	if _, err := mgr.ExecuteAntigravityWarmup(context.Background(), "agy-expired", "gemini-4-neon", "Hi Neon!"); err == nil {
		t.Fatal("expected error for expired subscription")
	}
	if exec.calls != 0 {
		t.Fatalf("executor called %d times for expired subscription", exec.calls)
	}

	if _, err := mgr.Register(context.Background(), &Auth{
		ID:       "agy-cancelling",
		Provider: "antigravity",
		Metadata: map[string]any{
			"type":                     "antigravity",
			MetadataSubscriptionEndsAt: time.Now().Add(24 * time.Hour).Format(time.RFC3339),
		},
	}); err != nil {
		t.Fatalf("register cancelling: %v", err)
	}
	if _, err := mgr.ExecuteAntigravityWarmup(context.Background(), "agy-cancelling", "gemini-4-neon", "Hi Neon!"); err != nil {
		t.Fatalf("unexpected error for still-paid cancelled subscription: %v", err)
	}
	if exec.calls != 1 {
		t.Fatalf("executor calls = %d, want 1", exec.calls)
	}
}
