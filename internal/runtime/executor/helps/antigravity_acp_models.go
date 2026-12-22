package helps

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// acpFallbackImageModel is the image model API-key agy asks for.
const acpFallbackImageModel = "gemini-3.1-flash-image"

// API-key agy has no account catalog, so where native agy (OAuth) picks a
// model from fetchAvailableModels it asks for a built-in fallback instead:
// subagent tiers resolve to tieredModelIds.<tier>[0] and generate_image to
// imageGenerationModelIds[0] natively.
var antigravityACPFallbackModels = []struct {
	id    string
	slots func(*auth.AntigravityTieredModelConfig) []string
}{
	{"gemini-3.1-flash-lite", func(c *auth.AntigravityTieredModelConfig) []string { return c.FlashLite }},
	{"gemini-3.1-flash-lite-preview", func(c *auth.AntigravityTieredModelConfig) []string { return c.FlashLite }},
	{"gemini-3.8-flash", func(c *auth.AntigravityTieredModelConfig) []string { return c.Flash }},
	{acpFallbackImageModel, func(c *auth.AntigravityTieredModelConfig) []string { return c.ImageGeneration }},
}

// AntigravityACPFallbackModelIDs lists the model IDs API-key agy asks for in
// place of an account catalog entry.
func AntigravityACPFallbackModelIDs() []string {
	ids := make([]string, 0, len(antigravityACPFallbackModels))
	for _, entry := range antigravityACPFallbackModels {
		ids = append(ids, entry.id)
	}
	return ids
}

// AntigravityACPCatalogModel returns the account catalog model native agy uses
// where API-key agy asked for the fallback model requested, or "" when requested
// is not a fallback or the catalog has no matching entry.
func AntigravityACPCatalogModel(requested string, tiered *auth.AntigravityTieredModelConfig) string {
	if tiered == nil {
		return ""
	}
	requested = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(requested), "models/"))
	for _, entry := range antigravityACPFallbackModels {
		if entry.id != requested {
			continue
		}
		for _, id := range entry.slots(tiered) {
			if id = strings.TrimSpace(id); id != "" {
				return id
			}
		}
		return ""
	}
	return ""
}

// antigravityACPImageModel returns the model for a generate_image call that
// asked for requested: requested itself when the account catalog lists it for
// image generation, else the catalog's image model, else agy's fallback.
func antigravityACPImageModel(requested string, tiered *auth.AntigravityTieredModelConfig) string {
	requested = strings.TrimPrefix(strings.TrimSpace(requested), "models/")
	if tiered != nil {
		for _, id := range tiered.ImageGeneration {
			if strings.EqualFold(strings.TrimSpace(id), requested) {
				return requested
			}
		}
	}
	if target := AntigravityACPCatalogModel(acpFallbackImageModel, tiered); target != "" {
		return target
	}
	return acpFallbackImageModel
}
