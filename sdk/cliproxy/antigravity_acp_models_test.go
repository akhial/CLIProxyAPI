package cliproxy

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/gemini"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// API-key agy's fallback models route to an account when its catalog has the
// matching entry, and never displace a model the account already lists.
func TestAppendAntigravityACPFallbackModels(t *testing.T) {
	models := []*ModelInfo{
		{ID: "gemini-3.5-flash-lite", DisplayName: "Gemini 3.5 Flash Lite"},
		{ID: "gemini-4-hydrogen-tiered-high", DisplayName: "Gemini 4 Hydrogen (High)"},
		{ID: "gemini-nano-banana-3", DisplayName: "Nano Banana 3"},
		{ID: "gemini-3.1-flash-lite-preview", DisplayName: "Configured alias"},
	}
	tiered := &sdkauth.AntigravityTieredModelConfig{
		FlashLite:       []string{"gemini-3.5-flash-lite"},
		Flash:           []string{"gemini-4-hydrogen-tiered-high"},
		ImageGeneration: []string{"gemini-nano-banana-3"},
	}
	out := appendAntigravityACPFallbackModels(models, tiered)
	byID := map[string]*ModelInfo{}
	for _, model := range out {
		byID[model.ID] = model
	}
	for id, source := range map[string]string{
		"gemini-3.1-flash-lite":  "gemini-3.5-flash-lite",
		"gemini-3.8-flash":       "gemini-4-hydrogen-tiered-high",
		"gemini-3.1-flash-image": "gemini-nano-banana-3",
	} {
		model := byID[id]
		if model == nil || model.OAuthAliasSource != source {
			t.Fatalf("%s = %#v, want an alias of %s", id, model, source)
		}
	}
	if got := byID["gemini-3.1-flash-lite-preview"].DisplayName; got != "Configured alias" || len(out) != 7 {
		t.Fatalf("existing model replaced or duplicated: %q, %d models", got, len(out))
	}
	if got := appendAntigravityACPFallbackModels(models[:2], &sdkauth.AntigravityTieredModelConfig{Flash: []string{"gemini-3.8-flash-tiered"}}); len(got) != 2 {
		t.Fatalf("alias added for a catalog model the account does not list: %d models", len(got))
	}
}

func TestAntigravityACPLazyRestartDiscovery(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		probes.Add(1)
		_, _ = w.Write([]byte(`{"models":{"gemini-4-neon-low":{},"gemini-4-neon-high":{}}}`))
	}))
	t.Cleanup(server.Close)

	cfg := &config.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	cfg.Antigravity.AICodeEndpointMode = "v1internal"
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	svc := &Service{cfg: cfg, coreManager: manager}
	manager.SetLazyAntigravityCatalogResolver(svc.ensureLazyAntigravityCatalog)
	handler := gemini.NewGeminiAPIHandler(&handlers.BaseAPIHandler{AuthManager: manager})
	levels := func(family string) []string {
		var got []string
		for _, model := range handler.AntigravityCatalogModels() {
			if level, ok := strings.CutPrefix(model["name"].(string), "models/"+family+"-"); ok {
				got = append(got, level)
			}
		}
		return got
	}
	register := func(a *coreauth.Auth) {
		t.Helper()
		registered, err := manager.Register(t.Context(), a)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(a.ID) })
		svc.registerModelsForAuth(t.Context(), registered)
		svc.WaitAntigravityProbes()
	}

	// An idle account contributes only static fallback entries on restart.
	now := antigravityNowFunc()
	idle := antigravityTestAuth(t.Name()+"-idle", server.URL)
	idle.Metadata["expired"] = now.Add(-time.Hour).Format(time.RFC3339)
	idle.Metadata["refresh_token"] = "fixture-idle"
	idle.Attributes["excluded_models"] = "gemini-4-hydrogen-medium"
	register(idle)
	if got := levels("gemini-4-neon"); !slices.Equal(got, []string{"low", "medium", "high", "xhigh"}) {
		t.Errorf("static Neon discovery = %v", got)
	}
	if got := levels("gemini-4-hydrogen"); !slices.Equal(got, []string{"low", "high", "xhigh"}) {
		t.Errorf("static Hydrogen discovery with exclusion = %v", got)
	}
	if GlobalModelRegistry().ClientSupportsModel(idle.ID, "gemini-4-neon-low") {
		t.Error("discovery registered an unverified inference route")
	}

	// The active account's persisted IDs survive restart without live descriptors.
	active := antigravityTestAuth(t.Name()+"-active", server.URL)
	active.Metadata["refresh_token"] = "fixture-active"
	active.Attributes["excluded_models"] = "gemini-helium-medium"
	active.Metadata[antigravityPersistedHintsMetaKey] = buildPersistedAntigravityCapabilityHintsValue(
		coreauth.AntigravityProjectID(active), effectiveAntigravityV1InternalEndpoint(active), antigravityModelCapabilityHints{
			ModelIDs: map[string]struct{}{
				"gemini-4-neon-low": {}, "gemini-4-neon-medium": {}, "gemini-4-neon-high": {}, "gemini-4-neon-xhigh": {},
				"gemini-helium-low": {}, "gemini-helium-medium": {}, "gemini-helium-high": {},
			},
			routeFingerprint: antigravityCapabilityRouteFingerprintWithAICode(active, "", resolveAntigravityModelUserAgent(active, cfg), cfg.Antigravity.AICodeEndpointMode),
			grantFingerprint: coreauth.AntigravityAuthGrantFingerprint(active),
			updatedAt:        now.Add(-time.Minute), expiresAt: now.Add(time.Hour),
		})
	register(active)
	if got := levels("gemini-4-neon"); !slices.Equal(got, []string{"low", "medium", "high", "xhigh"}) {
		t.Errorf("restored Neon discovery = %v", got)
	}
	if got := levels("gemini-helium"); !slices.Equal(got, []string{"low", "high"}) {
		t.Errorf("restored Helium discovery = %v", got)
	}
	if got := levels("gemini-4-hydrogen"); len(got) != 0 {
		t.Errorf("idle account leaked Hydrogen into restored catalog: %v", got)
	}
	for _, model := range handler.AntigravityCatalogModels() {
		switch model["name"] {
		case "models/gemini-4-neon-low":
			if model["displayName"] != "Gemini 4 Neon (Low)" {
				t.Errorf("agy cannot group a raw model ID as a display name: %v", model)
			}
		case "models/gemini-helium-high":
			if model["displayName"] != "Gemini Helium (High)" {
				t.Errorf("restored Helium label = %v", model["displayName"])
			}
		}
	}
	if probes.Load() != 0 {
		t.Fatalf("discovery made %d upstream requests", probes.Load())
	}

	manager.EnsureLazyAntigravityCatalog(t.Context(), "gemini-4-neon")
	svc.WaitAntigravityProbes()
	if probes.Load() != 1 {
		t.Errorf("first model request made %d catalog probes, want 1", probes.Load())
	}
	if got := levels("gemini-4-neon"); !slices.Equal(got, []string{"low", "high"}) {
		t.Errorf("live Neon discovery = %v", got)
	}
}

func TestAntigravityACPLazyRestartDiscoveryKeepsAliasedFamilies(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	cfg := &config.Config{OAuthModelAlias: map[string][]config.OAuthModelAlias{"antigravity": {
		{Name: "gemini-4-neon-xhigh", Alias: "gemini-4-neon", Fork: true, ForceMapping: true},
		{Name: "gemini-4-hydrogen-xhigh", Alias: "gemini-4-hydrogen", Fork: true, ForceMapping: true},
	}}}
	cfg.Antigravity.RefreshMode = "lazy"
	cfg.Antigravity.AICodeEndpointMode = "v1internal"
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	svc := &Service{cfg: cfg, coreManager: manager}
	handler := gemini.NewGeminiAPIHandler(&handlers.BaseAPIHandler{AuthManager: manager})
	now := antigravityNowFunc()
	register := func(name string, modelIDs ...string) {
		t.Helper()
		a := antigravityTestAuth(t.Name()+"-"+name, "http://127.0.0.1:1")
		a.Metadata["refresh_token"] = "fixture-" + name
		if len(modelIDs) == 0 {
			a.Metadata["expired"] = now.Add(-time.Hour).Format(time.RFC3339)
		} else {
			ids := make(map[string]struct{}, len(modelIDs))
			for _, id := range modelIDs {
				ids[id] = struct{}{}
			}
			a.Metadata[antigravityPersistedHintsMetaKey] = buildPersistedAntigravityCapabilityHintsValue(
				coreauth.AntigravityProjectID(a), effectiveAntigravityV1InternalEndpoint(a), antigravityModelCapabilityHints{
					ModelIDs:         ids,
					routeFingerprint: antigravityCapabilityRouteFingerprintWithAICode(a, "", resolveAntigravityModelUserAgent(a, cfg), cfg.Antigravity.AICodeEndpointMode),
					grantFingerprint: coreauth.AntigravityAuthGrantFingerprint(a),
					updatedAt:        now.Add(-time.Minute), expiresAt: now.Add(time.Hour),
				})
		}
		registered, err := manager.Register(t.Context(), a)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(a.ID) })
		svc.registerModelsForAuth(t.Context(), registered)
		svc.WaitAntigravityProbes()
	}
	names := func() []string {
		var got []string
		for _, model := range handler.AntigravityCatalogModels() {
			got = append(got, strings.TrimPrefix(model["name"].(string), "models/"))
		}
		return got
	}

	register("saved", "gemini-4-neon-low", "gemini-4-neon-medium", "gemini-4-neon-xhigh", "gemini-helium-low", "gemini-helium-high")
	want := []string{"gemini-4-neon-low", "gemini-4-neon-medium", "gemini-4-neon-xhigh", "gemini-helium-low", "gemini-helium-high"}
	if got := names(); !slices.Equal(got, want) {
		t.Fatalf("saved catalog = %v, want %v", got, want)
	}

	// An account with only the static catalog adds nothing, aliased or not.
	register("idle")
	if got := names(); !slices.Equal(got, want) {
		t.Fatalf("saved catalog beside an idle account = %v, want %v", got, want)
	}
}
