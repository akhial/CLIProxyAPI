package executor

import (
	"context"
	"net/http"
	"time"

	"github.com/MoeForge/moego/json"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type antigravityHomeModelCapabilityDispatcher struct {
	baseURL string
}

func (*antigravityHomeModelCapabilityDispatcher) HeartbeatOK() bool { return true }

func (d *antigravityHomeModelCapabilityDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	return json.Marshal(map[string]any{
		"model":    "gemini-3.8-flash-high",
		"provider": "antigravity",
		"model_info": map[string]any{
			"id":             "gemini-3.8-flash-high",
			"type":           "gemini",
			"context_length": 1048576,
			"thinking": map[string]any{
				"levels": []string{"low", "medium", "high"},
			},
			"user_defined": false,
		},
		"auth": cliproxyauth.Auth{
			ID:       "home-antigravity-3.8-auth",
			Provider: "antigravity",
			Status:   cliproxyauth.StatusActive,
			Attributes: map[string]string{
				cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth,
				"base_url":                     d.baseURL,
			},
			Metadata: map[string]any{
				"access_token": "token",
				"project_id":   "project-1",
				"expired":      time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		},
	})
}

func (*antigravityHomeModelCapabilityDispatcher) AbortAmbiguousDispatch() {}
