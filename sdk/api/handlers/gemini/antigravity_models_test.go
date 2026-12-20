package gemini

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

func TestAntigravityModelsFiltersToSuffixedGeminiVariants(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	const (
		agProbedID = "antigravity-catalog-test-probed"
		agStaticID = "antigravity-catalog-test-static"
		geminiID   = "antigravity-catalog-test-gemini"
		codexID    = "antigravity-catalog-test-codex"
	)

	modelRegistry.RegisterClient(agProbedID, "antigravity", []*registry.ModelInfo{
		{ID: "gemini-helium", DisplayName: "Gemini Helium", ContextLength: 1048576, MaxCompletionTokens: 262144},
		{ID: "gemini-helium-xhigh", DisplayName: "Gemini Helium (XHigh)", ContextLength: 1048576, MaxCompletionTokens: 262144},
		{ID: "gemini-helium-high", DisplayName: "Gemini Helium (High)", ContextLength: 1048576, MaxCompletionTokens: 262144},
		{ID: "gemini-helium-medium", DisplayName: "Gemini Helium (Medium)", ContextLength: 1048576, MaxCompletionTokens: 262144},
		{ID: "gemini-helium-low", DisplayName: "Gemini Helium (Low)", ContextLength: 1048576, MaxCompletionTokens: 262144},
		{ID: "gemini-helium-tiered-high", DisplayName: "Gemini Helium (High)", ContextLength: 1048576, MaxCompletionTokens: 262144},
		{ID: "gemini-helium-tiered-xhigh", DisplayName: "Gemini Helium (XHigh)", ContextLength: 1048576, MaxCompletionTokens: 262144},
		{ID: "gemini-4-neon", DisplayName: "Gemini 4 Neon", ContextLength: 1048576, MaxCompletionTokens: 65536},
		{ID: "gemini-4-neon-high", DisplayName: "Gemini Neon (High)", ContextLength: 1048576, MaxCompletionTokens: 262144},
		{ID: "gemini-4-neon-low", DisplayName: "Gemini Neon (Low)", ContextLength: 1048576, MaxCompletionTokens: 262144},
		{ID: "gemini-3.8-flash-tiered", DisplayName: "Gemini 3.8 Flash (Tiered)", ContextLength: 1048576, MaxCompletionTokens: 65536},
		{ID: "gemini-3.5-flash-lite", DisplayName: "Gemini 3.5 Flash Lite", ContextLength: 1048576, MaxCompletionTokens: 65535},
		{ID: "gemini-nano-banana-3", DisplayName: "Nano Banana 3", ContextLength: 131072, MaxCompletionTokens: 65536},
		{ID: "gemini-pro-orchestrator-neon", DisplayName: "Orchestrator (Neon)", ContextLength: 1048576, MaxCompletionTokens: 262144},
		{ID: "gemini-4-hydrogen-sonar", DisplayName: "gemini-4-hydrogen-sonar", ContextLength: 1048576, MaxCompletionTokens: 65536},
		{ID: "claude-opus-5-5-high", DisplayName: "Claude Opus 5.5 (High)", ContextLength: 200000, MaxCompletionTokens: 64000},
		{ID: "gpt-oss-120b-medium", DisplayName: "GPT-OSS 120B (Medium)", ContextLength: 131072, MaxCompletionTokens: 32768},
	})
	// Unprobed cold-start lazy account registers singleton static fallback entries.
	modelRegistry.RegisterClient(agStaticID, "antigravity", []*registry.ModelInfo{
		{ID: "gemini-4-argon-high", DisplayName: "Gemini 4 Argon", ContextLength: 1048576, MaxCompletionTokens: 65536},
		{ID: "gemini-3.8-flash-high", DisplayName: "Gemini 3.8 Flash", ContextLength: 1048576, MaxCompletionTokens: 65536},
	})
	// Models from other providers must not leak into the Antigravity catalog.
	modelRegistry.RegisterClient(geminiID, "gemini", []*registry.ModelInfo{
		{ID: "gemini-9-other-low", DisplayName: "Gemini 9 Other (Low)"},
		{ID: "gemini-9-other-high", DisplayName: "Gemini 9 Other (High)"},
	})
	modelRegistry.RegisterClient(codexID, "codex", []*registry.ModelInfo{
		{ID: "gpt-6.3-astra", DisplayName: "GPT-6.3 Astra"},
	})
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(agProbedID)
		modelRegistry.UnregisterClient(agStaticID)
		modelRegistry.UnregisterClient(geminiID)
		modelRegistry.UnregisterClient(codexID)
	})

	handler := NewGeminiAPIHandler(&handlers.BaseAPIHandler{})
	router := gin.New()
	router.GET("/antigravity/v1beta/models", handler.AntigravityModels)
	router.GET("/antigravity/v1beta/models/*action", handler.AntigravityGetHandler)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/antigravity/v1beta/models?pageSize=1000", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Models []struct {
			Name                       string   `json:"name"`
			DisplayName                string   `json:"displayName"`
			InputTokenLimit            int      `json:"inputTokenLimit"`
			OutputTokenLimit           int      `json:"outputTokenLimit"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	gotNames := make([]string, 0, len(resp.Models))
	for _, m := range resp.Models {
		gotNames = append(gotNames, m.Name)
		if len(m.SupportedGenerationMethods) == 0 {
			t.Errorf("model %s missing supportedGenerationMethods", m.Name)
		}
	}
	wantNames := []string{
		"models/gemini-4-neon-low",
		"models/gemini-4-neon-high",
		"models/gemini-helium-low",
		"models/gemini-helium-medium",
		"models/gemini-helium-high",
		"models/gemini-helium-xhigh",
	}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("models = %v, want %v", gotNames, wantNames)
	}
	if resp.Models[5].DisplayName != "Gemini Helium (XHigh)" || resp.Models[5].OutputTokenLimit != 262144 {
		t.Fatalf("gemini-helium-xhigh metadata = %+v", resp.Models[5])
	}

	// GET single model returns 200 for included Antigravity variant and 404 for filtered models.
	recGet := httptest.NewRecorder()
	router.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/antigravity/v1beta/models/gemini-helium-xhigh", nil))
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET gemini-helium-xhigh status = %d, want 200; body=%s", recGet.Code, recGet.Body.String())
	}
	recMiss := httptest.NewRecorder()
	router.ServeHTTP(recMiss, httptest.NewRequest(http.MethodGet, "/antigravity/v1beta/models/gemini-helium", nil))
	if recMiss.Code != http.StatusNotFound {
		t.Fatalf("GET bare gemini-helium status = %d, want 404; body=%s", recMiss.Code, recMiss.Body.String())
	}
}

func TestFilterAntigravityCatalogModelsColdStartKeepsSingletons(t *testing.T) {
	got := FilterAntigravityCatalogModels([]*registry.ModelInfo{
		{ID: "gemini-4-neon-xhigh", DisplayName: "Gemini 4 Neon", ContextLength: 1048576, MaxCompletionTokens: 65536},
		{ID: "gemini-4-carbon-high", DisplayName: "Gemini 4 Carbon", ContextLength: 1048576, MaxCompletionTokens: 65536},
		{ID: "claude-opus-5-5-high", DisplayName: "Claude Opus 5.5 (High)"},
		{ID: "gemini-3.8-flash-tiered", DisplayName: "Gemini 3.8 Flash (Tiered)"},
	})
	gotNames := make([]string, 0, len(got))
	for _, m := range got {
		name, _ := m["name"].(string)
		gotNames = append(gotNames, name)
	}
	wantNames := []string{
		"models/gemini-4-carbon-high",
		"models/gemini-4-neon-xhigh",
	}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("cold-start models = %v, want %v", gotNames, wantNames)
	}
}

func TestAntigravityDiscoveryCombinesRestoredAccounts(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	const family = "gemini-4-neon"
	for id, levels := range map[string][]string{
		"discovery-a": {"low", "high"},
		"discovery-b": {"medium", "high", "xhigh"},
	} {
		reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{
			{ID: family, Name: family, DisplayName: family, AntigravityDiscoveryLevels: levels},
		})
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}
	handler := NewGeminiAPIHandler(&handlers.BaseAPIHandler{})
	var names []string
	for _, model := range handler.AntigravityCatalogModels() {
		names = append(names, model["name"].(string))
	}
	want := []string{"models/gemini-4-neon-low", "models/gemini-4-neon-medium", "models/gemini-4-neon-high", "models/gemini-4-neon-xhigh"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("combined catalog = %v, want %v", names, want)
	}

	router := gin.New()
	router.GET("/antigravity/v1beta/models/*action", handler.AntigravityGetHandler)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/antigravity/v1beta/models/gemini-4-neon-xhigh", nil))
	var model struct{ Name, DisplayName string }
	if err := json.Unmarshal(rec.Body.Bytes(), &model); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || model.Name != want[3] || model.DisplayName != "Gemini 4 Neon (XHigh)" {
		t.Fatalf("restored variant lookup returned %d %s", rec.Code, rec.Body)
	}
}
