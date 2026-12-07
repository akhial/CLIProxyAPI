package executor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityCompactionRejectsIncompleteSummary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Truncated summary"}],"role":"model"},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"thoughtsTokenCount":10,"totalTokenCount":130,"cachedContentTokenCount":40}}}`))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{Antigravity: config.AntigravityConfig{}, RequestRetry: 1})
	auth := &cliproxyauth.Auth{
		ID:       "antigravity-auth-incomplete-test",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "test-token",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "test-proj",
		},
		Attributes: map[string]string{"base_url": server.URL},
	}
	payload := []byte(`{"model":"gemini-3.7-flash","input":[{"type":"message","role":"user","content":"context"}]}`)

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			options := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAIResponse,
				ResponseFormat: sdktranslator.FormatOpenAIResponse,
				Alt:            "responses/compact",
				Stream:         stream,
			}
			requestPayload := payload
			if stream {
				options.Alt = ""
				requestPayload = []byte(`{"model":"gemini-3.7-flash","input":[{"type":"message","role":"user","content":"context"},{"type":"compaction_trigger"}]}`)
				result, errExecute := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-3.7-flash", Payload: requestPayload}, options)
				if errExecute == nil {
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							errExecute = chunk.Err
						}
					}
				}
				if errExecute == nil {
					t.Fatal("expected incomplete summary to be rejected")
				}
				return
			}
			if _, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-3.7-flash", Payload: requestPayload}, options); errExecute == nil {
				t.Fatal("expected incomplete summary to be rejected")
			}
		})
	}
}
