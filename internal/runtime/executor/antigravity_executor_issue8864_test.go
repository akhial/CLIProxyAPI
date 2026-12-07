package executor

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityConvertStreamChunksToNonStreamIssue8864_PreservesTerminalFinishReason(t *testing.T) {
	exec := &AntigravityExecutor{}

	t.Run("trailing FINISH_REASON_UNSPECIFIED does not overwrite MAX_TOKENS", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial answer"}]},"finishReason":"MAX_TOKENS"}],"modelVersion":"gemini-3-pro","responseId":"resp-8864-1"}}`),
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"FINISH_REASON_UNSPECIFIED"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "MAX_TOKENS" {
			t.Fatalf("finishReason = %q, want MAX_TOKENS; out=%s", got, out)
		}
	})

	t.Run("trailing string zero does not overwrite MALFORMED_FUNCTION_CALL and preserves zero-output detection", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"modelVersion":"gemini-3-pro","responseId":"resp-8864-2"}}`),
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"0"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":0,"totalTokenCount":10}}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "MALFORMED_FUNCTION_CALL" {
			t.Fatalf("finishReason = %q, want MALFORMED_FUNCTION_CALL; out=%s", got, out)
		}
		fr, _, zeroOutput := helps.CheckGeminiZeroOutputNonStream(sdktranslator.FormatClaude, out, true)
		if !zeroOutput || fr != "MALFORMED_FUNCTION_CALL" {
			t.Fatalf("CheckGeminiZeroOutputNonStream() = (%q, %v), want (MALFORMED_FUNCTION_CALL, true); out=%s", fr, zeroOutput, out)
		}
	})

	t.Run("trailing numeric zero does not overwrite SAFETY", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"blocked"}]},"finishReason":"SAFETY"}]}}`),
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "SAFETY" {
			t.Fatalf("finishReason = %q, want SAFETY; out=%s", got, out)
		}
	})

	t.Run("trailing snake_case FINISH_REASON_UNSPECIFIED does not overwrite STOP", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}]}}`),
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finish_reason":"FINISH_REASON_UNSPECIFIED"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "STOP" {
			t.Fatalf("finishReason = %q, want STOP; out=%s", got, out)
		}
		if ojson.GetBytes(out, "response.candidates.0.finish_reason").Exists() {
			t.Fatalf("unexpected snake_case finish_reason in output: %s", out)
		}
	})

	t.Run("trailing CONTINUATION does not overwrite prior terminal finishReason", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}]}}`),
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"CONTINUATION"}]}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "STOP" {
			t.Fatalf("finishReason = %q, want STOP; out=%s", got, out)
		}
	})

	t.Run("same-chunk placeholder alias does not overwrite terminal finishReason", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"MAX_TOKENS","finish_reason":"FINISH_REASON_UNSPECIFIED"}]}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "MAX_TOKENS" {
			t.Fatalf("finishReason = %q, want MAX_TOKENS; out=%s", got, out)
		}
	})

	t.Run("placeholder-only stream clears residual finishReason from template", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			reason string
		}{
			{name: "unspecified", reason: `"FINISH_REASON_UNSPECIFIED"`},
			{name: "string_zero", reason: `"0"`},
			{name: "numeric_zero", reason: `0`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				chunks := [][]byte{
					[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":` + tc.reason + `}]}}`),
				}
				out := exec.convertStreamChunksToNonStream(chunks)
				if fr := ojson.GetBytes(out, "response.candidates.0.finishReason"); fr.Exists() {
					t.Fatalf("expected placeholder finishReason to be cleared, got %s; out=%s", fr.Raw, out)
				}
			})
		}
	})

	t.Run("control preserves CONTINUATION when no prior terminal finishReason exists", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part 1"}]}}]}}`),
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"CONTINUATION","continuationToken":"tok-8864"}]}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "CONTINUATION" {
			t.Fatalf("finishReason = %q, want CONTINUATION; out=%s", got, out)
		}
		if got := ojson.GetBytes(out, "response.candidates.0.continuationToken").String(); got != "tok-8864" {
			t.Fatalf("continuationToken = %q, want tok-8864; out=%s", got, out)
		}
	})
}

func TestAntigravityConvertStreamChunksToNonStreamIssue8864_PreservesRoleOnEmptyOrNullTrailingChunk(t *testing.T) {
	exec := &AntigravityExecutor{}

	for _, tc := range []struct {
		name     string
		roleJSON string
	}{
		{name: "empty_string", roleJSON: `""`},
		{name: "null_value", roleJSON: `null`},
		{name: "whitespace_only", roleJSON: `"   "`},
		{name: "non_string_number", roleJSON: `123`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunks := [][]byte{
				[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]}}]}}`),
				[]byte(`{"response":{"candidates":[{"content":{"role":` + tc.roleJSON + `,"parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}}`),
			}
			out := exec.convertStreamChunksToNonStream(chunks)
			roleRes := ojson.GetBytes(out, "response.candidates.0.content.role")
			if roleRes.Type != ojson.String || roleRes.String() != "model" {
				t.Fatalf("candidates.0.content.role = (%v, %q), want (String, %q); out=%s", roleRes.Type, roleRes.String(), "model", out)
			}
		})
	}
}
