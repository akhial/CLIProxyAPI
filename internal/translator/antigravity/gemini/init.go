package gemini

import (
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func init() {
	sdktranslator.Default().RegisterFirstChunkOriginalStream(
		sdktranslator.FormatGemini,
		sdktranslator.FormatAntigravity,
		ConvertGeminiRequestToAntigravity,
		sdktranslator.ResponseTransform{
			Stream:     ConvertAntigravityResponseToGemini,
			NonStream:  ConvertAntigravityResponseToGeminiNonStream,
			TokenCount: GeminiTokenCount,
		},
	)
}
