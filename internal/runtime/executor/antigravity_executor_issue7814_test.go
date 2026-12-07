package executor

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const antigravityValidationRequiredBody = `{
	"error": {
		"code": 403,
		"message": "Verify your account to continue.",
		"status": "PERMISSION_DENIED",
		"details": [
			{
				"@type": "type.googleapis.com/google.rpc.ErrorInfo",
				"reason": "VALIDATION_REQUIRED",
				"domain": "cloudcode-pa.googleapis.com",
				"metadata": {
					"validation_url": "https://accounts.google.com/signin/continue",
					"validation_url_link_text": "Verify your account"
				}
			}
		]
	}
}`

const antigravityValidationRequiredSSEFrame = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`

func TestNewAntigravityStatusErr_Issue7814_CredentialScoped(t *testing.T) {
	t.Run("403 VALIDATION_REQUIRED is credential scoped and not terminal TOS", func(t *testing.T) {
		errVal := newAntigravityStatusErr(http.StatusForbidden, []byte(antigravityValidationRequiredBody))
		if !errVal.IsCredentialScoped() {
			t.Fatal("newAntigravityStatusErr(403 VALIDATION_REQUIRED).IsCredentialScoped() = false, want true")
		}
		if errVal.IsTerminalTOSViolation() {
			t.Fatal("newAntigravityStatusErr(403 VALIDATION_REQUIRED).IsTerminalTOSViolation() = true, want false")
		}
	})

	t.Run("401 unauthorized is credential scoped", func(t *testing.T) {
		body := []byte(`{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`)
		errVal := newAntigravityStatusErr(http.StatusUnauthorized, body)
		if !errVal.IsCredentialScoped() {
			t.Fatal("newAntigravityStatusErr(401).IsCredentialScoped() = false, want true")
		}
	})

	t.Run("plain 403 without VALIDATION_REQUIRED or TOS_VIOLATION stays non-credential-scoped", func(t *testing.T) {
		body := []byte(`{"error":{"code":403,"message":"Caller does not have permission","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_ACCESS_DENIED"}]}}`)
		errVal := newAntigravityStatusErr(http.StatusForbidden, body)
		if errVal.IsCredentialScoped() {
			t.Fatal("newAntigravityStatusErr(plain 403).IsCredentialScoped() = true, want false")
		}
	})
}

func TestAntigravityIssue7814_ValidationRequiredBlocksSiblingModelInManager(t *testing.T) {
	ctx := context.Background()
	mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
	cred := &cliproxyauth.Auth{
		ID:       "ag-issue7814-sibling",
		Provider: "antigravity",
		Status:   cliproxyauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "tok-valid",
			"refresh_token": "ref-valid",
			"project_id":    "proj-1",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	registry.GetGlobalRegistry().RegisterClient(cred.ID, "antigravity", []*registry.ModelInfo{
		{ID: "gemini-3-flash"},
		{ID: "claude-sonnet-4-6"},
	})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(cred.ID)
	})
	if _, errReg := mgr.Register(cliproxyauth.WithSkipPersist(ctx), cred); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	errVal := newAntigravityStatusErr(http.StatusForbidden, []byte(antigravityValidationRequiredBody))
	mgr.MarkResult(ctx, cliproxyauth.Result{
		AuthID:          cred.ID,
		Provider:        "antigravity",
		Model:           "gemini-3-flash",
		Success:         false,
		CredentialScope: errVal.IsCredentialScoped(),
		Error: &cliproxyauth.Error{
			HTTPStatus: errVal.StatusCode(),
			Message:    errVal.Error(),
		},
	})

	got, ok := mgr.GetByID(cred.ID)
	if !ok || got == nil {
		t.Fatal("GetByID() missing credential")
	}
	picked, errPick := mgr.Selector().Pick(ctx, "antigravity", "claude-sonnet-4-6", cliproxyexecutor.Options{}, []*cliproxyauth.Auth{got})
	if errPick == nil {
		t.Fatalf("Selector.Pick(claude-sonnet-4-6) selected %q after 403 VALIDATION_REQUIRED on gemini-3-flash, want cooldown error", picked.ID)
	}
}
