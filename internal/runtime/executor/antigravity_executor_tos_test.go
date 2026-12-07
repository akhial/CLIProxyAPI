package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// antigravityTOSBody reproduces the verbatim 403 PERMISSION_DENIED signature from
// issue #7296/#7515: a service-scoped Terms-of-Service suspension carrying an
// ErrorInfo reason=TOS_VIOLATION plus appeal metadata.
const antigravityTOSBody = `{
	"error": {
		"code": 403,
		"message": "This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product.",
		"status": "PERMISSION_DENIED",
		"details": [
			{
				"@type": "type.googleapis.com/google.rpc.ErrorInfo",
				"reason": "TOS_VIOLATION",
				"domain": "cloudcode-pa.googleapis.com",
				"metadata": {
					"uiMessage": "true",
					"appeal_url": "https://forms.gle/hGzM9MEUv2azZsrb9",
					"appeal_url_link_text": "Submit Appeal"
				}
			}
		]
	}
}`

func TestAntigravityTOSViolationParsing(t *testing.T) {
	t.Run("matches verbatim tos signature and extracts appeal url", func(t *testing.T) {
		violation := parseAntigravityTOSViolation([]byte(antigravityTOSBody))
		if violation == nil {
			t.Fatal("parseAntigravityTOSViolation() = nil, want TOS violation match")
		}
		if violation.AppealURL != "https://forms.gle/hGzM9MEUv2azZsrb9" {
			t.Fatalf("AppealURL = %q, want %q", violation.AppealURL, "https://forms.gle/hGzM9MEUv2azZsrb9")
		}
		if violation.AppealURLText != "Submit Appeal" {
			t.Fatalf("AppealURLText = %q, want %q", violation.AppealURLText, "Submit Appeal")
		}
	})

	t.Run("does not match plain 403 permission denied without tos reason", func(t *testing.T) {
		body := `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"SOME_OTHER_REASON"}]}}`
		if violation := parseAntigravityTOSViolation([]byte(body)); violation != nil {
			t.Fatalf("parseAntigravityTOSViolation() = %+v, want nil for non-TOS 403", violation)
		}
	})

	t.Run("does not match 429 resource exhausted", func(t *testing.T) {
		body := `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`
		if violation := parseAntigravityTOSViolation([]byte(body)); violation != nil {
			t.Fatalf("parseAntigravityTOSViolation() = %+v, want nil for 429", violation)
		}
	})

	t.Run("does not match empty or invalid body", func(t *testing.T) {
		if violation := parseAntigravityTOSViolation(nil); violation != nil {
			t.Fatalf("parseAntigravityTOSViolation(nil) = %+v, want nil", violation)
		}
		if violation := parseAntigravityTOSViolation([]byte("not json")); violation != nil {
			t.Fatalf("parseAntigravityTOSViolation(invalid) = %+v, want nil", violation)
		}
	})
}

func TestAntigravityTOSStatusErrTerminal(t *testing.T) {
	err := newAntigravityStatusErr(403, []byte(antigravityTOSBody))
	if !err.credentialScoped {
		t.Fatal("newAntigravityStatusErr(TOS).credentialScoped = false, want true (terminal credential state)")
	}
}

func TestNewAntigravityStatusErrWithHeaders403TOSEnvelopes(t *testing.T) {
	cases := []struct {
		name           string
		statusCode     int
		body           string
		wantTOS        bool
		wantAppealURL  string
		wantAppealText string
	}{
		{
			name:           "response_error_wrapped_403_tos",
			statusCode:     http.StatusForbidden,
			body:           `{"response":{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/resp-wrap","appeal_url_link_text":"Appeal Wrapped"}}]}}}`,
			wantTOS:        true,
			wantAppealURL:  "https://forms.gle/resp-wrap",
			wantAppealText: "Appeal Wrapped",
		},
		{
			name:           "omitted_inner_code_and_status_403_tos",
			statusCode:     http.StatusForbidden,
			body:           `{"error":{"message":"Violation of Terms of Service","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/no-code","appeal_url_link_text":"Appeal No Code"}}]}}`,
			wantTOS:        true,
			wantAppealURL:  "https://forms.gle/no-code",
			wantAppealText: "Appeal No Code",
		},
		{
			name:           "response_error_omitted_code_and_status_403_tos",
			statusCode:     http.StatusForbidden,
			body:           `{"response":{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/resp-no-code","appeal_url_link_text":"Appeal Resp"}}]}}}`,
			wantTOS:        true,
			wantAppealURL:  "https://forms.gle/resp-no-code",
			wantAppealText: "Appeal Resp",
		},
		{
			name:           "top_level_details_403_tos",
			statusCode:     http.StatusForbidden,
			body:           `{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/flat-details","appeal_url_link_text":"Appeal Flat"}}]}`,
			wantTOS:        true,
			wantAppealURL:  "https://forms.gle/flat-details",
			wantAppealText: "Appeal Flat",
		},
		{
			name:       "non_403_status_does_not_set_tos_violation",
			statusCode: http.StatusInternalServerError,
			body:       `{"response":{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/non-403","appeal_url_link_text":"Appeal Non-403"}}]}}}`,
			wantTOS:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sErr := newAntigravityStatusErrWithHeaders(tc.statusCode, nil, []byte(tc.body))
			if sErr.IsTerminalTOSViolation() != tc.wantTOS {
				t.Fatalf("IsTerminalTOSViolation() = %v, want %v", sErr.IsTerminalTOSViolation(), tc.wantTOS)
			}
			if !tc.wantTOS {
				if sErr.ErrorCode() == "tos_violation" {
					t.Fatalf("ErrorCode() = %q on status %d, must not be tos_violation", sErr.ErrorCode(), tc.statusCode)
				}
				if meta := sErr.TOSAppealMetadata(); len(meta) != 0 {
					t.Fatalf("TOSAppealMetadata() = %+v on status %d, want empty", meta, tc.statusCode)
				}
				return
			}
			if !sErr.IsCredentialScoped() || !sErr.IsRequestStop() {
				t.Fatalf("statusErr flags = (cred=%v stop=%v), want (true, true)", sErr.IsCredentialScoped(), sErr.IsRequestStop())
			}
			if sErr.ErrorCode() != "tos_violation" {
				t.Fatalf("ErrorCode() = %q, want %q", sErr.ErrorCode(), "tos_violation")
			}
			meta := sErr.TOSAppealMetadata()
			if meta["tos_appeal_url"] != tc.wantAppealURL || meta["tos_appeal_url_text"] != tc.wantAppealText {
				t.Fatalf("TOSAppealMetadata() = %+v, want url=%q text=%q", meta, tc.wantAppealURL, tc.wantAppealText)
			}

			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)
			cfg := &config.Config{}
			cfg.Antigravity.TOSPauseWindow = "1h"
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{ID: "tos-envelope-" + tc.name, Provider: "antigravity"}
			exec.applyAntigravityForbiddenState(cfg, auth, []byte(tc.body))
			if !antigravityInTOSPause(cfg, auth) {
				t.Fatalf("applyAntigravityForbiddenState(%s) did not arm TOS pause", tc.name)
			}
		})
	}

	t.Run("untyped_403_tos_stops_request_without_credential_or_pool_quarantine", func(t *testing.T) {
		body := []byte(`{"error":{"details":[{"reason":"TOS_VIOLATION"}]}}`)
		sErr := newAntigravityStatusErrWithHeaders(http.StatusForbidden, nil, body)
		if !sErr.IsRequestStop() {
			t.Fatal("IsRequestStop() = false, want true for untyped legacy denial")
		}
		if sErr.IsTerminalTOSViolation() || sErr.IsCredentialScoped() {
			t.Fatalf("untyped 403 TOS statusErr = (tos=%v cred=%v), want (false, false)", sErr.IsTerminalTOSViolation(), sErr.IsCredentialScoped())
		}
		if sErr.ErrorCode() == "tos_violation" {
			t.Fatalf("ErrorCode() = %q, must not be tos_violation for untyped detail", sErr.ErrorCode())
		}
		if meta := sErr.TOSAppealMetadata(); len(meta) != 0 {
			t.Fatalf("TOSAppealMetadata() = %+v, want empty", meta)
		}

		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)
		cfg := &config.Config{}
		cfg.Antigravity.TOSPauseWindow = "1h"
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{ID: "tos-untyped-403", Provider: "antigravity"}
		exec.applyAntigravityForbiddenState(cfg, auth, body)
		if antigravityInTOSPause(cfg, auth) {
			t.Fatal("applyAntigravityForbiddenState(untyped TOS) unexpectedly armed pool-wide TOS pause")
		}
	})
}

func TestAntigravityTOSPoolPause(t *testing.T) {
	resetAntigravityCreditsRetryState()
	t.Cleanup(resetAntigravityCreditsRetryState)

	auth := &cliproxyauth.Auth{ID: "tos-auth", Provider: "antigravity"}
	other := &cliproxyauth.Auth{ID: "sibling-auth", Provider: "antigravity"}

	// By default (empty TOSPauseWindow or nil config), TOS_VIOLATION must not pause the pool.
	defaultCfg := &config.Config{}
	markAntigravityTOSPause(defaultCfg, auth)
	if antigravityInTOSPause(defaultCfg, auth) || antigravityInTOSPause(defaultCfg, other) {
		t.Fatal("antigravityInTOSPause() = true by default, want no pool-wide pause unless explicitly configured")
	}
	markAntigravityTOSPause(nil, auth)
	if antigravityInTOSPause(nil, auth) || antigravityInTOSPause(nil, other) {
		t.Fatal("antigravityInTOSPause(nil) = true, want no pool-wide pause")
	}

	// When explicitly configured, TOS_VIOLATION pauses the entire pool.
	cfg := &config.Config{}
	cfg.Antigravity.TOSPauseWindow = "6h"
	if antigravityInTOSPause(cfg, auth) {
		t.Fatal("antigravityInTOSPause() = true before any TOS violation")
	}
	markAntigravityTOSPause(cfg, auth)
	if !antigravityInTOSPause(cfg, auth) {
		t.Fatal("antigravityInTOSPause() = false after TOS violation, want pool-wide pause")
	}
	// A different auth in the same pool must also be paused.
	if !antigravityInTOSPause(cfg, other) {
		t.Fatal("antigravityInTOSPause() = false for sibling credential, want pool-wide pause")
	}

	// A 429 quota result must never create or extend the pause.
	antigravityTOSPauseUntil.Clear()
	decision := decideAntigravity429([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0.5s"}]}}`))
	if decision.kind == antigravity429DecisionFullQuotaExhausted {
		t.Fatalf("decideAntigravity429() = %q, want transient rate-limit decision", decision.kind)
	}
	if antigravityInTOSPause(cfg, auth) {
		t.Fatal("antigravityInTOSPause() = true after 429-only handling, want no pause")
	}
}

func TestAntigravityTOSPauseWindowConfigurable(t *testing.T) {
	resetAntigravityCreditsRetryState()
	t.Cleanup(resetAntigravityCreditsRetryState)

	auth := &cliproxyauth.Auth{ID: "tos-auth", Provider: "antigravity"}

	// Unset, disabled, zero, negative, and invalid windows must not pause the pool.
	for _, raw := range []string{"", "0", "off", "false", "none", "disabled", "0s", "-1m", "invalid"} {
		resetAntigravityCreditsRetryState()
		cfg := &config.Config{}
		cfg.Antigravity.TOSPauseWindow = raw
		markAntigravityTOSPause(cfg, auth)
		if antigravityInTOSPause(cfg, auth) {
			t.Fatalf("antigravityInTOSPause() = true for TOSPauseWindow=%q, want no pause", raw)
		}
	}

	// A custom positive window must be honored.
	custom := &config.Config{}
	custom.Antigravity.TOSPauseWindow = "2h"
	markAntigravityTOSPause(custom, auth)
	if !antigravityInTOSPause(custom, auth) {
		t.Fatal("antigravityInTOSPause() = false with custom 2h window, want pause")
	}
}

func TestAntigravityTOSErrorCarriesTerminalMarker(t *testing.T) {
	err := newAntigravityStatusErr(403, []byte(antigravityTOSBody))
	if !err.IsTerminalTOSViolation() {
		t.Fatal("newAntigravityStatusErr(TOS).IsTerminalTOSViolation() = false, want true")
	}
	// Non-TOS 403 must not be marked terminal.
	plain := newAntigravityStatusErr(403, []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED"}}`))
	if plain.IsTerminalTOSViolation() {
		t.Fatal("newAntigravityStatusErr(plain 403).IsTerminalTOSViolation() = true, want false")
	}
}

type countingAntigravityExecutor struct {
	*AntigravityExecutor
	mu    sync.Mutex
	calls []string
}

func (c *countingAntigravityExecutor) record(auth *cliproxyauth.Auth) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := ""
	if auth != nil {
		id = auth.ID
	}
	c.calls = append(c.calls, id)
}

func (c *countingAntigravityExecutor) recordedCalls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.calls))
	copy(out, c.calls)
	return out
}

func (c *countingAntigravityExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	c.record(auth)
	return c.AntigravityExecutor.Execute(ctx, auth, req, opts)
}

func (c *countingAntigravityExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	c.record(auth)
	return c.AntigravityExecutor.ExecuteStream(ctx, auth, req, opts)
}

func (c *countingAntigravityExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	c.record(auth)
	return c.AntigravityExecutor.CountTokens(ctx, auth, req, opts)
}

func TestAntigravityContactSupportTOSViolationHandling(t *testing.T) {
	contactSupportReasons := []string{
		"TOS_VIOLATION_CONTACT_SUPPORT",
		"WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT",
	}

	for _, reason := range contactSupportReasons {
		t.Run(reason, func(t *testing.T) {
			appealURL := "https://support.google.com/appeal/" + strings.ToLower(reason)
			appealText := "Contact Support"

			full403 := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Terms violation","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `","domain":"cloudcode-pa.googleapis.com","metadata":{"appeal_url":"` + appealURL + `","appeal_url_link_text":"` + appealText + `"}}]}}`
			grpc7 := `{"error":{"code":7,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `","metadata":{"appeal_url":"` + appealURL + `","appeal_url_link_text":"` + appealText + `"}}]}}`
			respWrap := `{"response":{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `","metadata":{"appeal_url":"` + appealURL + `","appeal_url_link_text":"` + appealText + `"}}]}}}`
			flatDetails := `{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `","metadata":{"appeal_url":"` + appealURL + `","appeal_url_link_text":"` + appealText + `"}}]}`
			untyped := `{"error":{"details":[{"reason":"` + reason + `"}]}}`

			for _, raw := range []string{full403, grpc7} {
				v := parseAntigravityTOSViolation([]byte(raw))
				if v == nil || v.AppealURL != appealURL || v.AppealURLText != appealText {
					t.Fatalf("parseAntigravityTOSViolation(%s) = %+v, want url=%q text=%q", raw, v, appealURL, appealText)
				}
			}

			for _, raw := range []string{full403, grpc7, respWrap, flatDetails} {
				sErr := newAntigravityStatusErrWithHeaders(http.StatusForbidden, nil, []byte(raw))
				if !sErr.IsTerminalTOSViolation() || !sErr.IsCredentialScoped() || !sErr.IsRequestStop() || sErr.ErrorCode() != "tos_violation" {
					t.Fatalf("newAntigravityStatusErrWithHeaders(403, %s) = (tos=%v cred=%v stop=%v code=%q), want (true,true,true,tos_violation)", raw, sErr.IsTerminalTOSViolation(), sErr.IsCredentialScoped(), sErr.IsRequestStop(), sErr.ErrorCode())
				}
				meta := sErr.TOSAppealMetadata()
				if meta["tos_appeal_url"] != appealURL || meta["tos_appeal_url_text"] != appealText {
					t.Fatalf("TOSAppealMetadata(%s) = %+v, want url=%q text=%q", raw, meta, appealURL, appealText)
				}
			}

			// OAuth 403 error path must also preserve TOS classification and appeal metadata.
			oauthErr := newAntigravityOAuthStatusErr(http.StatusForbidden, nil, []byte(full403), "forbidden")
			if !oauthErr.IsTerminalTOSViolation() || !oauthErr.IsCredentialScoped() || !oauthErr.IsRequestStop() || oauthErr.ErrorCode() != "tos_violation" {
				t.Fatalf("newAntigravityOAuthStatusErr(403) = (tos=%v cred=%v stop=%v code=%q), want (true,true,true,tos_violation)", oauthErr.IsTerminalTOSViolation(), oauthErr.IsCredentialScoped(), oauthErr.IsRequestStop(), oauthErr.ErrorCode())
			}
			if meta := oauthErr.TOSAppealMetadata(); meta["tos_appeal_url"] != appealURL || meta["tos_appeal_url_text"] != appealText {
				t.Fatalf("OAuth TOSAppealMetadata() = %+v, want url=%q text=%q", meta, appealURL, appealText)
			}

			// Non-403 and untyped details must never set terminal TOS state.
			non403Err := newAntigravityStatusErrWithHeaders(http.StatusInternalServerError, nil, []byte(full403))
			if non403Err.IsTerminalTOSViolation() || non403Err.ErrorCode() == "tos_violation" {
				t.Fatalf("non-403 error unexpectedly set tosViolation: tos=%v code=%q", non403Err.IsTerminalTOSViolation(), non403Err.ErrorCode())
			}
			untypedErr := newAntigravityStatusErrWithHeaders(http.StatusForbidden, nil, []byte(untyped))
			if !untypedErr.IsRequestStop() || untypedErr.IsTerminalTOSViolation() || untypedErr.IsCredentialScoped() {
				t.Fatalf("untyped 403 = (stop=%v tos=%v cred=%v), want (true,false,false)", untypedErr.IsRequestStop(), untypedErr.IsTerminalTOSViolation(), untypedErr.IsCredentialScoped())
			}

			// Pool-wide TOS pause must arm via applyAntigravityForbiddenState.
			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)
			cfg := &config.Config{}
			cfg.Antigravity.TOSPauseWindow = "1h"
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{ID: "contact-support-" + reason, Provider: "antigravity"}
			exec.applyAntigravityForbiddenState(cfg, auth, []byte(full403))
			if !antigravityInTOSPause(cfg, auth) {
				t.Fatalf("applyAntigravityForbiddenState(%s) did not arm pool TOS pause", reason)
			}
		})
	}
}

func TestAntigravityProjectDiscoveryOmittedStatus403ContactSupportTOS(t *testing.T) {
	contactSupportReasons := []string{
		"TOS_VIOLATION_CONTACT_SUPPORT",
		"WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT",
	}

	for _, reason := range contactSupportReasons {
		t.Run(reason, func(t *testing.T) {
			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)

			appealURL := "https://support.google.com/appeal/" + strings.ToLower(reason)
			appealText := "Contact Support"
			omittedStatus403 := `{"error":{"message":"Terms violation","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `","domain":"cloudcode-pa.googleapis.com","metadata":{"appeal_url":"` + appealURL + `","appeal_url_link_text":"` + appealText + `"}}]}}`

			cfg := &config.Config{}
			cfg.Antigravity.TOSPauseWindow = "1h"
			exec := NewAntigravityExecutor(cfg)

			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, ":loadCodeAssist") {
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(omittedStatus403)),
					}, nil
				}
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})

			future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
			directCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
			auth := &cliproxyauth.Auth{
				ID:       "discovery-omitted-status-" + reason,
				Provider: "antigravity",
				Metadata: map[string]any{
					"access_token": "tos-discovery-token",
					"expired":      future,
				},
			}

			_, errPrepare := exec.PrepareRequestAuth(directCtx, auth)
			if errPrepare == nil {
				t.Fatalf("PrepareRequestAuth(%s) = nil, want 403 TOS error", reason)
			}
			sErr, ok := errPrepare.(statusErr)
			if !ok {
				t.Fatalf("errPrepare type = %T, want statusErr", errPrepare)
			}
			if !sErr.IsTerminalTOSViolation() || !sErr.IsCredentialScoped() || !sErr.IsRequestStop() || sErr.ErrorCode() != "tos_violation" {
				t.Fatalf("PrepareRequestAuth(%s) statusErr = (tos=%v cred=%v stop=%v code=%q), want (true,true,true,tos_violation)", reason, sErr.IsTerminalTOSViolation(), sErr.IsCredentialScoped(), sErr.IsRequestStop(), sErr.ErrorCode())
			}
			meta := sErr.TOSAppealMetadata()
			if meta["tos_appeal_url"] != appealURL || meta["tos_appeal_url_text"] != appealText {
				t.Fatalf("PrepareRequestAuth(%s) TOSAppealMetadata() = %+v, want url=%q text=%q", reason, meta, appealURL, appealText)
			}
			if !antigravityInTOSPause(cfg, auth) {
				t.Fatalf("PrepareRequestAuth(%s) did not arm pool-wide TOS pause", reason)
			}
		})
	}
}

func TestAntigravityMultipleTOSDetailsPreserveAppealMetadata(t *testing.T) {
	contactSupportReasons := []string{
		"TOS_VIOLATION_CONTACT_SUPPORT",
		"WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT",
	}
	const appealURL = "https://forms.gle/secondDetailAppeal"
	const appealText = "Submit Appeal"

	for _, firstReason := range contactSupportReasons {
		t.Run(firstReason+"_before_TOS_VIOLATION_with_appeal", func(t *testing.T) {
			full403 := `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + firstReason + `"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"` + appealURL + `","appeal_url_link_text":"` + appealText + `"}}]}}`
			omittedStatus403 := `{"error":{"message":"Terms violation","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + firstReason + `"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"` + appealURL + `","appeal_url_link_text":"` + appealText + `"}}]}}`
			firstHasAppeal := `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + firstReason + `","metadata":{"appeal_url":"` + appealURL + `","appeal_url_link_text":"` + appealText + `"}},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`

			v := parseAntigravityTOSViolation([]byte(full403))
			if v == nil || v.AppealURL != appealURL || v.AppealURLText != appealText {
				t.Fatalf("parseAntigravityTOSViolation(full403) = %+v, want url=%q text=%q", v, appealURL, appealText)
			}

			for _, raw := range []string{full403, omittedStatus403, firstHasAppeal} {
				vs := parseAntigravityTOSViolationForStatus(http.StatusForbidden, []byte(raw))
				if vs == nil || vs.AppealURL != appealURL || vs.AppealURLText != appealText {
					t.Fatalf("parseAntigravityTOSViolationForStatus(403, %s) = %+v, want url=%q text=%q", raw, vs, appealURL, appealText)
				}
				sErr := newAntigravityStatusErrWithHeaders(http.StatusForbidden, nil, []byte(raw))
				if !sErr.IsTerminalTOSViolation() || sErr.ErrorCode() != "tos_violation" {
					t.Fatalf("newAntigravityStatusErrWithHeaders(403, %s) = (tos=%v code=%q), want (true, tos_violation)", raw, sErr.IsTerminalTOSViolation(), sErr.ErrorCode())
				}
				meta := sErr.TOSAppealMetadata()
				if meta["tos_appeal_url"] != appealURL || meta["tos_appeal_url_text"] != appealText {
					t.Fatalf("TOSAppealMetadata(%s) = %+v, want url=%q text=%q", raw, meta, appealURL, appealText)
				}
			}
		})
	}
}
