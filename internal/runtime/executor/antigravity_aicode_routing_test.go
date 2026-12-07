package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAntigravityAICodeCreditsRefreshViaQuotaStatus(t *testing.T) {
	makeCreditsAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-" + id,
				"project_id":    "proj-credits",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	t.Run("v1alpha refreshes credits via GET /v1alpha:fetchQuotaStatus", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var quotaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"quota-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				if req.Method != http.MethodGet {
					t.Fatalf("method = %s, want GET", req.Method)
				}
				if got := req.Header.Get("Authorization"); got != "Bearer quota-tok" {
					t.Fatalf("Authorization = %q, want Bearer quota-tok", got)
				}
				quotaCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"test-quota","remainingFraction":1}]}]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"1500","minimumUsableCreditAmount":"25"}]}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeCreditsAuth("quota-v1alpha")
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		if quotaCalls.Load() != 1 {
			t.Fatalf("quotaCalls = %d, want 1", quotaCalls.Load())
		}
		hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
		if !ok || !hint.Known || !hint.Available || hint.CreditAmount != 1500 || hint.MinCreditAmount != 25 {
			t.Fatalf("credits hint = (%+v, %v), want Available=true CreditAmount=1500 MinCreditAmount=25", hint, ok)
		}
	})

	t.Run("auto mode with dark-launch-aicode-quota-status and preprod calls preprod fetchQuotaStatus", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var preprodQuotaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"dl-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://preprod-aicode.sandbox.googleapis.com/v1alpha:fetchQuotaStatus":
				preprodQuotaCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"test-quota","remainingFraction":1}]}]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"900","minimumUsableCreditAmount":"10"}]}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeCreditsAuth("quota-dark-launch")
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
			ExperimentFlags: map[string]bool{
				cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:  false,
				cliproxyauth.AntigravityAICodeFlagUsePreprodEndpoint: true,
				helps.AntigravityAICodeFlagDarkLaunchQuotaStatus:     true,
			},
			FlagsLoaded:      true,
			RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
		})
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		if preprodQuotaCalls.Load() != 1 {
			t.Fatalf("preprodQuotaCalls = %d, want 1", preprodQuotaCalls.Load())
		}
		hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
		if !ok || !hint.Known || !hint.Available || hint.CreditAmount != 900 {
			t.Fatalf("credits hint = (%+v, %v), want Available=true CreditAmount=900", hint, ok)
		}
	})

	t.Run("businessaicode fetchQuotaStatus sends ?parent= and parses overageInfo", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var bizQuotaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"biz-quota-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://businessaicode.googleapis.com/v1alpha:fetchQuotaStatus?parent=projects%2Fbiz-q-1":
				if got := req.Header.Get("X-Goog-User-Project"); got != "biz-q-1" {
					t.Fatalf("X-Goog-User-Project = %q, want biz-q-1", got)
				}
				bizQuotaCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"overageInfo":{"enabled":true}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeCreditsAuth("quota-biz")
		auth.Attributes = map[string]string{
			"base_url":      "https://businessaicode.googleapis.com",
			"auth_mode":     "business_licensed_enterprise",
			"quota_project": "projects/biz-q-1",
		}
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		if bizQuotaCalls.Load() != 1 {
			t.Fatalf("bizQuotaCalls = %d, want 1", bizQuotaCalls.Load())
		}
		hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
		if !ok || !hint.Known || !hint.Available {
			t.Fatalf("business overage credits hint = (%+v, %v), want Known=true Available=true", hint, ok)
		}
	})

	t.Run("scope-insufficient on fetchQuotaStatus stops without probing loadCodeAssist", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var quotaCalls, loadCalls atomic.Int32
		var totalCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			totalCalls.Add(1)
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"scoped-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				quotaCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				loadCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"2000","minimumCreditAmountForUsage":"20"}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeCreditsAuth("quota-scope-fallback")
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		if totalCalls.Load() != 2 || quotaCalls.Load() != 1 || loadCalls.Load() != 0 {
			t.Errorf("calls total/quota/load = %d/%d/%d, want 2/1/0", totalCalls.Load(), quotaCalls.Load(), loadCalls.Load())
		}
		if hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth); ok && (hint.Known || hint.Available) {
			t.Errorf("refusal unexpectedly published a credits hint: %+v", hint)
		}
	})

	t.Run("v1internal mode makes zero v1alpha calls and sends FULL_ELIGIBILITY_CHECK to loadCodeAssist", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var loadCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist" {
				t.Fatalf("v1internal mode must not call %s", req.URL.String())
			}
			if got := ojson.GetBytesNoCopy(body, "mode").String(); got != "FULL_ELIGIBILITY_CHECK" {
				t.Fatalf("loadCodeAssist mode = %q, want FULL_ELIGIBILITY_CHECK", got)
			}
			loadCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"500","minimumCreditAmountForUsage":"10"}]}}`)),
			}, nil
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeCreditsAuth("quota-v1internal-only")
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		if loadCalls.Load() != 1 {
			t.Fatalf("loadCalls = %d, want 1", loadCalls.Load())
		}
	})

	t.Run("403 TOS_VIOLATION on fetchQuotaStatus stops without falling back to loadCodeAssist", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var quotaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"tos-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				quotaCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected fallback call after TOS_VIOLATION: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeCreditsAuth("quota-tos-stop")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		if quotaCalls.Load() != 1 {
			t.Fatalf("quotaCalls = %d, want 1", quotaCalls.Load())
		}
	})
}

func TestAntigravityAICodeCreditsProbeIsolatedTransportAndContextPolicy(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	t.Run("probe client uses dedicated proxy-aware HTTP/1.1 no-ALPN transport with ErrUseLastResponse", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.ProxyURL = "http://127.0.0.1:18080"
		auth := &cliproxyauth.Auth{ID: "probe-transport-iso", Provider: "antigravity"}

		sharedClient := newAntigravityHTTPClient(context.Background(), cfg, auth, 0)
		probeClient, cleanup := newAntigravityAICodeCreditsProbeHTTPClient(context.Background(), cfg, auth)
		defer cleanup()

		probeTr, ok := probeClient.Transport.(*http.Transport)
		if !ok || probeTr == nil {
			t.Fatalf("probeClient.Transport = %T, want non-nil *http.Transport", probeClient.Transport)
		}
		if sharedTr, okShared := sharedClient.Transport.(*http.Transport); okShared && sharedTr == probeTr {
			t.Fatal("probeClient must not share *http.Transport with inference client")
		}
		if probeTr.ForceAttemptHTTP2 {
			t.Fatal("probeClient transport must keep ForceAttemptHTTP2=false (HTTP/1.1)")
		}
		if probeTr.TLSNextProto == nil || len(probeTr.TLSNextProto) != 0 {
			t.Fatalf("probeClient transport must disable ALPN HTTP/2 (TLSNextProto=%v)", probeTr.TLSNextProto)
		}
		if probeTr.MaxIdleConnsPerHost != -1 {
			t.Fatalf("probeClient MaxIdleConnsPerHost = %d, want -1", probeTr.MaxIdleConnsPerHost)
		}
		if probeClient.CheckRedirect == nil || probeClient.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
			t.Fatal("probeClient.CheckRedirect must return http.ErrUseLastResponse")
		}
		if probeTr.Proxy == nil {
			t.Fatal("probeClient transport must preserve proxy configuration")
		}
		testReq, _ := http.NewRequest(http.MethodGet, "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus", nil)
		proxyURL, errProxy := probeTr.Proxy(testReq)
		if errProxy != nil || proxyURL == nil || proxyURL.String() != "http://127.0.0.1:18080" {
			t.Fatalf("probeClient proxy = (%v, %v), want http://127.0.0.1:18080", proxyURL, errProxy)
		}
	})

	t.Run("token acquisition is bounded while fetchQuotaStatus has no deadline and cancels on superseding", func(t *testing.T) {
		var tokenHadDeadline atomic.Bool
		var quotaHadDeadline atomic.Bool
		quotaStarted := make(chan struct{}, 1)
		quotaCanceled := make(chan struct{}, 1)

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				_, hasDeadline := req.Context().Deadline()
				tokenHadDeadline.Store(hasDeadline)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"iso-probe-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				_, hasDeadline := req.Context().Deadline()
				quotaHadDeadline.Store(hasDeadline)
				select {
				case quotaStarted <- struct{}{}:
				default:
				}
				<-req.Context().Done()
				select {
				case quotaCanceled <- struct{}{}:
				default:
				}
				return nil, req.Context().Err()
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)
		authOld := &cliproxyauth.Auth{
			ID:                "probe-ctx-policy-" + t.Name(),
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-probe-old",
				"project_id":    "proj-probe",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.queueAntigravityCreditsRefresh(ctx, authOld, "broad-tok", antigravityCreditsHintRefreshTimeout)

		select {
		case <-quotaStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for fetchQuotaStatus to start")
		}
		if !tokenHadDeadline.Load() {
			t.Fatal("expected credential acquisition (/token) to have a bounded timeout deadline")
		}
		if quotaHadDeadline.Load() {
			t.Fatal("expected post-connection v1alpha:fetchQuotaStatus request context to have NO timeout deadline")
		}

		// Superseding with a newer auth scope must cancel the in-flight fetchQuotaStatus request immediately.
		authNew := authOld.Clone()
		authNew.RegistrationEpoch = 2
		authNew.Metadata["refresh_token"] = "rt-probe-new"
		_, _ = advanceAntigravityCreditsRefreshRegistry(authNew, false)

		select {
		case <-quotaCanceled:
		case <-time.After(5 * time.Second):
			t.Fatal("expected superseding task to cancel in-flight fetchQuotaStatus immediately")
		}
	})
}

func TestAntigravityAICodeDarkLaunchQuotaStatusShadowOnly(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var loadCalls, quotaCalls atomic.Int32
	shadowSawRequest := make(chan struct{}, 1)
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"shadow-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
			loadCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"0","minimumCreditAmountForUsage":"10"}]}}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
			quotaCalls.Add(1)
			select {
			case shadowSawRequest <- struct{}{}:
			default:
			}
			// Return a conflicting positive balance from shadow probe; must NEVER mutate production state.
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"9999","minimumUsableCreditAmount":"10"}]}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "shadow-only-quota",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-shadow-only",
			"project_id":    "proj-shadow",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:  false,
			cliproxyauth.AntigravityAICodeFlagUsePreprodEndpoint: false,
			helps.AntigravityAICodeFlagDarkLaunchQuotaStatus:     true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
	})

	exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
	select {
	case <-shadowSawRequest:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for decoupled shadow fetchQuotaStatus probe")
	}
	if rawState, okState := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(auth)); okState {
		if st, okCast := rawState.(*antigravityCreditsHintRefreshState); okCast && st != nil {
			st.mu.Lock()
			doneCh := st.shadowDone
			st.mu.Unlock()
			if doneCh != nil {
				select {
				case <-doneCh:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for decoupled shadow probe completion")
				}
			}
		}
	}
	if loadCalls.Load() != 1 || quotaCalls.Load() != 1 {
		t.Fatalf("loadCalls=%d quotaCalls=%d, want 1/1 (authoritative loadCodeAssist + shadow fetchQuotaStatus)", loadCalls.Load(), quotaCalls.Load())
	}
	hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
	if !ok || !hint.Known || hint.Available || hint.CreditAmount != 0 {
		t.Fatalf("shadow probe mutated production credits hint: (%+v, %v), want Available=false CreditAmount=0 from loadCodeAssist", hint, ok)
	}
	avail, errBal := antigravityAuthHasCreditsRequired(ctx, auth)
	if errBal != nil || avail {
		t.Fatalf("antigravityAuthHasCreditsRequired = (%v, %v), want (false, nil)", avail, errBal)
	}
}

func TestAntigravityCreditsExactInt64ComparisonAndPersistence(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	// 9007199254740992 (2^53) and 9007199254740993 (2^53 + 1) collapse to the
	// same float64 value (9007199254740992.0). Exact int64 comparison must report
	// unavailable when balance < min both immediately and after cache/Home KV reload.
	const (
		belowMin = "9007199254740992"
		exactMin = "9007199254740993"
	)

	runCase := func(t *testing.T, name string, useHomeKV bool, creditStr, minStr string, wantAvail bool) {
		t.Run(name, func(t *testing.T) {
			if useHomeKV {
				kv := newFakeAntigravityKVClient()
				useFakeAntigravityKVClient(t, kv, true, nil)
			}
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.Body != nil {
					_, _ = io.ReadAll(req.Body)
				}
				switch req.URL.String() {
				case "https://oauth2.googleapis.com/token":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"int64-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"test-quota","remainingFraction":1}]}]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"` + creditStr + `","minimumUsableCreditAmount":"` + minStr + `"}]}`)),
					}, nil
				default:
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
			})
			cfg := &config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
				Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			}
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:                "exact-int64-" + name,
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token":  "broad-tok",
					"refresh_token": "rt-" + name,
					"project_id":    "proj-int64",
					"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")

			hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
			if !ok || !hint.Known || hint.Available != wantAvail {
				t.Fatalf("immediate hint = (%+v, %v), want Known=true Available=%v", hint, ok, wantAvail)
			}
			// Clear the hint so antigravityAuthHasCreditsRequired must reload the
			// persisted balance from in-memory cache or Home KV and recompute availability.
			if useHomeKV {
				if hintKey := cliproxyauth.AntigravityCreditsHintKVKey(auth); hintKey != "" {
					if kvClient, homeMode, errClient := currentAntigravityKVClient(); homeMode && errClient == nil && kvClient != nil {
						_, _ = kvClient.KVDel(ctx, hintKey)
					}
				}
			}
			cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{})

			reloadedAvail, errReload := antigravityAuthHasCreditsRequired(ctx, auth)
			if errReload != nil || reloadedAvail != wantAvail {
				t.Fatalf("reloaded antigravityAuthHasCreditsRequired = (%v, %v), want (%v, nil)", reloadedAvail, errReload, wantAvail)
			}
			hintAfterReload, okAfter := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
			if !okAfter || !hintAfterReload.Known || hintAfterReload.Available != wantAvail {
				t.Fatalf("post-reload hint = (%+v, %v), want Available=%v", hintAfterReload, okAfter, wantAvail)
			}
		})
	}

	runCase(t, "in_memory_below_min_2pow53", false, belowMin, exactMin, false)
	runCase(t, "in_memory_exact_min_2pow53_plus_1", false, exactMin, exactMin, true)
	runCase(t, "home_kv_below_min_2pow53", true, belowMin, exactMin, false)
	runCase(t, "home_kv_exact_min_2pow53_plus_1", true, exactMin, exactMin, true)

	// Also verify v1internal loadCodeAssist path preserves exact int64 comparison across reload.
	t.Run("loadCodeAssist_below_min_2pow53", func(t *testing.T) {
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.ReadAll(req.Body)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"` + belowMin + `","minimumCreditAmountForUsage":"` + exactMin + `"}]}}`)),
			}, nil
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "exact-int64-loadcodeassist",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-lca",
				"project_id":    "proj-lca",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{})
		if avail, err := antigravityAuthHasCreditsRequired(ctx, auth); err != nil || avail {
			t.Fatalf("loadCodeAssist reloaded availability = (%v, %v), want (false, nil)", avail, err)
		}
	})
}

func TestAntigravityAICodeDarkLaunchShadowDecoupledFromStateTask(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var loadCalls, quotaCalls atomic.Int32
	shadowEntered := make(chan struct{}, 1)
	releaseShadow := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(releaseShadow) }) }
	t.Cleanup(closeRelease)

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"shadow-decoupled-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
			callNum := loadCalls.Add(1)
			amt := "100"
			if callNum >= 2 {
				amt = "500"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"` + amt + `","minimumCreditAmountForUsage":"10"}]}}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
			quotaCalls.Add(1)
			select {
			case shadowEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseShadow:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"9999","minimumUsableCreditAmount":"10"}]}`)),
				}, nil
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "shadow-decoupled-auth",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-shadow-decoupled",
			"project_id":    "proj-shadow-dec",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:  false,
			cliproxyauth.AntigravityAICodeFlagUsePreprodEndpoint: false,
			helps.AntigravityAICodeFlagDarkLaunchQuotaStatus:     true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
	})

	// 1) First authoritative refresh completes promptly and launches decoupled shadow probe.
	exec.queueAntigravityCreditsRefresh(ctx, auth, "broad-tok", antigravityCreditsHintRefreshTimeout)
	select {
	case <-shadowEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shadow fetchQuotaStatus probe to start")
	}

	rawState, okState := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(auth))
	if !okState {
		t.Fatal("expected refresh state registered for auth")
	}
	state := rawState.(*antigravityCreditsHintRefreshState)
	state.mu.Lock()
	task1 := state.task
	shadowDone := state.shadowDone
	state.mu.Unlock()
	if task1 != nil {
		select {
		case <-task1.done:
		case <-time.After(5 * time.Second):
			t.Fatal("authoritative task 1 blocked on hung shadow probe")
		}
	}
	state.mu.Lock()
	if state.task != nil {
		state.mu.Unlock()
		t.Fatal("state.task must be released while shadow probe is still blocked")
	}
	if !state.shadowInFlight || shadowDone == nil {
		state.mu.Unlock()
		t.Fatal("expected shadowInFlight=true while shadow probe is blocked")
	}
	// Clear rate-limit timestamp so a second authoritative refresh can run immediately.
	state.lastAttempt = time.Time{}
	state.mu.Unlock()

	// 2) While shadow probe #1 is STILL blocked, a second authoritative refresh MUST succeed via loadCodeAssist
	// and duplicate shadow probes must be deduplicated.
	exec.queueAntigravityCreditsRefresh(ctx, auth, "broad-tok", antigravityCreditsHintRefreshTimeout)
	state.mu.Lock()
	task2 := state.task
	state.mu.Unlock()
	if task2 != nil {
		select {
		case <-task2.done:
		case <-time.After(5 * time.Second):
			t.Fatal("second authoritative refresh did not complete while shadow probe was blocked")
		}
	}
	if loadCalls.Load() != 2 {
		t.Fatalf("loadCalls = %d, want 2 (second authoritative refresh must not be blocked by hung shadow)", loadCalls.Load())
	}
	if quotaCalls.Load() != 1 {
		t.Fatalf("quotaCalls = %d, want 1 (duplicate shadow probe must be deduplicated)", quotaCalls.Load())
	}
	hint, okHint := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
	if !okHint || !hint.Known || !hint.Available || hint.CreditAmount != 500 {
		t.Fatalf("second authoritative credits hint = (%+v, %v), want CreditAmount=500", hint, okHint)
	}

	// 3) Unblock shadow probe cleanly and verify slot cleanup without mutating production balance.
	closeRelease()
	select {
	case <-shadowDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shadow probe to exit after unblock")
	}
	state.mu.Lock()
	stillInFlight := state.shadowInFlight
	state.mu.Unlock()
	if stillInFlight {
		t.Fatal("expected shadowInFlight=false after shadow probe exited")
	}
	hintAfter, okAfter := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
	if !okAfter || !hintAfter.Known || !hintAfter.Available || hintAfter.CreditAmount != 500 {
		t.Fatalf("shadow probe mutated production credits hint after unblock: (%+v, %v), want CreditAmount=500", hintAfter, okAfter)
	}
}

func TestAntigravityAICodeDarkLaunchShadowHonors403TOSViolation(t *testing.T) {
	resetAntigravityAICodeCaches()
	resetAntigravityCreditsRetryState()
	t.Cleanup(func() {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var loadCalls, quotaCalls atomic.Int32
	shadowEntered := make(chan struct{}, 1)
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"shadow-tos-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
			loadCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"300","minimumCreditAmountForUsage":"10"}]}}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
			quotaCalls.Add(1)
			select {
			case shadowEntered <- struct{}{}:
			default:
			}
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(antigravityTOSBody)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity: config.AntigravityConfig{
			AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto,
			TOSPauseWindow:     "1h",
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "shadow-tos-violation",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-shadow-tos",
			"project_id":    "proj-shadow-tos",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:  false,
			cliproxyauth.AntigravityAICodeFlagUsePreprodEndpoint: false,
			helps.AntigravityAICodeFlagDarkLaunchQuotaStatus:     true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
	})

	if antigravityInTOSPause(cfg, auth) {
		t.Fatal("antigravityInTOSPause() = true before shadow probe")
	}
	exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
	select {
	case <-shadowEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shadow probe to hit fetchQuotaStatus")
	}
	if rawState, okState := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(auth)); okState {
		if st, okCast := rawState.(*antigravityCreditsHintRefreshState); okCast && st != nil {
			st.mu.Lock()
			doneCh := st.shadowDone
			st.mu.Unlock()
			if doneCh != nil {
				select {
				case <-doneCh:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for shadow TOS probe completion")
				}
			}
		}
	}

	if loadCalls.Load() != 1 || quotaCalls.Load() != 1 {
		t.Fatalf("loadCalls=%d quotaCalls=%d, want 1/1", loadCalls.Load(), quotaCalls.Load())
	}
	if antigravityInTOSPause(cfg, auth) {
		t.Fatal("dark-launch shadow probe 403 TOS_VIOLATION must NOT mutate production pool TOS pause state")
	}
	hint, okHint := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
	if !okHint || !hint.Known || !hint.Available || hint.CreditAmount != 300 {
		t.Fatalf("shadow TOS probe mutated production credits hint: (%+v, %v), want Available=true CreditAmount=300 from loadCodeAssist", hint, okHint)
	}

	// Authoritative v1alpha fetchQuotaStatus 403 TOS_VIOLATION MUST still arm the protection pause.
	authCfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity: config.AntigravityConfig{
			AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			TOSPauseWindow:     "1h",
		},
	}
	authExec := NewAntigravityExecutor(authCfg)
	authExec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
	if !antigravityInTOSPause(authCfg, auth) {
		t.Fatal("expected authoritative v1alpha 403 TOS_VIOLATION to arm production protection pause")
	}
}

// isolateAntigravityCreditsRefresh clears process-global credits refresh state
// and local credits hints for auth before and after a test so repeated runs
// (e.g. -count>1) start with clean state and no in-flight refresh leaks.
func isolateAntigravityCreditsRefresh(t *testing.T, auth *cliproxyauth.Auth) {
	t.Helper()
	resetAntigravityCreditsRetryState()
	cliproxyauth.EvictAntigravityCreditsHint(auth.ID)
	t.Cleanup(func() {
		waitForAntigravityCreditsRefreshForAuth(t, auth)
		resetAntigravityCreditsRetryState()
		cliproxyauth.EvictAntigravityCreditsHint(auth.ID)
	})
}

// waitForAntigravityCreditsRefreshForAuth blocks until the background credits
// refresh queued for auth, if any, has completed and stored its hint.
func waitForAntigravityCreditsRefreshForAuth(t *testing.T, auth *cliproxyauth.Auth) {
	t.Helper()
	if value, ok := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(auth)); ok {
		waitForAntigravityCreditsRefresh(t, value.(*antigravityCreditsHintRefreshState))
	}
}

func TestAntigravityExecutorSkipsInvalidCustomAICodeBaseURLCandidates(t *testing.T) {
	t.Setenv("AICODE_ENDPOINT_URL", "")
	auth := &cliproxyauth.Auth{
		ID:         "exec-skip-http-to-meta",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "http://businessaicode.googleapis.com"},
		Metadata:   map[string]any{"base_url": "https://businessaicode.googleapis.com"},
	}
	if base, biz := resolveAntigravityAICodeBaseURL(auth); base != "https://aicode.googleapis.com" || biz {
		t.Fatalf("resolveAntigravityAICodeBaseURL() = (%q, %v), want (https://aicode.googleapis.com, false)", base, biz)
	}
	if base, preprod := resolveAntigravityAICodeBaseURLWithPreprod(auth, true); base != "https://preprod-aicode.sandbox.googleapis.com" || !preprod {
		t.Fatalf("resolveAntigravityAICodeBaseURLWithPreprod() = (%q, %v), want (https://preprod-aicode.sandbox.googleapis.com, true)", base, preprod)
	}
	crlfAuth := &cliproxyauth.Auth{
		ID:         "exec-crlf-only",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "https://businessaicode.googleapis.com\r\n"},
	}
	if base, biz := resolveAntigravityAICodeBaseURL(crlfAuth); base != "https://aicode.googleapis.com" || biz {
		t.Fatalf("resolveAntigravityAICodeBaseURL(crlf only) = (%q, %v), want (https://aicode.googleapis.com, false)", base, biz)
	}
}

func TestAntigravityCreditsLoadCodeAssistHTTP200InBandRPCErrorPreservesBalance(t *testing.T) {
	resetAntigravityAICodeCaches()
	resetAntigravityCreditsRetryState()
	t.Cleanup(func() {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	cases := []struct {
		name string
		body string
	}{
		{name: "top_level_503", body: `{"error":{"code":503,"status":"UNAVAILABLE","message":"backend down"}}`},
		{name: "response_wrapped_503", body: `{"response":{"error":{"code":14,"status":"UNAVAILABLE","message":"wrapped down"}}}`},
		{name: "array_wrapped_503", body: `[{"error":{"code":503,"status":"UNAVAILABLE","message":"array down"}}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var loadCalls atomic.Int32
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.Body != nil {
					_, _ = io.ReadAll(req.Body)
				}
				if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist" {
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
				if loadCalls.Add(1) == 1 {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"250","minimumCreditAmountForUsage":"10"}]}}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})

			cfg := &config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
				Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
			}
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:                "credits-rpc-200-" + tc.name,
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token": "broad-tok",
					"project_id":   "proj-rpc-200",
					"expired":      time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

			// 1. Seed valid credits balance = 250.
			exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
			hintBefore, okBefore := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
			if !okBefore || !hintBefore.Known || !hintBefore.Available || hintBefore.CreditAmount != 250 {
				t.Fatalf("seeded hint = (%+v, %v), want Available=true CreditAmount=250", hintBefore, okBefore)
			}

			// 2. Refresh receives HTTP 200 in-band RPC 503 error -> MUST preserve prior balance!
			exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
			if loadCalls.Load() != 2 {
				t.Fatalf("loadCalls = %d, want 2", loadCalls.Load())
			}
			hintAfter, okAfter := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
			if !okAfter || !hintAfter.Known || !hintAfter.Available || hintAfter.CreditAmount != 250 {
				t.Fatalf("HTTP 200 in-band RPC error wiped prior credits balance: (%+v, %v), want Available=true CreditAmount=250", hintAfter, okAfter)
			}
		})
	}
}

func TestAntigravityHomeAICodeTokenVerifiedBindingE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	origFetcher := antigravityHomeAICodeTokenFetcher
	origNow := antigravityNow
	antigravityHomeAICodeTokenFetcher = nil
	currentTime := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	antigravityNow = func() time.Time { return currentTime }
	t.Cleanup(func() {
		antigravityHomeAICodeTokenFetcher = origFetcher
		antigravityNow = origNow
		resetAntigravityAICodeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var homeCalls atomic.Int32
	var mu sync.Mutex
	var replyPayload string
	var lastHomeKey string
	homeCfg := startAntigravityMockHomeRefreshServer(t, func(_, key string) []byte {
		if ojson.Get(key, "type").String() != "aicode-token" {
			return nil
		}
		homeCalls.Add(1)
		mu.Lock()
		lastHomeKey = key
		defer mu.Unlock()
		return []byte(replyPayload)
	})
	setHomeReply := func(payload string) {
		mu.Lock()
		replyPayload = payload
		mu.Unlock()
	}

	cfg := &config.Config{
		Home:        homeCfg,
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	}
	exec := NewAntigravityExecutor(cfg)

	// 1. Auth with empty grantScope AND empty observedAccessTokenSHA256 is rejected locally without calling Home.
	authUnbound := &cliproxyauth.Auth{
		ID:                "home-unbound-ag",
		Index:             "home-idx-unbound",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata:          map[string]any{},
	}
	cliproxyauth.StoreAntigravityModelCatalogFull(context.Background(), authUnbound, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint: true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(authUnbound, cfg),
	})
	if !exec.ShouldPrepareRequestAuth(authUnbound) {
		t.Fatal("ShouldPrepareRequestAuth(unbound Home auth) = false, want true")
	}
	tokUnbound, errUnbound := exec.ensureAICodeAccessToken(context.Background(), authUnbound)
	var unboundStatus statusErr
	if tokUnbound != "" || !errors.As(errUnbound, &unboundStatus) || unboundStatus.code != http.StatusUnauthorized || !unboundStatus.credentialScoped {
		t.Fatalf("ensureAICodeAccessToken(unbound) = (%q, %v), want credential-scoped 401", tokUnbound, errUnbound)
	}
	if homeCalls.Load() != 0 {
		t.Fatalf("unbound auth called Home %d time(s), want 0", homeCalls.Load())
	}
	if exec.isInAICodeScopeCooldown(authUnbound, antigravityNow()) {
		t.Fatal("unbound auth must NOT poison aicodeScopeCooldownCache")
	}

	// Build a stamped Home-dispatched credential with both grantScope and access_token hash.
	authStamped := &cliproxyauth.Auth{
		ID:                "home-stamped-ag",
		Index:             "home-idx-stamped",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":                      "broad-stamped-tok",
			"project_id":                        "proj-stamped",
			"expired":                           currentTime.Add(time.Hour).Format(time.RFC3339),
			"cpa_signature_cache_grant":         "grant-scope-stamped-1",
			"cpa_signature_cache_grant_binding": "",
		},
	}
	authStamped.Metadata["cpa_signature_cache_grant_binding"] = authStamped.AntigravitySignatureGrant("").Binding
	wantGrant := authStamped.AntigravitySignatureGrant("").Identity
	if wantGrant != "grant-scope-stamped-1" {
		t.Fatalf("unexpected fixture grant identity = %q", wantGrant)
	}

	// 2. Older/unverified Home response omitting verified_grant_scope is rejected without caching or poisoning cooldown.
	setHomeReply(`{"access_token":"unverified-older-home-tok","expires_in":3600}`)
	tokOld, errOld := exec.ensureAICodeAccessToken(context.Background(), authStamped)
	var oldStatus statusErr
	if tokOld != "" || !errors.As(errOld, &oldStatus) || oldStatus.code != http.StatusUnauthorized || !oldStatus.credentialScoped {
		t.Fatalf("ensureAICodeAccessToken(unverified older Home) = (%q, %v), want credential-scoped 401", tokOld, errOld)
	}
	if exec.isInAICodeScopeCooldown(authStamped, antigravityNow()) {
		t.Fatal("unverified older Home response must NOT poison aicodeScopeCooldownCache")
	}
	if _, cached := aicodeAccessTokenCache.Get(antigravityAICodeCacheKey(authStamped)); cached {
		t.Fatal("unverified older Home response must NOT populate aicodeAccessTokenCache")
	}

	// 3. Mismatched verified_grant_scope is rejected without caching or poisoning cooldown.
	setHomeReply(`{"access_token":"mismatched-grant-tok","expires_in":3600,"verified_grant_scope":"grant-scope-other"}`)
	tokMis, errMis := exec.ensureAICodeAccessToken(context.Background(), authStamped)
	var misStatus statusErr
	if tokMis != "" || !errors.As(errMis, &misStatus) || misStatus.code != http.StatusUnauthorized || !misStatus.credentialScoped {
		t.Fatalf("ensureAICodeAccessToken(mismatched grant) = (%q, %v), want credential-scoped 401", tokMis, errMis)
	}
	if exec.isInAICodeScopeCooldown(authStamped, antigravityNow()) {
		t.Fatal("mismatched verified_grant_scope must NOT poison aicodeScopeCooldownCache")
	}
	if _, cached := aicodeAccessTokenCache.Get(antigravityAICodeCacheKey(authStamped)); cached {
		t.Fatal("mismatched verified_grant_scope must NOT populate aicodeAccessTokenCache")
	}

	// 4. Verified Home response echoing matching verified_grant_scope and exact single auth/aicode scope succeeds and caches cleanly.
	setHomeReply(`{"access_token":"verified-grant-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-scope-stamped-1"}`)
	callsBeforeVerified := homeCalls.Load()
	tokOK1, errOK1 := exec.ensureAICodeAccessToken(context.Background(), authStamped)
	if errOK1 != nil || tokOK1 != "verified-grant-tok" {
		t.Fatalf("ensureAICodeAccessToken(verified grant) = (%q, %v), want (verified-grant-tok, nil)", tokOK1, errOK1)
	}
	if homeCalls.Load() != callsBeforeVerified+1 {
		t.Fatalf("homeCalls = %d, want %d", homeCalls.Load(), callsBeforeVerified+1)
	}
	tokOK2, errOK2 := exec.ensureAICodeAccessToken(context.Background(), authStamped)
	if errOK2 != nil || tokOK2 != "verified-grant-tok" {
		t.Fatalf("ensureAICodeAccessToken(cached verified grant) = (%q, %v), want (verified-grant-tok, nil)", tokOK2, errOK2)
	}
	if homeCalls.Load() != callsBeforeVerified+1 {
		t.Fatalf("cached verified grant token hit Home again: calls=%d, want %d", homeCalls.Load(), callsBeforeVerified+1)
	}

	// 5. Unstamped auth (grantScope == "", observedAccessTokenSHA256 != ""):
	//    rejects omitted verified_access_token_sha256, then succeeds & caches on matching verified_access_token_sha256.
	authHashOnly := &cliproxyauth.Auth{
		ID:                "home-hash-only-ag",
		Index:             "home-idx-hash-only",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token": "broad-hash-only-tok",
			"project_id":   "proj-hash-only",
			"expired":      currentTime.Add(time.Hour).Format(time.RFC3339),
		},
	}
	wantHash := cliproxyauth.AccessTokenSHA256(authHashOnly)
	if antigravityHomeGrantScope(authHashOnly) != "" || wantHash == "" {
		t.Fatalf("unexpected hash-only fixture: grant=%q hash=%q", antigravityHomeGrantScope(authHashOnly), wantHash)
	}

	setHomeReply(`{"access_token":"unverified-hash-tok","expires_in":3600}`)
	tokUnvHash, errUnvHash := exec.ensureAICodeAccessToken(context.Background(), authHashOnly)
	var unvHashStatus statusErr
	if tokUnvHash != "" || !errors.As(errUnvHash, &unvHashStatus) || unvHashStatus.code != http.StatusUnauthorized || !unvHashStatus.credentialScoped {
		t.Fatalf("ensureAICodeAccessToken(unverified hash-only) = (%q, %v), want credential-scoped 401", tokUnvHash, errUnvHash)
	}
	if exec.isInAICodeScopeCooldown(authHashOnly, antigravityNow()) {
		t.Fatal("unverified hash-only Home response must NOT poison aicodeScopeCooldownCache")
	}
	if _, cached := aicodeAccessTokenCache.Get(antigravityAICodeCacheKey(authHashOnly)); cached {
		t.Fatal("unverified hash-only Home response must NOT populate aicodeAccessTokenCache")
	}

	setHomeReply(`{"access_token":"verified-hash-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode","verified_access_token_sha256":"` + wantHash + `"}`)
	callsBeforeHash := homeCalls.Load()
	tokHash1, errHash1 := exec.ensureAICodeAccessToken(context.Background(), authHashOnly)
	if errHash1 != nil || tokHash1 != "verified-hash-tok" {
		t.Fatalf("ensureAICodeAccessToken(verified hash) = (%q, %v), want (verified-hash-tok, nil)", tokHash1, errHash1)
	}
	mu.Lock()
	gotHashKey := lastHomeKey
	mu.Unlock()
	if ojson.Get(gotHashKey, "grant_scope").Exists() {
		t.Fatalf("unstamped Home auth unexpectedly sent grant_scope: %s", gotHashKey)
	}
	if gotReqHash := ojson.Get(gotHashKey, "access_token_sha256").String(); gotReqHash != wantHash {
		t.Fatalf("unstamped Home auth access_token_sha256 = %q, want %q", gotReqHash, wantHash)
	}
	tokHash2, errHash2 := exec.ensureAICodeAccessToken(context.Background(), authHashOnly)
	if errHash2 != nil || tokHash2 != "verified-hash-tok" {
		t.Fatalf("ensureAICodeAccessToken(cached verified hash) = (%q, %v), want (verified-hash-tok, nil)", tokHash2, errHash2)
	}
	if homeCalls.Load() != callsBeforeHash+1 {
		t.Fatalf("cached verified hash token hit Home again: calls=%d, want %d", homeCalls.Load(), callsBeforeHash+1)
	}
}

func TestAntigravityAICodeCacheAndSingleflightBindingIsolation(t *testing.T) {
	resetAntigravityAICodeCaches()
	origFetcher := antigravityHomeAICodeTokenFetcher
	origNow := antigravityNow
	currentTime := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	antigravityNow = func() time.Time { return currentTime }
	t.Cleanup(func() {
		antigravityHomeAICodeTokenFetcher = origFetcher
		antigravityNow = origNow
		resetAntigravityAICodeCaches()
	})

	exec := NewAntigravityExecutor(&config.Config{
		Home: config.HomeConfig{Enabled: true},
	})

	// Two credentials with identical ID, Index, and RegistrationEpoch, NO grant
	// scope, and different nested Metadata["token"]["access_token"].
	authNestedA := &cliproxyauth.Auth{
		ID:                "shared-ag-id",
		Index:             "shared-ag-index",
		Provider:          "antigravity",
		RegistrationEpoch: 5,
		Metadata: map[string]any{
			"token": map[string]any{
				"access_token": "nested-broad-token-A",
			},
		},
	}
	authNestedB := &cliproxyauth.Auth{
		ID:                "shared-ag-id",
		Index:             "shared-ag-index",
		Provider:          "antigravity",
		RegistrationEpoch: 5,
		Metadata: map[string]any{
			"token": map[string]any{
				"access_token": "nested-broad-token-B",
			},
		},
	}
	digestA := cliproxyauth.AccessTokenSHA256(authNestedA)
	digestB := cliproxyauth.AccessTokenSHA256(authNestedB)
	keyA := antigravityAICodeCacheKey(authNestedA)
	keyB := antigravityAICodeCacheKey(authNestedB)
	if keyA == "" || keyB == "" || keyA == keyB {
		t.Fatalf("nested auth cache keys must be distinct and non-empty: keyA=%q keyB=%q", keyA, keyB)
	}
	if !strings.Contains(keyA, "access_sha256:"+digestA) || !strings.Contains(keyB, "access_sha256:"+digestB) {
		t.Fatalf("cache keys must carry exact full access_sha256 digest: keyA=%q keyB=%q", keyA, keyB)
	}

	// 1. Warm cache and scope cooldown isolation between nested-token credentials.
	var fetchCalls atomic.Int32
	antigravityHomeAICodeTokenFetcher = func(_ context.Context, authIndex, grantScope, observedSHA256 string) (string, int, error) {
		fetchCalls.Add(1)
		if grantScope != "" {
			t.Errorf("unexpected grantScope %q for unstamped nested-token auth", grantScope)
		}
		switch observedSHA256 {
		case digestA:
			return "aicode-tok-for-A", 3600, nil
		case digestB:
			return "aicode-tok-for-B", 3600, nil
		default:
			return "", 0, home.ErrAuthNotFound
		}
	}

	tokA, errA := exec.ensureAICodeAccessToken(context.Background(), authNestedA)
	if errA != nil || tokA != "aicode-tok-for-A" {
		t.Fatalf("ensureAICodeAccessToken(A) = (%q, %v), want (aicode-tok-for-A, nil)", tokA, errA)
	}
	tokB, errB := exec.ensureAICodeAccessToken(context.Background(), authNestedB)
	if errB != nil || tokB != "aicode-tok-for-B" {
		t.Fatalf("ensureAICodeAccessToken(B) = (%q, %v), want (aicode-tok-for-B, nil) without hitting A warm cache", tokB, errB)
	}
	if fetchCalls.Load() != 2 {
		t.Fatalf("fetchCalls = %d, want 2 (A and B must not share warm cache)", fetchCalls.Load())
	}

	// Marking A in scope cooldown must not put B in cooldown.
	exec.markAICodeScopeMissing(authNestedA, currentTime)
	if !exec.isInAICodeScopeCooldown(authNestedA, currentTime) {
		t.Fatal("authNestedA should be in scope cooldown")
	}
	if exec.isInAICodeScopeCooldown(authNestedB, currentTime) {
		t.Fatal("authNestedB must NOT inherit authNestedA scope cooldown")
	}
	tokBCached, errBCached := exec.ensureAICodeAccessToken(context.Background(), authNestedB)
	if errBCached != nil || tokBCached != "aicode-tok-for-B" {
		t.Fatalf("authNestedB after A cooldown = (%q, %v), want cached (aicode-tok-for-B, nil)", tokBCached, errBCached)
	}

	// 2. Concurrent singleflight calls for A and B must NOT coalesce in aicodeRefreshGroup.
	resetAntigravityAICodeCaches()
	entered := make(chan string, 2)
	release := make(chan struct{})
	antigravityHomeAICodeTokenFetcher = func(_ context.Context, _, _, observedSHA256 string) (string, int, error) {
		entered <- observedSHA256
		<-release
		switch observedSHA256 {
		case digestA:
			return "concurrent-tok-A", 3600, nil
		case digestB:
			return "concurrent-tok-B", 3600, nil
		default:
			return "", 0, home.ErrAuthNotFound
		}
	}

	type callResult struct {
		token string
		err   error
	}
	resA := make(chan callResult, 1)
	resB := make(chan callResult, 1)
	go func() {
		tok, errCall := exec.ensureAICodeAccessToken(context.Background(), authNestedA)
		resA <- callResult{token: tok, err: errCall}
	}()
	go func() {
		tok, errCall := exec.ensureAICodeAccessToken(context.Background(), authNestedB)
		resB <- callResult{token: tok, err: errCall}
	}()

	seenDigests := make(map[string]bool, 2)
	for range 2 {
		select {
		case d := <-entered:
			seenDigests[d] = true
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("authNestedA and authNestedB coalesced in aicodeRefreshGroup instead of running concurrently")
		}
	}
	close(release)
	rA := <-resA
	rB := <-resB
	if !seenDigests[digestA] || !seenDigests[digestB] {
		t.Fatalf("concurrent digests seen = %+v, want both A and B", seenDigests)
	}
	if rA.err != nil || rA.token != "concurrent-tok-A" || rB.err != nil || rB.token != "concurrent-tok-B" {
		t.Fatalf("concurrent results = A:(%q,%v) B:(%q,%v), want isolated tokens", rA.token, rA.err, rB.token, rB.err)
	}

	// 3. An auth with NO binding at all (refresh_token="", grantScope="", access_token="")
	//    must NEVER hit warm cache even if legacy bare keys or empty key are pre-seeded.
	resetAntigravityAICodeCaches()
	authUnbound := &cliproxyauth.Auth{
		ID:                "shared-ag-id",
		Index:             "shared-ag-index",
		Provider:          "antigravity",
		RegistrationEpoch: 5,
		Metadata:          map[string]any{},
	}
	if got := antigravityAICodeCacheKey(authUnbound); got != "" {
		t.Fatalf("unbound auth cache key = %q, want empty", got)
	}
	for _, poisonedKey := range []string{"", "id:shared-ag-id||epoch:5", "index:shared-ag-index||epoch:5"} {
		aicodeAccessTokenCache.Set(poisonedKey, antigravityAICodeTokenEntry{
			accessToken: "poisoned-warm-token",
			expiresAt:   currentTime.Add(time.Hour),
		})
	}
	var unboundHomeCalls atomic.Int32
	antigravityHomeAICodeTokenFetcher = func(_ context.Context, _, _, _ string) (string, int, error) {
		unboundHomeCalls.Add(1)
		return "should-never-be-called", 3600, nil
	}
	tokUnbound, errUnbound := exec.ensureAICodeAccessToken(context.Background(), authUnbound)
	var unboundErr statusErr
	if tokUnbound != "" || !errors.As(errUnbound, &unboundErr) || unboundErr.code != http.StatusUnauthorized || !unboundErr.credentialScoped {
		t.Fatalf("unbound auth ensureAICodeAccessToken = (%q, %v), want credential-scoped 401", tokUnbound, errUnbound)
	}
	if unboundHomeCalls.Load() != 0 {
		t.Fatalf("unbound auth called Home %d time(s), want 0", unboundHomeCalls.Load())
	}

	// 4. Standalone mode without refresh_token must NEVER hit warm cache populated
	//    under the same auth access_sha256 key.
	antigravityHomeAICodeTokenFetcher = nil
	standaloneExec := NewAntigravityExecutor(&config.Config{})
	aicodeAccessTokenCache.Set(antigravityAICodeCacheKey(authNestedA), antigravityAICodeTokenEntry{
		accessToken: "warm-token-must-not-be-reused-standalone",
		expiresAt:   currentTime.Add(time.Hour),
	})
	tokStandalone, errStandalone := standaloneExec.ensureAICodeAccessToken(context.Background(), authNestedA)
	if tokStandalone != "" || !errors.Is(errStandalone, errAICodeScopeMissing) {
		t.Fatalf("standalone without refresh_token = (%q, %v), want (\"\", errAICodeScopeMissing)", tokStandalone, errStandalone)
	}
}

type antigravityEnsureAccessTokenHarness struct {
	*AntigravityExecutor
	mu         sync.Mutex
	gotToken   string
	gotUpdated *cliproxyauth.Auth
	gotErr     error
}

func (h *antigravityEnsureAccessTokenHarness) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, _ *http.Request) (*http.Response, error) {
	token, updated, _, errEnsure := h.AntigravityExecutor.ensureAccessTokenWithOptions(ctx, auth, false)
	h.mu.Lock()
	h.gotToken = token
	h.gotUpdated = updated
	h.gotErr = errEnsure
	h.mu.Unlock()
	if errEnsure != nil {
		return nil, errEnsure
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func TestAntigravityHomeRefreshRejectsConcurrentlyReplacedManagerSnapshot(t *testing.T) {
	resetAntigravityAICodeCaches()
	origNow := antigravityNow
	now := time.Now().UTC()
	antigravityNow = func() time.Time { return now }
	t.Cleanup(func() {
		antigravityNow = origNow
		resetAntigravityAICodeCaches()
	})

	expiredAt := now.Add(-time.Minute).Format(time.RFC3339)
	futureAt := now.Add(time.Hour).Format(time.RFC3339)

	refreshInFlight := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var enteredOnce sync.Once
	var releaseOnce sync.Once
	closeRelease := func() {
		releaseOnce.Do(func() {
			close(releaseRefresh)
		})
	}
	defer closeRelease()

	var refreshCalls atomic.Int32
	makeRefreshEnvelope := func(accessToken, grantScope string) []byte {
		metaDoc := ojson.NewDocString("{}")
		_ = metaDoc.Set("access_token", accessToken)
		_ = metaDoc.Set("project_id", "proj-concurrent-a")
		_ = metaDoc.Set("expires_in", 3600)
		_ = metaDoc.Set("expired", futureAt)
		if grantScope != "" {
			tmp := &cliproxyauth.Auth{Metadata: map[string]any{"access_token": accessToken}}
			_ = metaDoc.Set(antigravitySignatureGrantScopeMetadataKey, grantScope)
			_ = metaDoc.Set(antigravitySignatureGrantBindingMetadataKey, tmp.AntigravitySignatureGrant("").Binding)
		}
		envDoc := ojson.NewDocString("{}")
		_ = envDoc.Set("auth.id", "ag-concurrent-replace-home")
		_ = envDoc.Set("auth.provider", "antigravity")
		_ = envDoc.Set("auth.status", "active")
		_ = envDoc.SetRaw("auth.metadata", metaDoc.String())
		_ = envDoc.Set("auth_index", "home-idx-concurrent-replace")
		return envDoc.Bytes()
	}

	homeCfg := startAntigravityMockHomeRefreshServer(t, func(_, key string) []byte {
		if ojson.Get(key, "type").String() != "refresh" {
			return nil
		}
		refreshCalls.Add(1)
		enteredOnce.Do(func() {
			close(refreshInFlight)
		})
		<-releaseRefresh
		// Home returns a valid rotated Account A token so the callback's own
		// continuity check passes before RefreshExecutionAuth detects baseSuperseded.
		return makeRefreshEnvelope("at-account-a-rotated", "grant-G1")
	})

	cfg := &config.Config{Home: homeCfg}
	harness := &antigravityEnsureAccessTokenHarness{
		AntigravityExecutor: NewAntigravityExecutor(cfg),
	}
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(harness)

	authA := &cliproxyauth.Auth{
		ID:       "ag-concurrent-replace-home",
		Index:    "home-idx-concurrent-replace",
		Provider: "antigravity",
		Status:   cliproxyauth.StatusActive,
		Metadata: map[string]any{
			"access_token": "at-account-a-expired",
			"project_id":   "proj-concurrent-a",
			"expired":      expiredAt,
		},
	}
	authA.Metadata[antigravitySignatureGrantScopeMetadataKey] = "grant-G1"
	authA.Metadata[antigravitySignatureGrantBindingMetadataKey] = authA.AntigravitySignatureGrant("").Binding

	registeredA, errReg := manager.Register(context.Background(), authA)
	if errReg != nil || registeredA == nil {
		t.Fatalf("manager.Register(authA) = (%v, %v), want registered auth", registeredA, errReg)
	}

	req, errReq := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://example.test/antigravity", nil)
	if errReq != nil {
		t.Fatalf("http.NewRequestWithContext() error = %v", errReq)
	}

	type httpCallResult struct {
		resp *http.Response
		err  error
	}
	doneCh := make(chan httpCallResult, 1)
	go func() {
		resp, errHTTP := manager.HttpRequest(context.Background(), registeredA, req)
		doneCh <- httpCallResult{resp: resp, err: errHTTP}
	}()

	select {
	case <-refreshInFlight:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Home refresh to start inside RefreshExecutionAuth")
	}

	// Concurrently replace the registered credential in Manager with Account B
	// (different grant) while RefreshExecutionAuth is in flight.
	authB := registeredA.Clone()
	authB.Metadata = map[string]any{
		"access_token": "at-account-b-fresh",
		"project_id":   "proj-concurrent-b",
		"expired":      futureAt,
	}
	authB.Metadata[antigravitySignatureGrantScopeMetadataKey] = "grant-G2"
	authB.Metadata[antigravitySignatureGrantBindingMetadataKey] = authB.AntigravitySignatureGrant("").Binding

	savedB, errUpdate := manager.Update(context.Background(), authB)
	if errUpdate != nil || savedB == nil {
		t.Fatalf("manager.Update(authB) = (%v, %v), want committed Account B", savedB, errUpdate)
	}
	if savedB.CredentialVersion <= registeredA.CredentialVersion {
		t.Fatalf("Account B CredentialVersion = %d, want > %d", savedB.CredentialVersion, registeredA.CredentialVersion)
	}

	closeRelease()

	var callRes httpCallResult
	select {
	case callRes = <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for manager.HttpRequest to finish")
	}
	if callRes.resp != nil && callRes.resp.Body != nil {
		if errClose := callRes.resp.Body.Close(); errClose != nil {
			t.Errorf("close response body error = %v", errClose)
		}
	}

	if callRes.err == nil || !cliproxyauth.IsRequestStopError(callRes.err) || !strings.Contains(callRes.err.Error(), "Antigravity request cannot be replayed with a different or unverified credential") {
		t.Fatalf("manager.HttpRequest error = %v, want request-stopped credential replay error", callRes.err)
	}

	harness.mu.Lock()
	gotToken := harness.gotToken
	gotUpdated := harness.gotUpdated
	gotErr := harness.gotErr
	harness.mu.Unlock()

	if gotToken != "" || gotUpdated != nil {
		t.Fatalf("ensureAccessTokenWithOptions returned (%q, %v), want empty token and nil auth (must never return Account B token)", gotToken, gotUpdated)
	}
	if gotErr == nil || !cliproxyauth.IsRequestStopError(gotErr) || !strings.Contains(gotErr.Error(), "Antigravity request cannot be replayed with a different or unverified credential") {
		t.Fatalf("ensureAccessTokenWithOptions error = %v, want request-stopped credential replay error", gotErr)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("Home refresh calls = %d, want 1", refreshCalls.Load())
	}
	if registeredA.Metadata["access_token"] != "at-account-a-expired" || antigravityHomeGrantScope(registeredA) != "grant-G1" {
		t.Fatalf("registeredA mutated after rejected snapshot: access_token=%v grant=%q", registeredA.Metadata["access_token"], antigravityHomeGrantScope(registeredA))
	}
	currentInMgr, okCurrent := manager.GetByID("ag-concurrent-replace-home")
	if !okCurrent || currentInMgr == nil || currentInMgr.Metadata["access_token"] != "at-account-b-fresh" || antigravityHomeGrantScope(currentInMgr) != "grant-G2" {
		t.Fatalf("manager current auth = %+v (ok=%v), want Account B preserved in manager", currentInMgr, okCurrent)
	}
}

func TestAntigravityHomeRefreshConsecutiveGrantlessIdentityPreserved(t *testing.T) {
	resetAntigravityAICodeCaches()
	origNow := antigravityNow
	var timeMu sync.Mutex
	currentTime := time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
	antigravityNow = func() time.Time {
		timeMu.Lock()
		defer timeMu.Unlock()
		return currentTime
	}
	setCurrentTime := func(next time.Time) {
		timeMu.Lock()
		currentTime = next
		timeMu.Unlock()
	}
	t.Cleanup(func() {
		antigravityNow = origNow
		resetAntigravityAICodeCaches()
	})

	expiredAt := currentTime.Add(-time.Minute).Format(time.RFC3339)
	future1 := currentTime.Add(time.Hour).Format(time.RFC3339)
	future2 := currentTime.Add(3 * time.Hour).Format(time.RFC3339)

	var replyMu sync.Mutex
	var refreshReply []byte
	var refreshCalls atomic.Int32
	setReply := func(expired string) {
		metaDoc := ojson.NewDocString("{}")
		_ = metaDoc.Set("access_token", "at-grantless-consecutive")
		_ = metaDoc.Set("project_id", "proj-grantless")
		_ = metaDoc.Set("email", "grantless@example.com")
		_ = metaDoc.Set("expires_in", 3600)
		_ = metaDoc.Set("expired", expired)
		envDoc := ojson.NewDocString("{}")
		_ = envDoc.Set("auth.id", "ag-grantless-consecutive")
		_ = envDoc.Set("auth.provider", "antigravity")
		_ = envDoc.Set("auth.status", "active")
		_ = envDoc.SetRaw("auth.metadata", metaDoc.String())
		_ = envDoc.Set("auth_index", "home-idx-grantless-consecutive")
		replyMu.Lock()
		refreshReply = envDoc.Bytes()
		replyMu.Unlock()
	}

	homeCfg := startAntigravityMockHomeRefreshServer(t, func(_, key string) []byte {
		if ojson.Get(key, "type").String() != "refresh" {
			return nil
		}
		refreshCalls.Add(1)
		replyMu.Lock()
		defer replyMu.Unlock()
		return append([]byte(nil), refreshReply...)
	})

	exec := NewAntigravityExecutor(&config.Config{Home: homeCfg})

	makeGrantlessAuth := func() *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:       "ag-grantless-consecutive",
			Index:    "home-idx-grantless-consecutive",
			Provider: "antigravity",
			Status:   cliproxyauth.StatusActive,
			Metadata: map[string]any{
				"access_token": "at-grantless-consecutive",
				"project_id":   "proj-grantless",
				"email":        "grantless@example.com",
				"expired":      expiredAt,
			},
		}
	}

	assertGrantlessUnchanged := func(t *testing.T, label string, auth *cliproxyauth.Auth, wantExpired, wantScope string) {
		t.Helper()
		if auth == nil {
			t.Fatalf("%s returned nil auth", label)
		}
		if gotGrant := antigravityHomeGrantScope(auth); gotGrant != "" {
			t.Fatalf("%s synthesized local grant %q onto grant-less auth", label, gotGrant)
		}
		if _, hasScope := auth.Metadata[antigravitySignatureGrantScopeMetadataKey]; hasScope {
			t.Fatalf("%s unexpectedly wrote %s metadata key", label, antigravitySignatureGrantScopeMetadataKey)
		}
		if _, hasBinding := auth.Metadata[antigravitySignatureGrantBindingMetadataKey]; hasBinding {
			t.Fatalf("%s unexpectedly wrote %s metadata key", label, antigravitySignatureGrantBindingMetadataKey)
		}
		if auth.Metadata["access_token"] != "at-grantless-consecutive" || auth.Metadata["expired"] != wantExpired {
			t.Fatalf("%s metadata = %+v, want access_token=at-grantless-consecutive expired=%q", label, auth.Metadata, wantExpired)
		}
		if gotScope := antigravitySignatureCacheScope(auth); gotScope != wantScope {
			t.Fatalf("%s signature cache scope = %q, want %q", label, gotScope, wantScope)
		}
	}

	t.Run("Refresh succeeds across two consecutive grant-less Home refreshes", func(t *testing.T) {
		initial := makeGrantlessAuth()
		scopeBefore := antigravitySignatureCacheScope(initial)
		refBefore := refreshCalls.Load()

		setReply(future1)
		first, errFirst := exec.Refresh(context.Background(), initial)
		if errFirst != nil {
			t.Fatalf("first Refresh() error = %v", errFirst)
		}
		assertGrantlessUnchanged(t, "first Refresh()", first, future1, scopeBefore)

		setReply(future2)
		second, errSecond := exec.Refresh(context.Background(), first)
		if errSecond != nil {
			t.Fatalf("second Refresh() with first Refresh output error = %v", errSecond)
		}
		assertGrantlessUnchanged(t, "second Refresh()", second, future2, scopeBefore)

		if gotCalls := refreshCalls.Load() - refBefore; gotCalls != 2 {
			t.Fatalf("Refresh() Home refresh calls = %d, want 2", gotCalls)
		}
	})

	t.Run("ensureAccessTokenWithOptions succeeds across two consecutive grant-less Home refreshes", func(t *testing.T) {
		setCurrentTime(time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC))
		initial := makeGrantlessAuth()
		scopeBefore := antigravitySignatureCacheScope(initial)
		refBefore := refreshCalls.Load()

		setReply(future1)
		tok1, upd1, _, errFirst := exec.ensureAccessTokenWithOptions(context.Background(), initial, false)
		if errFirst != nil || tok1 != "at-grantless-consecutive" {
			t.Fatalf("first ensureAccessTokenWithOptions() = (%q, %v, %v), want token and nil error", tok1, upd1, errFirst)
		}
		assertGrantlessUnchanged(t, "first ensureAccessTokenWithOptions()", upd1, future1, scopeBefore)

		// Advance the deterministic clock past future1 so the returned auth
		// naturally requires a second Home refresh without mutating upd1.
		setCurrentTime(time.Date(2026, 6, 5, 14, 0, 0, 0, time.UTC))
		setReply(future2)
		tok2, upd2, _, errSecond := exec.ensureAccessTokenWithOptions(context.Background(), upd1, false)
		if errSecond != nil || tok2 != "at-grantless-consecutive" {
			t.Fatalf("second ensureAccessTokenWithOptions() = (%q, %v, %v), want token and nil error", tok2, upd2, errSecond)
		}
		assertGrantlessUnchanged(t, "second ensureAccessTokenWithOptions()", upd2, future2, scopeBefore)

		if gotCalls := refreshCalls.Load() - refBefore; gotCalls != 2 {
			t.Fatalf("ensureAccessTokenWithOptions() Home refresh calls = %d, want 2", gotCalls)
		}
	})
}

func TestResolveAntigravityAICodeTarget_TrafficMigrationFlag(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{
			AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto,
		},
	}
	// enable-inference-traffic-migration=true routes auto mode to v1alpha even when use-aicode-jetski-endpoint=false.
	sel := cliproxyauth.AntigravityModelSelection{
		AICodeFlagsLoaded:             true,
		AICodeJetskiEnabled:           false,
		AICodeTrafficMigrationEnabled: true,
		AICodeExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:               false,
			cliproxyauth.AntigravityAICodeFlagEnableInferenceTrafficMigration: true,
		},
	}
	mode, useAICode, usePreprod := resolveAntigravityAICodeTarget(cfg, nil, sel)
	if mode != config.AntigravityAICodeEndpointModeAuto || !useAICode || usePreprod {
		t.Fatalf("resolveAntigravityAICodeTarget(trafficMigration=true) = (%q, %v, %v), want (auto, true, false)", mode, useAICode, usePreprod)
	}

	// Cold start (AICodeFlagsLoaded=false) stays on v1internal even if flag map is populated.
	selUnloaded := sel
	selUnloaded.AICodeFlagsLoaded = false
	_, useUnloaded, _ := resolveAntigravityAICodeTarget(cfg, nil, selUnloaded)
	if useUnloaded {
		t.Fatal("resolveAntigravityAICodeTarget(FlagsLoaded=false) = true, want false")
	}
}

func TestUpdateAntigravityCreditsBalanceViaAICode_AuthScopeLocationCacheUpdates(t *testing.T) {
	makeAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok-" + id,
				"refresh_token": "rt-" + id,
				"project_id":    "proj-" + id,
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	const scope403Body = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`
	const location403Body = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Location is not eligible","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","domain":"aicode.googleapis.com","metadata":{"detected_location":"CN"}}]}}`
	const auth401Body = `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"Request had invalid authentication credentials."}}`

	t.Run("auth_error_401_evicts_rejected_aicode_token", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var quotaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-stale-401-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				quotaCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(auth401Body)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
		exec := NewAntigravityExecutor(cfg)
		auth := makeAuth("quota-401-evict")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		done := exec.updateAntigravityCreditsBalanceViaAICode(
			ctx,
			auth,
			cliproxyauth.AntigravityModelSelection{},
			false,
			func() bool { return true },
			func(fn func()) { fn() },
			func(*antigravityCreditsBalance, cliproxyauth.AntigravityCreditsHint) {
				t.Fatal("401 auth error must not publish credits")
			},
		)
		if !done {
			t.Fatal("401 auth error must not fall back to loadCodeAssist")
		}
		if quotaCalls.Load() != 1 {
			t.Fatalf("quotaCalls = %d, want 1", quotaCalls.Load())
		}
		cacheKey := antigravityAICodeCacheKey(auth)
		if cached, ok := getFreshAICodeCachedToken(cacheKey, "", antigravityNow()); ok || cached != "" {
			t.Fatalf("rejected aicode token was not evicted from cache: got=(%q, %v)", cached, ok)
		}
	})

	t.Run("auth_error_401_preserves_newer_cached_token", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
		exec := NewAntigravityExecutor(cfg)
		auth := makeAuth("quota-401-cas")
		cacheKey := antigravityAICodeCacheKey(auth)
		setAICodeCachedToken(cacheKey, "aicode-older-401-tok", antigravityNow().Add(time.Hour))

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				// Simulate a concurrent refresh replacing the cached token while the probe is in flight.
				setAICodeCachedToken(cacheKey, "aicode-newer-tok", antigravityNow().Add(time.Hour))
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(auth401Body)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		done := exec.updateAntigravityCreditsBalanceViaAICode(
			ctx,
			auth,
			cliproxyauth.AntigravityModelSelection{},
			false,
			func() bool { return true },
			func(fn func()) { fn() },
			func(*antigravityCreditsBalance, cliproxyauth.AntigravityCreditsHint) {
				t.Fatal("401 auth error must not publish credits")
			},
		)
		if !done {
			t.Fatal("401 auth error must not fall back to loadCodeAssist")
		}
		if cached, ok := getFreshAICodeCachedToken(cacheKey, "", antigravityNow()); !ok || cached != "aicode-newer-tok" {
			t.Fatalf("newer cached aicode token was clobbered: got=(%q, %v), want (aicode-newer-tok, true)", cached, ok)
		}
	})

	t.Run("scope_insufficient_403_marks_scope_cooldown", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-scope-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(scope403Body)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
		exec := NewAntigravityExecutor(cfg)
		auth := makeAuth("quota-403-scope")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		done := exec.updateAntigravityCreditsBalanceViaAICode(
			ctx,
			auth,
			cliproxyauth.AntigravityModelSelection{},
			false,
			func() bool { return true },
			func(fn func()) { fn() },
			func(*antigravityCreditsBalance, cliproxyauth.AntigravityCreditsHint) {
				t.Fatal("scope refusal must not publish credits")
			},
		)
		if !done {
			t.Fatal("scope refusal must not fall back to loadCodeAssist")
		}
		if !exec.isInAICodeScopeCooldown(auth, antigravityNow()) {
			t.Fatal("expected AICode scope cooldown to be armed after 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT")
		}
	})

	t.Run("location_not_eligible_403_marks_location_blocked", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-loc-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(location403Body)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
		exec := NewAntigravityExecutor(cfg)
		auth := makeAuth("quota-403-loc")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		done := exec.updateAntigravityCreditsBalanceViaAICode(
			ctx,
			auth,
			cliproxyauth.AntigravityModelSelection{},
			false,
			func() bool { return true },
			func(fn func()) { fn() },
			func(*antigravityCreditsBalance, cliproxyauth.AntigravityCreditsHint) {
				t.Fatal("location refusal must not publish credits")
			},
		)
		if !done {
			t.Fatal("location refusal must not fall back to loadCodeAssist")
		}
		if !exec.isAICodeLocationBlocked(auth) {
			t.Fatal("expected AICode location block to be armed after 403 LOCATION_NOT_ELIGIBLE")
		}
		aicodeLocationBlockedMu.Lock()
		entry, ok := aicodeLocationBlockedCache.Get(antigravityAICodeCacheKey(auth))
		aicodeLocationBlockedMu.Unlock()
		if !ok || entry.detectedLocation != "CN" {
			t.Fatalf("location block entry = (%+v, %v), want detectedLocation=CN", entry, ok)
		}
	})

	t.Run("stale_task_fence_blocks_cache_mutations", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			statusCode int
			body       string
		}{
			{name: "auth_401", statusCode: http.StatusUnauthorized, body: auth401Body},
			{name: "scope_403", statusCode: http.StatusForbidden, body: scope403Body},
			{name: "location_403", statusCode: http.StatusForbidden, body: location403Body},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
				exec := NewAntigravityExecutor(cfg)
				auth := makeAuth("quota-stale-" + tc.name)
				cacheKey := antigravityAICodeCacheKey(auth)
				setAICodeCachedToken(cacheKey, "aicode-fenced-tok", antigravityNow().Add(time.Hour))

				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() != "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus" {
						t.Fatalf("unexpected URL: %s", req.URL.String())
					}
					return &http.Response{
						StatusCode: tc.statusCode,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				done := exec.updateAntigravityCreditsBalanceViaAICode(
					ctx,
					auth,
					cliproxyauth.AntigravityModelSelection{},
					false,
					func() bool { return false },
					func(func()) { /* superseded task fence drops mutations */ },
					func(*antigravityCreditsBalance, cliproxyauth.AntigravityCreditsHint) {
						t.Fatal("superseded task must not publish credits")
					},
				)
				if !done {
					t.Fatal("refusal must still stop without falling back to loadCodeAssist")
				}
				if cached, ok := getFreshAICodeCachedToken(cacheKey, "", antigravityNow()); !ok || cached != "aicode-fenced-tok" {
					t.Fatalf("superseded task mutated cached aicode token: got=(%q, %v)", cached, ok)
				}
				if exec.isInAICodeScopeCooldown(auth, antigravityNow()) {
					t.Fatal("superseded task must not arm scope cooldown")
				}
				if exec.isAICodeLocationBlocked(auth) {
					t.Fatal("superseded task must not arm location block")
				}
			})
		}
	})

	t.Run("pre_existing_scope_and_location_blocks_do_not_refresh_cache_entries", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
		exec := NewAntigravityExecutor(cfg)

		// Pre-armed location block must short-circuit without hitting network or advancing block generation.
		authLoc := makeAuth("quota-pre-loc")
		exec.markAICodeLocationBlocked(authLoc, "CN")
		genBefore := exec.aicodeLocationBlockedGeneration(authLoc)

		var runCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			t.Fatalf("unexpected network call when cache is already armed: %s", req.URL.String())
			return nil, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		doneLoc := exec.updateAntigravityCreditsBalanceViaAICode(
			ctx,
			authLoc,
			cliproxyauth.AntigravityModelSelection{},
			false,
			func() bool { return true },
			func(fn func()) {
				runCalls.Add(1)
				fn()
			},
			func(*antigravityCreditsBalance, cliproxyauth.AntigravityCreditsHint) {
				t.Fatal("pre-blocked location must not publish credits")
			},
		)
		if !doneLoc {
			t.Fatal("pre-blocked location must not fall back to loadCodeAssist")
		}
		if genAfter := exec.aicodeLocationBlockedGeneration(authLoc); genAfter != genBefore {
			t.Fatalf("location block generation advanced from %d to %d on short-circuit", genBefore, genAfter)
		}
		if runCalls.Load() != 0 {
			t.Fatalf("runIfCurrentTask called %d times on pre-blocked location, want 0", runCalls.Load())
		}

		// Pre-armed scope cooldown must short-circuit without hitting network or re-marking scope missing.
		authScope := makeAuth("quota-pre-scope")
		exec.markAICodeScopeMissing(authScope, antigravityNow())
		doneScope := exec.updateAntigravityCreditsBalanceViaAICode(
			ctx,
			authScope,
			cliproxyauth.AntigravityModelSelection{},
			false,
			func() bool { return true },
			func(fn func()) {
				runCalls.Add(1)
				fn()
			},
			func(*antigravityCreditsBalance, cliproxyauth.AntigravityCreditsHint) {
				t.Fatal("pre-cooled scope must not publish credits")
			},
		)
		if !doneScope {
			t.Fatal("pre-cooled scope must not fall back to loadCodeAssist")
		}
		if runCalls.Load() != 0 {
			t.Fatalf("runIfCurrentTask called %d times on pre-cooled scope, want 0", runCalls.Load())
		}
	})
}
