package interactions

import (
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func init() {
	sdktranslator.Default().RegisterFirstChunkOriginalStream(
		sdktranslator.FormatInteractions,
		sdktranslator.FormatAntigravity,
		ConvertInteractionsRequestToAntigravity,
		sdktranslator.ResponseTransform{
			Stream:    ConvertAntigravityResponseToInteractions,
			NonStream: ConvertAntigravityResponseToInteractionsNonStream,
		},
	)
}
