package auth

import (
	"slices"
	"testing"
)

// fetchAvailableModels names the image model agy's generate_image uses in
// imageGenerationModelIds; it is kept with the tiers and survives persistence.
func TestParseAntigravityImageGenerationModelIDs(t *testing.T) {
	raw := `{
		"models": {"gemini-nano-banana-3": {"model": "MODEL_PLACEHOLDER_M600"}},
		"imageGenerationModelIds": ["Gemini-Nano-Banana-3", "gemini-3.1-flash-image"],
		"tieredModelIds": {"flash": ["gemini-4-hydrogen-tiered-high"]}
	}`
	hints, ok := ParseAntigravityModelCapabilityHints([]byte(raw))
	if !ok || hints.TieredModelIDs == nil {
		t.Fatalf("parse = %v, tiers %#v", ok, hints.TieredModelIDs)
	}
	want := []string{"gemini-nano-banana-3", "gemini-3.1-flash-image"}
	if !slices.Equal(hints.TieredModelIDs.ImageGeneration, want) {
		t.Fatalf("ImageGeneration = %#v, want %#v", hints.TieredModelIDs.ImageGeneration, want)
	}
	persisted := BuildPersistedAntigravityCapabilityHints("proj-image", AntigravityModelBaseURLDaily, hints)
	restored, okRestore := ParsePersistedAntigravityCapabilityHints(map[string]any{
		AntigravityPersistedHintsMetaKey: persisted,
	}, "proj-image", AntigravityModelBaseURLDaily)
	if !okRestore || restored.TieredModelIDs == nil || !slices.Equal(restored.TieredModelIDs.ImageGeneration, want) {
		t.Fatalf("persisted ImageGeneration = %#v (ok=%v)", restored.TieredModelIDs, okRestore)
	}

	imageOnly, ok := ParseAntigravityModelCapabilityHints([]byte(`{"models":{},"imageGenerationModelIds":["gemini-nano-banana-3"]}`))
	if !ok || imageOnly.TieredModelIDs == nil || !slices.Equal(imageOnly.TieredModelIDs.ImageGeneration, want[:1]) {
		t.Fatalf("image-only catalog tiers = %#v (ok=%v)", imageOnly.TieredModelIDs, ok)
	}
	malformed, ok := ParseAntigravityModelCapabilityHints([]byte(`{"models":{},"imageGenerationModelIds":"x","tieredModelIds":{"flash":["gemini-3-flash"]}}`))
	if !ok || malformed.TieredModelIDs == nil || len(malformed.TieredModelIDs.ImageGeneration) != 0 || len(malformed.TieredModelIDs.Flash) != 1 {
		t.Fatalf("malformed image list must only drop image models: %#v (ok=%v)", malformed.TieredModelIDs, ok)
	}
}
