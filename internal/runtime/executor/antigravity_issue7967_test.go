package executor

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestIssue7967PreservesAntigravityRequestID(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		request   string
		requestID string
	}{
		{
			name:      "agent",
			model:     "gemini-3-flash",
			request:   `{"requestType":"agent","requestId":"normalized-agent","request":{"labels":{"cascade_id":"normalized-cascade","root_cascade_id":"normalized-cascade","trajectory_id":"normalized-trajectory","request_id":"normalized-request","last_step_index":"7"},"contents":[]}}`,
			requestID: "normalized-agent",
		},
		{
			name:      "image",
			model:     "gemini-3-pro-image-preview",
			request:   `{"requestType":"image_gen","requestId":"normalized-image","request":{"contents":[]}}`,
			requestID: "normalized-image",
		},
		{
			name:      "other request type",
			model:     "gemini-3-flash",
			request:   `{"requestType":"custom","requestId":"normalized-custom","request":{"contents":[]}}`,
			requestID: "normalized-custom",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := ojson.NewDocString(tt.request)
			geminiToAntigravityDocForAuth(doc, cliproxyauth.AntigravityModelSelection{ID: tt.model}, "project", nil)
			if got := doc.Get("requestId").String(); got != tt.requestID {
				t.Fatalf("requestId = %q, want %q", got, tt.requestID)
			}
			if tt.name == "agent" {
				for key, want := range map[string]string{
					"cascade_id":      "normalized-cascade",
					"root_cascade_id": "normalized-cascade",
					"trajectory_id":   "normalized-trajectory",
					"request_id":      "normalized-request",
					"last_step_index": "7",
				} {
					if got := doc.Get("request.labels." + key).String(); got != want {
						t.Errorf("request.labels.%s = %q, want %q", key, got, want)
					}
				}
			}
		})
	}
}

func TestIssue7967GeneratesSlashDelimitedFallbackRequestID(t *testing.T) {
	doc := ojson.NewDocString(`{"requestType":"plan","request":{"contents":[]}}`)
	geminiToAntigravityDocForAuth(doc, cliproxyauth.AntigravityModelSelection{ID: "gemini-3-flash"}, "project", nil)

	requestID := doc.Get("requestId").String()
	if !strings.HasPrefix(requestID, "plan/") || strings.Contains(requestID, "agent-") {
		t.Fatalf("requestId = %q, want slash-delimited plan/<uuid> fallback", requestID)
	}
}
