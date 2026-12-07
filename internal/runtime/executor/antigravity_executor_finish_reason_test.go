package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// antigravityNoFinishReasonSSE mirrors a real upstream stream captured from
// cloudcode-pa: a single tool-call chunk that carries usageMetadata but never
// emits finishReason.
const antigravityNoFinishReasonSSE = `data: {"response":{"candidates":[{"content":{"parts":[{"thoughtSignature":"CqcECqQEARFNMg8iZ3xVniKaulgBlzhJJDlc","functionCall":{"name":"bash","args":{"command":"ls -la .."},"id":"call_524881"}}],"role":"model"}}],"modelVersion":"gemini-3.7-flash","responseId":"resp-nofr","usageMetadata":{"promptTokenCount":153609,"candidatesTokenCount":17,"totalTokenCount":153720,"thoughtsTokenCount":94}}}
`

func newAntigravityNoFinishReasonServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, antigravityNoFinishReasonSSE)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}))
}

func collectAntigravityStream(t *testing.T, baseURL string, sourceFormat, responseFormat sdktranslator.Format, payload string) [][]byte {
	t.Helper()
	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{},
		RequestRetry: 1,
	})
	result, errExecute := executor.ExecuteStream(context.Background(), &cliproxyauth.Auth{
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-1",
		},
		Attributes: map[string]string{"base_url": baseURL},
	}, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: []byte(payload),
	}, cliproxyexecutor.Options{
		SourceFormat:   sourceFormat,
		ResponseFormat: responseFormat,
		Stream:         true,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}
	var chunks [][]byte
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream error: %v", chunk.Err)
		}
		chunks = append(chunks, chunk.Payload)
	}
	if len(chunks) == 0 {
		t.Fatal("expected at least one chunk")
	}
	return chunks
}

func TestAntigravityAssemblyReplacesOnlyContentParts(t *testing.T) {
	for _, metadata := range []string{
		`"groundingMetadata":{"webSearchQueries":[]}`,
		`"marker":"__cpa_parts_placeholder__"`,
	} {
		t.Run(metadata, func(t *testing.T) {
			raw := []byte(`{"response":{"candidates":[{` + metadata + `,"content":{"role":"model","parts":[]},"finishReason":"STOP"}]}}`)
			exec := &AntigravityExecutor{}
			first := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"hello"}]}}]}}`)
			out := exec.convertStreamChunksToNonStream([][]byte{first, raw})
			if !ojson.ValidBytes(out) || ojson.GetBytes(out, "response.candidates.0.content.parts.0.text").String() != "hello" {
				t.Fatalf("assembled parts replaced the wrong value: %s", out)
			}
			before := ojson.GetBytes(raw, "response.candidates.0")
			after := ojson.GetBytes(out, "response.candidates.0")
			if before.Get("groundingMetadata").Raw != after.Get("groundingMetadata").Raw ||
				before.Get("marker").Raw != after.Get("marker").Raw {
				t.Fatalf("assembly changed unrelated metadata: %s", out)
			}
		})
	}
}

func TestAntigravityAssemblyPreservesGroundingMetadataFromEarlierChunk(t *testing.T) {
	exec := &AntigravityExecutor{}
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Search result answer."}]},"groundingMetadata":{"webSearchQueries":["example query"],"groundingChunks":[{"web":{"uri":"https://example.com","title":"Example"}}],"groundingSupports":[{"segment":{"startIndex":0,"endIndex":6},"groundingChunkIndices":[0]}]}}],"modelVersion":"gemini-3-pro","responseId":"resp-ground-1"}}`),
		[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17}}}`),
	}

	out := exec.convertStreamChunksToNonStream(chunks)
	grounding := ojson.GetBytes(out, "response.candidates.0.groundingMetadata")
	if !grounding.Exists() {
		t.Fatalf("assembled response dropped groundingMetadata from earlier chunk: %s", out)
	}
	if got := grounding.Get("webSearchQueries.0").String(); got != "example query" {
		t.Fatalf("grounding web search query = %q, want %q; out=%s", got, "example query", out)
	}
	if got := grounding.Get("groundingChunks.0.web.uri").String(); got != "https://example.com" {
		t.Fatalf("grounding chunk URI = %q, want %q; out=%s", got, "https://example.com", out)
	}
	groundingIndex := grounding.Get("groundingSupports.0.groundingChunkIndices.0")
	if !groundingIndex.Exists() || groundingIndex.Raw != "0" {
		t.Fatalf("grounding support index = %q, want 0; out=%s", groundingIndex.Raw, out)
	}
}

func TestAntigravityReasoningReplayMarkCleanEOFRequiresObservedCandidate(t *testing.T) {
	internalcache.ClearAntigravityReasoningReplayCache()
	t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

	scope := antigravityReasoningReplayScope{modelName: "gemini-3.8-flash-high", sessionKey: "session:mark-clean-eof-empty"}
	existing := []byte(`{"type":"thought_signature","contentIndex":1,"partIndex":0,"thoughtSignature":"existing-signature-123456789"}`)
	internalcache.CacheAntigravityReasoningReplayItems(scope.modelName, scope.sessionKey, [][]byte{existing})

	reqPayload := []byte(`{"sessionId":"mark-clean-eof-empty","request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
	acc := newAntigravityReasoningReplayAccumulator(scope, reqPayload)
	acc.ObserveSSELine([]byte(`data: {"response":{"usageMetadata":{"promptTokenCount":10}}}`))
	acc.MarkCleanEOF()
	acc.Commit(context.Background())

	if items, ok := internalcache.GetAntigravityReasoningReplayItems(scope.modelName, scope.sessionKey); !ok || len(items) != 1 {
		t.Fatalf("MarkCleanEOF without observed candidate must not commit or wipe existing cache, got ok=%v items=%d", ok, len(items))
	}
}
