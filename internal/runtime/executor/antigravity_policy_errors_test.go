package executor

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	log "github.com/sirupsen/logrus"
)

type safetySignalLogHook struct {
	mu      sync.Mutex
	entries []*log.Entry
}

func (h *safetySignalLogHook) Levels() []log.Level {
	return []log.Level{log.WarnLevel}
}

func (h *safetySignalLogHook) Fire(entry *log.Entry) error {
	h.mu.Lock()
	h.entries = append(h.entries, entry)
	h.mu.Unlock()
	return nil
}

func (h *safetySignalLogHook) messages() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.entries))
	for _, e := range h.entries {
		out = append(out, e.Message)
	}
	return out
}

func TestAntigravityPolicyErrorPrefersRequestDenialAcrossDetails(t *testing.T) {
	const credential = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}`
	const request = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}`
	const tos = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}`
	for _, tc := range []struct{ details, reason string }{
		{credential + "," + request, "AI_POLICY_REQUIRED"},
		{request + "," + credential, "AI_POLICY_REQUIRED"},
		{credential + "," + request + "," + tos, "TOS_VIOLATION"},
	} {
		body := []byte(`{"error":{"code":403,"details":[` + tc.details + `]}}`)
		reason, credentialTerminal, requestTerminal := helps.ParseAntigravityPolicyError(body)
		if reason != tc.reason || !credentialTerminal || !requestTerminal {
			t.Errorf("ParseAntigravityPolicyError = (%q, %t, %t), want (%q, true, true)", reason, credentialTerminal, requestTerminal, tc.reason)
		}
	}
}

func TestAntigravity429_ResetsInAndLocalizedMessageRetryAfter(t *testing.T) {
	wantDelay := time.Hour + 19*time.Minute + 6*time.Second
	hdrShort := http.Header{"Retry-After": []string{"8"}}

	cases := []struct {
		name string
		body []byte
	}{
		{
			name: "error.message Resets in overrides short Retry-After header",
			body: []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Resets in 1h19m6s."}}`),
		},
		{
			name: "LocalizedMessage Resets in overrides short Retry-After header",
			body: []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Individual quota reached. Resets in 1h19m6s."}]}}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decision := decideAntigravity429WithHeaders(tc.body, hdrShort)
			if decision.kind != antigravity429DecisionFullQuotaExhausted {
				t.Fatalf("decideAntigravity429WithHeaders().kind = %q, want %q", decision.kind, antigravity429DecisionFullQuotaExhausted)
			}
			if decision.retryAfter == nil || *decision.retryAfter != wantDelay {
				t.Fatalf("decideAntigravity429WithHeaders().retryAfter = %v, want %v", decision.retryAfter, wantDelay)
			}

			sErr := newAntigravityStatusErrWithHeaders(http.StatusTooManyRequests, hdrShort, tc.body)
			if sErr.RetryAfter() == nil || *sErr.RetryAfter() != wantDelay {
				t.Fatalf("newAntigravityStatusErrWithHeaders().RetryAfter() = %v, want %v", sErr.RetryAfter(), wantDelay)
			}
		})
	}
}
