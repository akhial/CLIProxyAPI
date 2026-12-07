package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type issue7751NetTimeoutError struct{}

func (issue7751NetTimeoutError) Error() string   { return "dial tcp 10.0.0.1:443: i/o timeout" }
func (issue7751NetTimeoutError) Timeout() bool   { return true }
func (issue7751NetTimeoutError) Temporary() bool { return true }

type issue7751StaticRTProvider struct {
	rt http.RoundTripper
}

func (p issue7751StaticRTProvider) RoundTripperFor(*cliproxyauth.Auth) http.RoundTripper {
	return p.rt
}

func TestMissingAntigravityProjectIDError_NilCauseIsCredentialScopedNon400(t *testing.T) {
	err := missingAntigravityProjectIDError(nil)
	if err.StatusCode() == http.StatusBadRequest {
		t.Fatalf("StatusCode() = %d, must not classify missing project_id as HTTP 400 client fault", err.StatusCode())
	}
	if err.StatusCode() != http.StatusServiceUnavailable {
		t.Fatalf("StatusCode() = %d, want %d", err.StatusCode(), http.StatusServiceUnavailable)
	}
	if !err.IsCredentialScoped() {
		t.Fatal("IsCredentialScoped() = false, want true for missing project_id")
	}
	if gotCode := err.ErrorCode(); gotCode != "" {
		t.Fatalf("ErrorCode() = %q, want empty (must not be transient_transport or credential_quota)", gotCode)
	}
	resultErr := cliproxyauth.ResultErrorFromError(err)
	if resultErr == nil {
		t.Fatal("ResultErrorFromError() = nil")
	}
	if resultErr.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("ResultError.HTTPStatus = %d, want %d", resultErr.HTTPStatus, http.StatusServiceUnavailable)
	}
	if resultErr.Code == cliproxyauth.ErrorCodeTransientTransport || resultErr.Code == cliproxyauth.ErrorCodeCredentialQuota || resultErr.Code == cliproxyauth.ErrorCodeRequestScoped {
		t.Fatalf("ResultError.Code = %q, must not be transient_transport, credential_quota, or request_scoped", resultErr.Code)
	}
}

func TestMissingAntigravityProjectIDError_TransportErrorPreservesUnwrapAndTransientClassification(t *testing.T) {
	cause := fmt.Errorf("execute request: %w", issue7751NetTimeoutError{})
	err := missingAntigravityProjectIDError(cause)
	if err.StatusCode() == http.StatusBadRequest {
		t.Fatalf("StatusCode() = %d, transport timeout must not map to HTTP 400", err.StatusCode())
	}
	if err.StatusCode() != 0 {
		t.Fatalf("StatusCode() = %d, want 0 for status-less transport failure", err.StatusCode())
	}
	if err.IsCredentialScoped() {
		t.Fatal("IsCredentialScoped() = true, transport timeout must not be credential-scoped")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || netErr == nil || !netErr.Timeout() {
		t.Fatalf("errors.As(err, &net.Error) failed to unwrap timeout cause: %v", err)
	}
	if gotCode := err.ErrorCode(); gotCode != cliproxyauth.ErrorCodeTransientTransport {
		t.Fatalf("ErrorCode() = %q, want %q", gotCode, cliproxyauth.ErrorCodeTransientTransport)
	}
	resultErr := cliproxyauth.ResultErrorFromError(err)
	if resultErr == nil || resultErr.Code != cliproxyauth.ErrorCodeTransientTransport {
		t.Fatalf("ResultErrorFromError() = %+v, want Code=%q", resultErr, cliproxyauth.ErrorCodeTransientTransport)
	}
}

func TestMissingAntigravityProjectIDError_PreservesCauseTOSViolationAndMetadata(t *testing.T) {
	cause := statusErr{
		code:             http.StatusForbidden,
		msg:              "upstream TOS_VIOLATION",
		credentialScoped: true,
		tosViolation:     true,
		tosAppealURL:     "https://forms.gle/test-appeal-7751",
		tosAppealURLText: "Submit Appeal",
	}
	err := missingAntigravityProjectIDError(cause)
	if err.StatusCode() != http.StatusForbidden {
		t.Fatalf("StatusCode() = %d, want %d", err.StatusCode(), http.StatusForbidden)
	}
	if !err.IsTerminalTOSViolation() {
		t.Fatal("IsTerminalTOSViolation() = false, want true")
	}
	if !err.IsCredentialScoped() {
		t.Fatal("IsCredentialScoped() = false, want true")
	}
	if gotCode := err.ErrorCode(); gotCode != "tos_violation" {
		t.Fatalf("ErrorCode() = %q, want %q", gotCode, "tos_violation")
	}
	meta := err.TOSAppealMetadata()
	if meta["tos_appeal_url"] != "https://forms.gle/test-appeal-7751" || meta["tos_appeal_url_text"] != "Submit Appeal" {
		t.Fatalf("TOSAppealMetadata() = %+v, want appeal URL and text preserved", meta)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("errors.Is(err, cause) = false, want Unwrap() to preserve cause")
	}
}

func TestAntigravityPrepareRequestAuth_Discovery429PreservesRetryDelayAndUnwrap_Issue7751(t *testing.T) {
	const rateLimitBody = `{"error":{"code":429,"message":"Too Many Requests","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"37s"}]}}`
	exec := NewAntigravityExecutor(&config.Config{})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(rateLimitBody)),
		}, nil
	}))

	_, errPrepare := exec.PrepareRequestAuth(ctx, &cliproxyauth.Auth{
		Metadata: map[string]any{
			"access_token": "rate-limited-token",
			"expired":      time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		},
	})
	if errPrepare == nil {
		t.Fatal("PrepareRequestAuth() = nil, want 429 error")
	}
	var httpErr *antigravity.HTTPStatusError
	if !errors.As(errPrepare, &httpErr) || httpErr == nil || httpErr.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("errors.As(errPrepare, &HTTPStatusError) failed: %T (%v)", errPrepare, errPrepare)
	}
	sErr, ok := errPrepare.(statusErr)
	if !ok {
		t.Fatalf("errPrepare type = %T, want statusErr", errPrepare)
	}
	if !sErr.IsCredentialScoped() {
		t.Fatal("IsCredentialScoped() = false, want true for discovery 429")
	}
	if sErr.RetryAfter() == nil || *sErr.RetryAfter() != 37*time.Second {
		t.Fatalf("RetryAfter() = %v, want 37s parsed from Google RPC RetryInfo", sErr.RetryAfter())
	}
}

func TestAntigravityPrepareRequestAuth_ExpiredTokenSingleDiscoveryPreservesTOSAnd429_Issue7751(t *testing.T) {
	t.Run("expired token first discovery 403 TOS_VIOLATION is not dropped by duplicate discovery", func(t *testing.T) {
		const tosBody = `{"error":{"code":403,"message":"Violation of Terms of Service","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","domain":"cloudcode-pa.googleapis.com","metadata":{"appeal_url":"https://forms.gle/expiredTokenAppeal","appeal_url_link_text":"Appeal Now"}}]}}`
		var loadCalls atomic.Int32
		var tokenCalls atomic.Int32
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				tokenCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"refreshed-access-tos","expires_in":3600}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				call := loadCalls.Add(1)
				if call == 1 {
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tosBody)),
					}, nil
				}
				return nil, issue7751NetTimeoutError{}
			default:
				t.Errorf("unexpected HTTP request: %s %s", req.Method, req.URL.String())
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("{}")),
				}, nil
			}
		})

		exec := NewAntigravityExecutor(&config.Config{})
		expired := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
		auth := &cliproxyauth.Auth{
			ID:       "ag-expired-tos-" + uuid.NewString(),
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token":  "stale-token",
				"refresh_token": t.Name() + "-refresh-" + uuid.NewString(),
				"expired":       expired,
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
		_, errPrepare := exec.PrepareRequestAuth(ctx, auth)
		if errPrepare == nil {
			t.Fatal("PrepareRequestAuth() = nil, want 403 TOS_VIOLATION error")
		}
		if got := tokenCalls.Load(); got != 1 {
			t.Fatalf("oauth token refresh calls = %d, want 1", got)
		}
		if got := loadCalls.Load(); got != 1 {
			t.Fatalf("loadCodeAssist calls = %d, want 1 (single discovery)", got)
		}
		var sErr statusErr
		if !errors.As(errPrepare, &sErr) {
			t.Fatalf("expected statusErr, got %T (%v)", errPrepare, errPrepare)
		}
		if sErr.StatusCode() != http.StatusForbidden || !sErr.IsTerminalTOSViolation() {
			t.Fatalf("status=%d IsTerminalTOSViolation=%v, want 403 and true", sErr.StatusCode(), sErr.IsTerminalTOSViolation())
		}
		meta := sErr.TOSAppealMetadata()
		if meta["tos_appeal_url"] != "https://forms.gle/expiredTokenAppeal" || meta["tos_appeal_url_text"] != "Appeal Now" {
			t.Fatalf("TOSAppealMetadata() = %+v, want appeal URL and text", meta)
		}
	})

	t.Run("expired token first discovery 429 Retry-After is not dropped by duplicate discovery", func(t *testing.T) {
		var loadCalls atomic.Int32
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"refreshed-access-429","expires_in":3600}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				call := loadCalls.Add(1)
				if call == 1 {
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Retry-After": {"45"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":429,"message":"rate limited"}}`)),
					}, nil
				}
				return nil, issue7751NetTimeoutError{}
			default:
				t.Errorf("unexpected HTTP request: %s %s", req.Method, req.URL.String())
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("{}")),
				}, nil
			}
		})

		exec := NewAntigravityExecutor(&config.Config{})
		expired := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
		auth := &cliproxyauth.Auth{
			ID:       "ag-expired-429-" + uuid.NewString(),
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token":  "stale-token",
				"refresh_token": t.Name() + "-refresh-" + uuid.NewString(),
				"expired":       expired,
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
		_, errPrepare := exec.PrepareRequestAuth(ctx, auth)
		if errPrepare == nil {
			t.Fatal("PrepareRequestAuth() = nil, want 429 error")
		}
		if got := loadCalls.Load(); got != 1 {
			t.Fatalf("loadCodeAssist calls = %d, want 1 (single discovery)", got)
		}
		var sErr statusErr
		if !errors.As(errPrepare, &sErr) {
			t.Fatalf("expected statusErr, got %T (%v)", errPrepare, errPrepare)
		}
		if sErr.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("StatusCode() = %d, want 429", sErr.StatusCode())
		}
		if sErr.RetryAfter() == nil || *sErr.RetryAfter() != 45*time.Second {
			t.Fatalf("RetryAfter() = %v, want 45s", sErr.RetryAfter())
		}
		if !sErr.IsCredentialScoped() {
			t.Fatal("IsCredentialScoped() = false, want true for upstream 429 during project discovery")
		}
	})
}

func TestAntigravityPrepareRequestAuth_IncompleteOnboardingPollingIsTransientNotCredentialFault_Issue7751(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(req.URL.Path, ":loadCodeAssist"):
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"allowedTiers":[{"id":"free-tier","isDefault":true}]}`)),
				}, nil
			case strings.HasSuffix(req.URL.Path, ":onboardUser"):
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"done":false}`)),
				}, nil
			default:
				t.Errorf("unexpected HTTP request: %s %s", req.Method, req.URL.String())
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("{}")),
				}, nil
			}
		})

		exec := NewAntigravityExecutor(&config.Config{})
		future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
		_, errPrepare := exec.PrepareRequestAuth(ctx, &cliproxyauth.Auth{
			Metadata: map[string]any{
				"access_token": "onboarding-in-progress-token",
				"expired":      future,
			},
		})
		if errPrepare == nil {
			t.Fatal("PrepareRequestAuth() = nil, want incomplete onboarding error")
		}
		var sErr statusErr
		if !errors.As(errPrepare, &sErr) {
			t.Fatalf("expected statusErr, got %T (%v)", errPrepare, errPrepare)
		}
		if sErr.StatusCode() == http.StatusBadRequest {
			t.Fatalf("StatusCode() = 400, must not classify incomplete onboarding as client fault")
		}
		if sErr.IsCredentialScoped() {
			t.Fatalf("IsCredentialScoped() = true, want false so credential is not cooled as missing project_id when onboarding did not complete")
		}
		if sErr.ErrorCode() != cliproxyauth.ErrorCodeTransientTransport {
			t.Fatalf("ErrorCode() = %q, want %q", sErr.ErrorCode(), cliproxyauth.ErrorCodeTransientTransport)
		}
		resultErr := cliproxyauth.ResultErrorFromError(errPrepare)
		if resultErr == nil || resultErr.Code != cliproxyauth.ErrorCodeTransientTransport {
			t.Fatalf("ResultErrorFromError(errPrepare) = %+v, want Code=%q", resultErr, cliproxyauth.ErrorCodeTransientTransport)
		}
	})
}
