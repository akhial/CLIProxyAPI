package executor

import (
	"context"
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

func TestIssue9391PreservesLiteralHTMLInAntigravitySystemInstructionWirePayload(t *testing.T) {
	t.Run("buildRequestForModelDoc", func(t *testing.T) {
		payload := []byte(`{
			"requestType":"agent",
			"request":{
				"systemInstruction":{"role":"user","parts":[{"text":"<identity>\nYou are Antigravity & friends.\n</identity>"}]},
				"contents":[{"role":"user","parts":[{"text":"<USER_REQUEST>\nhi & bye\n</USER_REQUEST>"}]}]
			}
		}`)
		executor := &AntigravityExecutor{}
		auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-9391"}}
		selection := cliproxyauth.AntigravityModelSelection{ID: "gemini-3-flash"}
		doc := ojson.NewDoc(payload)

		_, finalPayload, errBuild := executor.buildRequestForModelDoc(context.Background(), auth, "token", selection, doc, false, "", "https://daily-cloudcode-pa.googleapis.com")
		if errBuild != nil {
			t.Fatalf("buildRequestForModelDoc error: %v", errBuild)
		}
		if !ojson.ValidBytes(finalPayload) {
			t.Fatalf("finalPayload is invalid JSON: %s", finalPayload)
		}
		wantText := "<identity>\nYou are Antigravity & friends.\n</identity>"
		if got := ojson.GetBytesNoCopy(finalPayload, "request.systemInstruction.parts.0.text").String(); got != wantText {
			t.Fatalf("systemInstruction text = %q, want %q", got, wantText)
		}
		wire := string(finalPayload)
		for _, esc := range []string{`\u003c`, `\u003e`, `\u0026`} {
			if strings.Contains(wire, esc) {
				t.Fatalf("wire payload unexpectedly contains HTML escape %s: %s", esc, wire)
			}
		}
		for _, lit := range []string{"<identity>", "You are Antigravity & friends.", "</identity>", "<USER_REQUEST>"} {
			if !strings.Contains(wire, lit) {
				t.Fatalf("wire payload missing literal %q: %s", lit, wire)
			}
		}
	})
}
