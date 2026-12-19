package api

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestServerAntigravityV1BetaModelsRoute(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	const (
		agClientID    = "server-antigravity-route-test-ag"
		otherClientID = "server-antigravity-route-test-gemini"
	)
	modelRegistry.RegisterClient(agClientID, "antigravity", []*registry.ModelInfo{
		{ID: "gemini-helium", DisplayName: "Gemini Helium"},
		{ID: "gemini-helium-low", DisplayName: "Gemini Helium (Low)", ContextLength: 1048576, MaxCompletionTokens: 262144},
		{ID: "gemini-helium-xhigh", DisplayName: "Gemini Helium (XHigh)", ContextLength: 1048576, MaxCompletionTokens: 262144},
		{ID: "gemini-4-argon-high", DisplayName: "Gemini 4 Argon", ContextLength: 1048576, MaxCompletionTokens: 65536},
		{ID: "claude-opus-5-5-high", DisplayName: "Claude Opus 5.5 (High)"},
	})
	modelRegistry.RegisterClient(otherClientID, "gemini", []*registry.ModelInfo{
		{ID: "gemini-9-direct-low", DisplayName: "Gemini 9 Direct (Low)"},
		{ID: "gemini-9-direct-high", DisplayName: "Gemini 9 Direct (High)"},
	})
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(agClientID)
		modelRegistry.UnregisterClient(otherClientID)
	})

	server := newTestServer(t)

	// Unauthenticated requests must be rejected.
	unauthRec := httptest.NewRecorder()
	server.engine.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/antigravity/v1beta/models?pageSize=1000", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401; body=%s", unauthRec.Code, unauthRec.Body.String())
	}

	// Gateway discovery uses Authorization: Bearer <AGY_LLM_GATEWAY_API_KEY>.
	req := httptest.NewRequest(http.MethodGet, "/antigravity/v1beta/models?pageSize=1000", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	server.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, rec.Body.String())
	}
	gotNames := make([]string, 0, len(resp.Models))
	for _, m := range resp.Models {
		gotNames = append(gotNames, m.Name)
	}
	wantNames := []string{
		"models/gemini-helium-low",
		"models/gemini-helium-xhigh",
	}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("models = %v, want %v", gotNames, wantNames)
	}
}
