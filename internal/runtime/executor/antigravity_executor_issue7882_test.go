package executor

import (
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func newIssue7882PooledConfig(tosPauseWindow string, enableCredits bool) *config.Config {
	enabled := true
	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{
			AntigravityCredits: enableCredits,
		},
		Antigravity: config.AntigravityConfig{
			TOSPauseWindow: tosPauseWindow,
			ConnectionPool: config.AntigravityConnectionPoolConfig{
				Enabled: &enabled,
			},
		},
	}
	return cfg
}

func newIssue7882Auth(id, baseURL string) *cliproxyauth.Auth {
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
