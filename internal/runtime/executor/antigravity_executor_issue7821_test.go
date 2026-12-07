package executor

import (
	"net/http"
	"testing"
	"time"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const antigravityRateLimitNoRetryInfoBody = `{
	"error": {
		"code": 429,
		"message": "Too many requests.",
		"status": "RESOURCE_EXHAUSTED",
		"details": [
			{
				"@type": "type.googleapis.com/google.rpc.ErrorInfo",
				"reason": "RATE_LIMIT_EXCEEDED",
				"domain": "cloudcode-pa.googleapis.com"
			}
		]
	}
}`

const antigravityRateLimitNoRetryInfoSSEFrame = `{"error":{"code":429,"message":"Too many requests.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`

func newIssue7821TestAuth(id, baseURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:         id,
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": baseURL},
		Metadata: map[string]any{
			"access_token":  "token-" + id,
			"refresh_token": "refresh-" + id,
			"project_id":    "project-1",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
}

func TestAntigravityIssue7821_DecideAndStatusErrWithHeaders(t *testing.T) {
	rateLimitBody := []byte(antigravityRateLimitNoRetryInfoBody)

	t.Run("decideAntigravity429WithHeaders classifies RATE_LIMIT_EXCEEDED across threshold boundaries", func(t *testing.T) {
		tests := []struct {
			name      string
			headers   http.Header
			body      []byte
			wantKind  antigravity429DecisionKind
			wantDelay *time.Duration
		}{
			{
				name:      "0s explicit Retry-After classifies as instant retry",
				headers:   http.Header{"Retry-After": []string{"0"}},
				body:      rateLimitBody,
				wantKind:  antigravity429DecisionInstantRetrySameAuth,
				wantDelay: durationPtr(0),
			},
			{
				name:      "2s below instant threshold",
				headers:   http.Header{"Retry-After": []string{"2"}},
				body:      rateLimitBody,
				wantKind:  antigravity429DecisionInstantRetrySameAuth,
				wantDelay: durationPtr(2 * time.Second),
			},
			{
				name:      "3s at short cooldown lower bound",
				headers:   http.Header{"Retry-After": []string{"3"}},
				body:      rateLimitBody,
				wantKind:  antigravity429DecisionShortCooldownSwitchAuth,
				wantDelay: durationPtr(3 * time.Second),
			},
			{
				name:      "299s below full quota threshold",
				headers:   http.Header{"retry-after": []string{"299"}},
				body:      rateLimitBody,
				wantKind:  antigravity429DecisionShortCooldownSwitchAuth,
				wantDelay: durationPtr(299 * time.Second),
			},
			{
				name:      "300s at full quota threshold",
				headers:   http.Header{"Retry-After": []string{"300"}},
				body:      rateLimitBody,
				wantKind:  antigravity429DecisionFullQuotaExhausted,
				wantDelay: durationPtr(300 * time.Second),
			},
			{
				name:      "empty body still captures Retry-After while keeping soft retry",
				headers:   http.Header{"Retry-After": []string{"45"}},
				body:      nil,
				wantKind:  antigravity429DecisionSoftRetry,
				wantDelay: durationPtr(45 * time.Second),
			},
			{
				name:      "absent header keeps soft retry and nil delay",
				headers:   nil,
				body:      rateLimitBody,
				wantKind:  antigravity429DecisionSoftRetry,
				wantDelay: nil,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				decision := decideAntigravity429WithHeaders(tc.body, tc.headers)
				if decision.kind != tc.wantKind {
					t.Fatalf("decideAntigravity429WithHeaders().kind = %q, want %q", decision.kind, tc.wantKind)
				}
				if tc.wantDelay == nil {
					if decision.retryAfter != nil {
						t.Fatalf("decideAntigravity429WithHeaders().retryAfter = %v, want nil", *decision.retryAfter)
					}
					return
				}
				if decision.retryAfter == nil || *decision.retryAfter != *tc.wantDelay {
					t.Fatalf("decideAntigravity429WithHeaders().retryAfter = %v, want %v", decision.retryAfter, *tc.wantDelay)
				}
			})
		}
	})

	t.Run("newAntigravityStatusErrWithHeaders honors retry hints on 429 and 503", func(t *testing.T) {
		err429 := newAntigravityStatusErrWithHeaders(http.StatusTooManyRequests, http.Header{"retry-after": []string{"45"}}, rateLimitBody)
		if err429.RetryAfter() == nil || *err429.RetryAfter() != 45*time.Second {
			t.Fatalf("newAntigravityStatusErrWithHeaders(429).RetryAfter() = %v, want 45s", err429.RetryAfter())
		}

		capacityBody := []byte(`{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"17s"}]}}`)
		for _, tc := range []struct {
			name    string
			headers http.Header
			body    []byte
			want    time.Duration
		}{
			{name: "Retry-After header", headers: http.Header{"Retry-After": []string{"45"}}, body: rateLimitBody, want: 45 * time.Second},
			{name: "RetryInfo body", body: capacityBody, want: 17 * time.Second},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err503 := newAntigravityStatusErrWithHeaders(http.StatusServiceUnavailable, tc.headers, tc.body)
				if err503.RetryAfter() == nil || *err503.RetryAfter() != tc.want {
					t.Fatalf("newAntigravityStatusErrWithHeaders(503).RetryAfter() = %v, want %v", err503.RetryAfter(), tc.want)
				}
			})
		}
	})
}

func durationPtr(d time.Duration) *time.Duration {
	return &d
}
