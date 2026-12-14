package executor

import (
	"context"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestNewAntigravityStatusErrWithHeaders_NotFoundIsRequestScoped(t *testing.T) {
	body := []byte(`{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`)
	err := newAntigravityStatusErrWithHeaders(http.StatusNotFound, http.Header{}, body)
	if err.StatusCode() != http.StatusNotFound {
		t.Fatalf("StatusCode() = %d, want %d", err.StatusCode(), http.StatusNotFound)
	}
	if !err.IsRequestScoped() {
		t.Fatal("IsRequestScoped() = false, want true for Antigravity 404")
	}
	if err.IsCredentialScoped() {
		t.Fatal("IsCredentialScoped() = true, want false for Antigravity 404")
	}
}

// Upstream (v8.1.44) retries a transient 404 on the same account, then benches the
// model for 30 s up to 12 h. The fork keeps the retry and skips the backoff.
func TestAntigravityTransientNotFoundRetriesWithoutBackoff(t *testing.T) {
	body := []byte(`{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`)
	e := NewAntigravityExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity"}
	ctx := context.Background()
	if retryable, _ := e.shouldAntigravitySameAuthMicroRetry(ctx, auth, http.StatusNotFound, nil, body); !retryable {
		t.Fatal("transient 404 is not retried on the same account")
	}
	for i := 0; i < 3; i++ {
		err := e.applyAntigravityUpstreamError(ctx, auth, "gemini-4-neon-high", false, antigravityReasoningReplayScope{}, http.StatusNotFound, http.Header{}, body, "")
		scoped, ok := err.(statusErr)
		if !ok {
			t.Fatalf("error type = %T, want statusErr", err)
		}
		if !scoped.IsRequestScoped() {
			t.Fatal("IsRequestScoped() = false, want true")
		}
		if scoped.RetryAfter() != nil {
			t.Fatalf("RetryAfter() = %s, want none", *scoped.RetryAfter())
		}
	}
}
