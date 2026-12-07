package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func runAntigravityStreamDisconnectCase(t *testing.T, ssePayload string, marker string) usage.Record {
	t.Helper()

	authID := t.Name()
	capture := &antigravityUsageCapture{authID: authID, records: make(chan usage.Record, 4)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name(), antigravityUsageNoop{})
	})

	upstreamClosed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+ssePayload+"\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-upstreamClosed:
		}
	}))
	defer func() {
		close(upstreamClosed)
		server.Close()
	}()

	deliveryCtx, finishDelivery := usage.WithStreamDelivery(context.Background())
	ctx, cancel := context.WithTimeout(deliveryCtx, 5*time.Second)
	defer cancel()

	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{},
		RequestRetry: 1,
	})
	auth := &cliproxyauth.Auth{
		ID: authID,
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-1",
		},
		Attributes: map[string]string{"base_url": server.URL},
	}

	result, errExecute := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: []byte(`{"model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
		Stream:         true,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}

	delivered := false
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream error before disconnect: %v", chunk.Err)
		}
		if bytes.Contains(chunk.Payload, []byte(marker)) {
			delivered = true
			finishDelivery(context.Canceled)
			cancel()
			break
		}
	}
	if !delivered {
		t.Fatalf("expected chunk containing %q before cancellation", marker)
	}

	select {
	case record := <-capture.records:
		return record
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for usage record")
		return usage.Record{}
	}
}

func TestAntigravityStreamIssue8756_ReplayTerminalChecks(t *testing.T) {
	tests := []struct {
		name         string
		payload      string
		wantTerminal bool
	}{
		{
			name:         "snake_case_stop",
			payload:      `{"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finish_reason":"STOP"}]}}`,
			wantTerminal: true,
		},
		{
			name:         "candidate_1_stop",
			payload:      `{"response":{"candidates":[{"content":{"parts":[{"text":"c0"}]}},{"content":{"parts":[{"text":"c1"}]},"finishReason":"STOP"}]}}`,
			wantTerminal: true,
		},
		{
			name:         "unspecified_non_terminal",
			payload:      `{"response":{"candidates":[{"content":{"parts":[{"text":"mid"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}]}}`,
			wantTerminal: false,
		},
		{
			name:         "zero_string_non_terminal",
			payload:      `{"response":{"candidates":[{"content":{"parts":[{"text":"mid"}]},"finishReason":"0"}]}}`,
			wantTerminal: false,
		},
		{
			name:         "zero_number_non_terminal",
			payload:      `{"response":{"candidates":[{"content":{"parts":[{"text":"mid"}]},"finish_reason":0}]}}`,
			wantTerminal: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			acc := newAntigravityReasoningReplayAccumulator(antigravityReasoningReplayScope{modelName: "gemini-3-flash", sessionKey: "scope-8756"}, nil)
			acc.ObserveSSELine([]byte("data: " + tc.payload))
			if acc.terminal != tc.wantTerminal {
				t.Fatalf("replayAccumulator.terminal = %t, want %t", acc.terminal, tc.wantTerminal)
			}
			gotCommit := antigravityStreamChunksHaveTerminalCommitEvent([][]byte{[]byte("data: " + tc.payload + "\n\n")})
			if gotCommit != tc.wantTerminal {
				t.Fatalf("antigravityStreamChunksHaveTerminalCommitEvent = %t, want %t", gotCommit, tc.wantTerminal)
			}
		})
	}
}
