package gemini

import (
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Register a model-only response translator and a request normalizer for Gemini→Gemini.
// The request converter ensures missing or invalid roles are normalized to valid values.
func init() {
	sdktranslator.Default().RegisterModelOnlyResponse(
		sdktranslator.FormatGemini,
		sdktranslator.FormatGemini,
		ConvertGeminiRequestToGemini,
		sdktranslator.ResponseTransform{
			Stream:     PassthroughGeminiResponseStream,
			NonStream:  PassthroughGeminiResponseNonStream,
			TokenCount: GeminiTokenCount,
		},
	)
}
