package executor

import (
	"sync"
	"testing"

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
