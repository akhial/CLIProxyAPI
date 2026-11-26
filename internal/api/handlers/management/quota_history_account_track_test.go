package management

import (
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/antigravityhttp"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Unified OAuth Antigravity credentials need the Account-Track header on Cloud
// Code quota reads, as the v8 api-call sends it; legacy ones must not get it.
func TestApplyQuotaHistoryAccountTrack(t *testing.T) {
	unified := testQuotaHistoryAntigravityAuth()
	unified.Metadata["oauth_client"] = "unified"
	business := testQuotaHistoryAntigravityAuth()
	business.Metadata["oauth_client"] = "unified"
	business.Metadata["account_track"] = "business"
	claude := testQuotaHistoryClaudeAuth()
	claude.Metadata = map[string]any{"oauth_client": "unified"}

	const cloudCode = "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"
	cases := []struct {
		name     string
		auth     *coreauth.Auth
		url      string
		want     string
		redirect bool
	}{
		{"legacy", testQuotaHistoryAntigravityAuth(), cloudCode, "", false},
		{"unified consumer", unified, cloudCode, "consumer", true},
		{"unified business", business, cloudCode, "business", true},
		{"untrusted host", unified, "https://example.com/v1internal:fetchUserInfo", "", false},
		{"not antigravity", claude, cloudCode, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, errRequest := http.NewRequest(http.MethodPost, tc.url, nil)
			if errRequest != nil {
				t.Fatal(errRequest)
			}
			client := &http.Client{}
			applyQuotaHistoryAccountTrack(tc.auth, req, client)
			if got := req.Header.Get(antigravityhttp.AccountTrackHeader); got != tc.want {
				t.Fatalf("account track = %q, want %q", got, tc.want)
			}
			if got := client.CheckRedirect != nil; got != tc.redirect {
				t.Fatalf("redirect policy set = %v, want %v", got, tc.redirect)
			}
		})
	}
}
