package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// A lapsed account is disabled, its subscription is renewed, and it is enabled
// again: nothing recorded while it was lapsed may keep the models it regained away.
func TestAntigravityReenableAfterRenewalRestoresModels(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	var renewed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if renewed.Load() {
			_, _ = w.Write([]byte(`{"models":{"gemini-4-neon-low":{},"gemini-4-neon-xhigh":{},"gemini-helium-low":{},"gemini-helium-high":{}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"models":{"gemini-4-neon-disabled":{},"gemini-helium-low":{},"gemini-helium-high":{}}}`))
	}))
	t.Cleanup(server.Close)

	cfg := &config.Config{OAuthModelAlias: map[string][]config.OAuthModelAlias{"antigravity": {
		{Name: "gemini-4-neon-xhigh", Alias: "gemini-4-neon", Fork: true, ForceMapping: true},
	}}}
	cfg.Antigravity.RefreshMode = "lazy"
	cfg.Antigravity.SingleAccount = true
	cfg.Antigravity.AICodeEndpointMode = "v1internal"
	authDir := t.TempDir()
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(authDir)
	manager := coreauth.NewManager(store, nil, nil)
	manager.SetConfig(cfg)
	svc := &Service{cfg: cfg, coreManager: manager}
	manager.SetLazyAntigravityCatalogResolver(svc.ensureLazyAntigravityCatalog)

	lapsed := antigravityTestAuth("antigravity-renewal.json", server.URL)
	lapsed.FileName = lapsed.ID
	lapsed.Metadata["type"] = "antigravity"
	lapsed.Metadata["refresh_token"] = "fixture-renewal"
	// In its grace period: an ended account is not discovered at all.
	lapsed.Metadata[coreauth.MetadataSubscriptionEndsAt] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	registered, err := manager.Register(t.Context(), lapsed)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(lapsed.ID) })
	svc.registerModelsForAuth(t.Context(), registered)
	discover := func(model string) {
		manager.EnsureLazyAntigravityCatalog(t.Context(), model)
		svc.WaitAntigravityProbes()
	}
	discover("gemini-helium")
	offers := func(model string) bool { return GlobalModelRegistry().ClientSupportsModel(lapsed.ID, model) }
	if offers("gemini-4-neon") || !offers("gemini-helium") {
		t.Fatalf("lapsed catalog: neon=%t helium=%t, want false, true", offers("gemini-4-neon"), offers("gemini-helium"))
	}

	setDisabled := func(disabled bool) *coreauth.Auth {
		t.Helper()
		updated, committed, errModify := manager.Modify(context.Background(), lapsed.ID, 0, func(a *coreauth.Auth) error {
			sdkauth.SetCredentialDisabled(a, disabled)
			return nil
		})
		if errModify != nil || !committed {
			t.Fatalf("Modify(disabled=%t) = %t, %v", disabled, committed, errModify)
		}
		svc.registerModelsForAuth(t.Context(), updated)
		return updated
	}
	setDisabled(true)
	renewed.Store(true)
	enabled := setDisabled(false)

	if _, ok := coreauth.SubscriptionEndsAt(enabled); ok {
		t.Error("the past subscription end survived enabling the account")
	}
	if raw, errRead := os.ReadFile(filepath.Join(authDir, lapsed.ID)); errRead != nil {
		t.Errorf("read auth file: %v", errRead)
	} else if strings.Contains(string(raw), coreauth.MetadataSubscriptionEndsAt) || strings.Contains(string(raw), "neon-disabled") {
		t.Errorf("auth file still holds the lapsed state: %s", raw)
	}

	discover("gemini-4-neon")
	if !offers("gemini-4-neon") || !offers("gemini-4-neon-xhigh") {
		t.Error("renewed account does not offer Neon after discovery")
	}
	var neon int
	for _, model := range gemini.NewGeminiAPIHandler(&handlers.BaseAPIHandler{AuthManager: manager}).AntigravityCatalogModels() {
		if strings.HasPrefix(model["name"].(string), "models/gemini-4-neon-") {
			neon++
		}
	}
	if neon != 2 {
		t.Errorf("gateway lists %d Neon variants, want 2", neon)
	}
}
