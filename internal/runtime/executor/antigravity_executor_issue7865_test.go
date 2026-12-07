package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func newIssue7865TestAuth(id string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       id,
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token":  "token-" + id,
			"refresh_token": "refresh-" + id,
			"project_id":    "project-1",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
}

func captureAntigravityCountTokensBody(t *testing.T, cfg *config.Config, authID string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) []byte {
	t.Helper()

	var capturedBody []byte
	var capturedPath string
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		capturedPath = r.URL.Path
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			return nil, errRead
		}
		capturedBody = append([]byte(nil), body...)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"totalTokens":42}`)),
		}, nil
	}))

	exec := NewAntigravityExecutor(cfg)
	if _, errCount := exec.CountTokens(ctx, newIssue7865TestAuth(authID), req, opts); errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	if capturedPath != antigravityCountTokensPath {
		t.Fatalf("request path = %q, want %q", capturedPath, antigravityCountTokensPath)
	}
	if len(capturedBody) == 0 {
		t.Fatal("countTokens upstream body was not captured")
	}
	return capturedBody
}
