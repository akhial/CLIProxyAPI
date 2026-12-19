package executor

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// In gateway mode (AGY_LLM_GATEWAY_URL), agy 1.6.1 sends suffixed catalog
// models unknown to its built-in table (such as gemini-helium-{low,medium,high,xhigh})
// with a static numeric thinkingBudget fallback (1024/4096) and no thinkingLevel.
// Verify the proxy preserves the requested variant, replaces thinkingBudget with
// the variant's true thinkingLevel (numeric 100 for xhigh), preserves explicit
// thinkingLevel overrides, honors payload rules last, and never forwards a
// gateway User-Agent upstream.
func TestAntigravityACPSuffixedGatewayThinkingBudgetFallback(t *testing.T) {
	client := newFakeAntigravityKVClient()
	useFakeAntigravityKVClient(t, client, true, nil)

	auth := newIssue7865TestAuth("acp-gateway-suffixed-fallback")
	scope := strings.Repeat("f", 64)
	auth.Metadata["disable_cooling"] = true
	auth.Attributes = map[string]string{cliproxyauth.AntigravityModelEnumHomeScopeAttribute: scope}
	key := "antigravity:model-enums:v1:" + kvstore.HashKeyPart(auth.ID) + ":" + scope
	client.values[key] = mustAntigravityJSON(t, map[string]any{
		"scope": scope,
		"models": map[string]string{
			"gemini-helium-low":    "MODEL_PLACEHOLDER_M554",
			"gemini-helium-medium": "MODEL_PLACEHOLDER_M555",
			"gemini-helium-high":   "MODEL_PLACEHOLDER_M556",
			"gemini-helium-xhigh":  "MODEL_PLACEHOLDER_M559",
			"gemini-4-neon-low":    "MODEL_PLACEHOLDER_M401",
			"gemini-4-neon-xhigh":  "MODEL_PLACEHOLDER_M404",
		},
		"thinkingGroups": map[string]map[string]int{
			"gemini-helium": {"low": 262144, "medium": 262144, "high": 262144, "xhigh": 262144},
			"gemini-4-neon": {"low": 262144, "xhigh": 262144},
		},
		"modelThinkingLevels": map[string]string{
			"gemini-helium-low":    "low",
			"gemini-helium-medium": "medium",
			"gemini-helium-high":   "high",
			"gemini-helium-xhigh":  "xhigh",
			"gemini-4-neon-low":    "low",
			"gemini-4-neon-xhigh":  "xhigh",
		},
	})

	const convID = "ffffffff-ffff-4fff-8fff-ffffffffffff"
	budgetBody := func(budget int) []byte {
		doc := ojson.NewDoc(sampleACPMainPayload("linux", convID, "Reply with ok."))
		_ = doc.SetRaw("generationConfig.thinkingConfig", `{"includeThoughts":true,"thinkingBudget":`+string(mustAntigravityJSON(t, budget))+`}`)
		return doc.Bytes()
	}

	for _, tc := range []struct {
		name      string
		model     string
		budget    int
		path      string
		modelPath string
		wantModel string
		wantEnum  string
		wantLevel any
	}{
		{"stream_low_1024", "gemini-helium-low", 1024, antigravityStreamPath, "model", "gemini-helium-low", "MODEL_PLACEHOLDER_M554", "LOW"},
		{"stream_medium_1024", "gemini-helium-medium", 1024, antigravityStreamPath, "model", "gemini-helium-medium", "MODEL_PLACEHOLDER_M555", "MEDIUM"},
		{"stream_high_4096", "gemini-helium-high", 4096, antigravityStreamPath, "model", "gemini-helium-high", "MODEL_PLACEHOLDER_M556", "HIGH"},
		{"stream_xhigh_1024", "gemini-helium-xhigh", 1024, antigravityStreamPath, "model", "gemini-helium-xhigh", "MODEL_PLACEHOLDER_M559", int64(100)},
		{"generate_xhigh_4096", "gemini-helium-xhigh", 4096, antigravityGeneratePath, "model", "gemini-helium-xhigh", "MODEL_PLACEHOLDER_M559", int64(100)},
		{"count_tokens_xhigh_1024", "gemini-helium-xhigh", 1024, antigravityCountTokensPath, "request.model", "models/gemini-helium-xhigh", "", int64(100)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := captureAntigravityThinkingGroupRequest(t, &config.Config{}, auth, tc.model, sdktranslator.FormatGemini, string(budgetBody(tc.budget)), tc.path)
			if model := got.Get(tc.modelPath).Str; model != tc.wantModel {
				t.Fatalf("%s = %q, want %q; body=%s", tc.modelPath, model, tc.wantModel, got.Raw)
			}
			if tc.wantEnum != "" {
				if enum := got.Get("request.labels.model_enum").Str; enum != tc.wantEnum {
					t.Fatalf("model_enum = %q, want %q", enum, tc.wantEnum)
				}
			}
			if budget := got.Get("request.generationConfig.thinkingConfig.thinkingBudget"); budget.Exists() {
				t.Fatalf("thinkingBudget = %s, want deleted; body=%s", budget.Raw, got.Raw)
			}
			if include := got.Get("request.generationConfig.thinkingConfig.includeThoughts"); !include.Exists() || !include.Bool() {
				t.Fatalf("includeThoughts = %s, want true", include.Raw)
			}
			level := got.Get("request.generationConfig.thinkingConfig.thinkingLevel")
			switch want := tc.wantLevel.(type) {
			case string:
				if level.Type != ojson.String || level.Str != want {
					t.Fatalf("thinkingLevel = %s, want string %q; body=%s", level.Raw, want, got.Raw)
				}
			case int64:
				if level.Type != ojson.Number || level.Int() != want {
					t.Fatalf("thinkingLevel = %s, want integer %d; body=%s", level.Raw, want, got.Raw)
				}
			}
		})
	}

	t.Run("explicit_thinking_level_still_honored", func(t *testing.T) {
		doc := ojson.NewDoc(sampleACPMainPayload("linux", convID, "Reply with ok."))
		_ = doc.SetRaw("generationConfig.thinkingConfig", `{"includeThoughts":true,"thinkingLevel":"LOW"}`)
		got := captureAntigravityThinkingGroupRequest(t, &config.Config{}, auth, "gemini-helium-xhigh", sdktranslator.FormatGemini, doc.String(), antigravityStreamPath)
		if model := got.Get("model").Str; model != "gemini-helium-low" {
			t.Fatalf("model = %q, want gemini-helium-low", model)
		}
		if level := got.Get("request.generationConfig.thinkingConfig.thinkingLevel"); level.Type != ojson.String || level.Str != "LOW" {
			t.Fatalf("thinkingLevel = %s, want string LOW", level.Raw)
		}
	})

	t.Run("suffixed_variant_without_thinking_group_metadata_still_applies_level", func(t *testing.T) {
		authNoGroup := newIssue7865TestAuth("acp-gateway-no-group")
		scopeNoGroup := strings.Repeat("a", 64)
		authNoGroup.Metadata["disable_cooling"] = true
		authNoGroup.Attributes = map[string]string{cliproxyauth.AntigravityModelEnumHomeScopeAttribute: scopeNoGroup}
		keyNoGroup := "antigravity:model-enums:v1:" + kvstore.HashKeyPart(authNoGroup.ID) + ":" + scopeNoGroup
		client.values[keyNoGroup] = mustAntigravityJSON(t, map[string]any{
			"scope": scopeNoGroup,
			"models": map[string]string{
				"gemini-helium-xhigh": "MODEL_PLACEHOLDER_M559",
			},
		})
		got := captureAntigravityThinkingGroupRequest(t, &config.Config{}, authNoGroup, "gemini-helium-xhigh", sdktranslator.FormatGemini, string(budgetBody(1024)), antigravityStreamPath)
		if model := got.Get("model").Str; model != "gemini-helium-xhigh" {
			t.Fatalf("model = %q, want gemini-helium-xhigh", model)
		}
		if budget := got.Get("request.generationConfig.thinkingConfig.thinkingBudget"); budget.Exists() {
			t.Fatalf("thinkingBudget = %s, want deleted", budget.Raw)
		}
		if level := got.Get("request.generationConfig.thinkingConfig.thinkingLevel"); level.Type != ojson.Number || level.Int() != 100 {
			t.Fatalf("thinkingLevel = %s, want integer 100", level.Raw)
		}
	})

	t.Run("aliased_bare_model_uses_explicit_thinking_level", func(t *testing.T) {
		var mu sync.Mutex
		var captured []capturedUpstreamRequest
		srv := newFakeAntigravityStreamServer(t, &captured, &mu)
		defer srv.Close()

		authCopy := auth.Clone()
		authCopy.Attributes = map[string]string{
			"base_url": srv.URL,
			cliproxyauth.AntigravityModelEnumHomeScopeAttribute: scope,
		}
		doc := ojson.NewDoc(sampleACPMainPayload("linux", convID, "Reply with ok."))
		_ = doc.SetRaw("generationConfig.thinkingConfig", `{"includeThoughts":true,"thinkingLevel":"LOW"}`)
		payload := doc.Bytes()
		exec := NewAntigravityExecutor(&config.Config{})
		stream, errStream := exec.ExecuteStream(context.Background(), authCopy, cliproxyexecutor.Request{
			Model:   "gemini-4-neon-xhigh",
			Payload: payload,
		}, cliproxyexecutor.Options{
			Stream:          true,
			SourceFormat:    sdktranslator.FormatGemini,
			OriginalRequest: payload,
			Metadata: map[string]any{
				cliproxyexecutor.RequestedModelMetadataKey: "gemini-4-neon",
				cliproxyexecutor.CallerScopeMetadataKey:    session.CallerScope("worker-aliased-bare"),
			},
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream error: %v", errStream)
		}
		drainStream(t, stream)
		if len(captured) != 1 {
			t.Fatalf("captured %d requests, want 1", len(captured))
		}
		if got := ojson.GetBytes(captured[0].Body, "model").Str; got != "gemini-4-neon-low" {
			t.Fatalf("model = %q, want gemini-4-neon-low", got)
		}
		if got := ojson.GetBytes(captured[0].Body, "request.generationConfig.thinkingConfig.thinkingLevel"); got.Type != ojson.String || got.Str != "LOW" {
			t.Fatalf("thinkingLevel = %s, want string LOW", got.Raw)
		}
	})

	t.Run("payload_override_remains_final_barrier_and_gateway_ua_synthesized", func(t *testing.T) {
		var mu sync.Mutex
		var captured []capturedUpstreamRequest
		srv := newFakeAntigravityStreamServer(t, &captured, &mu)
		defer srv.Close()

		authCopy := auth.Clone()
		authCopy.Attributes = map[string]string{
			"base_url": srv.URL,
			cliproxyauth.AntigravityModelEnumHomeScopeAttribute: scope,
		}
		cfgOverride := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-helium-xhigh", Protocol: "antigravity"}},
						Params: map[string]any{
							"generationConfig.thinkingConfig.thinkingLevel": "HIGH",
						},
					},
				},
			},
		}
		payload := budgetBody(1024)
		exec := NewAntigravityExecutor(cfgOverride)
		stream, errStream := exec.ExecuteStream(context.Background(), authCopy, cliproxyexecutor.Request{
			Model:   "gemini-helium-xhigh",
			Payload: payload,
		}, cliproxyexecutor.Options{
			Stream:          true,
			SourceFormat:    sdktranslator.FormatGemini,
			OriginalRequest: payload,
			Headers: http.Header{
				"User-Agent": {"antigravity/1.6.1 (cl/1042562424) (linux; amd64) auth_method=gateway host_app=agy-cli"},
			},
			Metadata: map[string]any{
				cliproxyexecutor.RequestedModelMetadataKey: "gemini-helium-xhigh",
				cliproxyexecutor.CallerScopeMetadataKey:    session.CallerScope("worker-gateway-override"),
			},
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream error: %v", errStream)
		}
		drainStream(t, stream)
		if len(captured) != 1 {
			t.Fatalf("captured %d requests, want 1", len(captured))
		}
		if got := ojson.GetBytes(captured[0].Body, "model").Str; got != "gemini-helium-xhigh" {
			t.Fatalf("model = %q, want gemini-helium-xhigh", got)
		}
		if got := ojson.GetBytes(captured[0].Body, "request.generationConfig.thinkingConfig.thinkingLevel"); got.Type != ojson.String || got.Str != "HIGH" {
			t.Fatalf("payload override did not win: got %s (type %v), want string HIGH", got.Raw, got.Type)
		}
		if ua := captured[0].Headers.Get("User-Agent"); strings.Contains(strings.ToLower(ua), "auth_method=gateway") || !strings.Contains(ua, "auth_method=consumer") {
			t.Fatalf("User-Agent = %q, want synthesized auth_method=consumer without auth_method=gateway", ua)
		}
	})
}
