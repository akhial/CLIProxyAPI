package chat_completions

import (
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func init() {
	sdktranslator.Default().RegisterFirstChunkOriginalStream(
		sdktranslator.FormatOpenAI,
		sdktranslator.FormatAntigravity,
		nil,
		sdktranslator.ResponseTransform{
			Stream:    ConvertAntigravityResponseToOpenAI,
			NonStream: ConvertAntigravityResponseToOpenAINonStream,
		},
	)
	sdktranslator.RegisterRequestEnvelope(
		sdktranslator.FormatOpenAI,
		sdktranslator.FormatAntigravity,
		ConvertOpenAIRequestEnvelopeToAntigravity,
	)
}
