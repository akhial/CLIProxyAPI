package cliproxy

import (
	"testing"

	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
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
