package auth

import (
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestSetCredentialDisabledForgetsEndedAntigravitySubscription(t *testing.T) {
	past := time.Now().Add(-time.Hour).Format(time.RFC3339)
	future := time.Now().Add(time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		name, provider, endsAt string
		wasDisabled, disabled  bool
		keepsEnd               bool
	}{
		{"enable after the end", "antigravity", past, true, false, false},
		{"enable before the end", "antigravity", future, true, false, true},
		{"already enabled", "antigravity", past, false, false, true},
		{"disable", "antigravity", past, false, true, true},
		{"other provider", "claude", past, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &coreauth.Auth{Provider: tc.provider, Disabled: tc.wasDisabled, Metadata: map[string]any{
				coreauth.MetadataSubscriptionEndsAt: tc.endsAt,
			}}
			SetCredentialDisabled(auth, tc.disabled)
			if _, ok := auth.Metadata[coreauth.MetadataSubscriptionEndsAt]; ok != tc.keepsEnd {
				t.Errorf("subscription end kept = %t, want %t", ok, tc.keepsEnd)
			}
		})
	}
}
