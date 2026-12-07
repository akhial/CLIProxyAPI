package executor

import (
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
)

func TestAntigravityFinalOwnershipChecksSystemInstructionsWithoutScanningApplicationData(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)
	sig := signaturetest.AntigravityCAQSWithChannel(32)
	cache.RecordAntigravityCredentialSignatureContext(t.Context(), "issuing-account", sig)
	other := cache.WithSignatureCacheScope(t.Context(), "other-account")
	owner := cache.WithSignatureCacheScope(t.Context(), "issuing-account")
	for _, payload := range []string{
		`{"systemInstruction":{"parts":[{"text":"instruction","thoughtSignature":"` + sig + `"}]}}`,
		`{"request":{"system_instruction":{"parts":[{"function_call":{"name":"f","thought_signature":"` + sig + `"}}]}}}`,
		`{"request":{"systemInstruction":{"parts":[{"extraContent":{"google":{"thought_signature":"` + sig + `"}}}]},"systemInstruction":{"parts":[{"text":"duplicate key"}]}}}`,
	} {
		if err := validateAntigravityPostFinalizeRequest(other, nil, ojson.NewDocString(payload)); err == nil {
			t.Fatalf("current account did not own finalized instruction signature: %s", payload)
		}
		if err := validateAntigravityPostFinalizeRequest(owner, nil, ojson.NewDocString(payload)); err != nil {
			t.Fatalf("verified instruction signature was rejected: %v", err)
		}
	}
	data := `{"request":{"system_instruction":{"parts":[{"function_call":{"name":"f","args":{"thought_signature":"application data"}}},{"functionResponse":{"response":{"thoughtSignature":"application data"}}}]},"tools":[{"functionDeclarations":[{"parameters":{"properties":{"thoughtSignature":{"type":"string"}}}}]}]}}`
	if err := validateAntigravityPostFinalizeRequest(other, nil, ojson.NewDocString(data)); err != nil {
		t.Fatalf("tool data or schema was misclassified as signature metadata: %v", err)
	}
}

func TestAntigravityExecutor401RefreshReturnsRequestStop(t *testing.T) {
	original := statusErr{code: http.StatusForbidden, msg: "stop while refreshing", requestStop: true}
	got, ok := antigravity401RefreshErrorToReturn(original)
	if !ok || got == nil || got.Error() != original.Error() {
		t.Fatalf("refresh policy stop became the previous unauthorized response: (%v, %t)", got, ok)
	}
}
