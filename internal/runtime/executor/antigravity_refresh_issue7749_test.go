package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
)

type issue7749ContextKey struct{}

type issue7749MemoryStore struct {
	mu    sync.Mutex
	auths map[string]*cliproxyauth.Auth
	saves int
}

func newIssue7749MemoryStore() *issue7749MemoryStore {
	return &issue7749MemoryStore{auths: make(map[string]*cliproxyauth.Auth)}
}

func (s *issue7749MemoryStore) List(context.Context) ([]*cliproxyauth.Auth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*cliproxyauth.Auth, 0, len(s.auths))
	for _, a := range s.auths {
		out = append(out, a.Clone())
	}
	return out, nil
}

func (s *issue7749MemoryStore) Save(_ context.Context, auth *cliproxyauth.Auth) (string, error) {
	if auth == nil {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.auths[auth.ID] = auth.Clone()
	s.saves++
	return auth.ID, nil
}

func (s *issue7749MemoryStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.auths, id)
	return nil
}

func (s *issue7749MemoryStore) get(id string) *cliproxyauth.Auth {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.auths[id]; a != nil {
		return a.Clone()
	}
	return nil
}

type issue7749ResultHook struct {
	cliproxyauth.NoopHook
	mu      sync.Mutex
	results []cliproxyauth.Result
}

func (h *issue7749ResultHook) OnResult(_ context.Context, result cliproxyauth.Result) {
	h.mu.Lock()
	h.results = append(h.results, result)
	h.mu.Unlock()
}

func (h *issue7749ResultHook) snapshot() []cliproxyauth.Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]cliproxyauth.Result, len(h.results))
	copy(out, h.results)
	return out
}

type issue7749StaticRTProvider struct {
	rt http.RoundTripper
}

func (p issue7749StaticRTProvider) RoundTripperFor(*cliproxyauth.Auth) http.RoundTripper {
	return p.rt
}

func TestIssue7749EnsureAccessTokenPreservesContextValuesAndExcludesRequestProxy(t *testing.T) {
	resetAntigravityRefreshGroupForTest()
	t.Cleanup(resetAntigravityRefreshGroupForTest)
	resetAntigravityCreditsRetryState()
	t.Cleanup(resetAntigravityCreditsRetryState)

	t.Run("preserves decorator and context values while clearing RequestProxyURL", func(t *testing.T) {
		var (
			decoratorCalled atomic.Bool
			seenCustomVal   atomic.Value
			seenReqProxy    atomic.Value
		)
		baseRT := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.URL.String() == "https://oauth2.googleapis.com/token":
				seenCustomVal.Store(fmt.Sprint(req.Context().Value(issue7749ContextKey{})))
				seenReqProxy.Store(cliproxyexecutor.RequestProxyURL(req.Context()))
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"tok-ctx-7749","expires_in":3600}`)),
				}, nil
			case strings.HasSuffix(req.URL.Path, ":loadCodeAssist"):
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"tier","availableCredits":[]}}`)),
				}, nil
			default:
				return nil, fmt.Errorf("unexpected request: %s", req.URL)
			}
		})

		ctx := context.Background()
		ctx = context.WithValue(ctx, issue7749ContextKey{}, "marker-7749")
		ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(baseRT))
		ctx = cliproxyexecutor.WithRequestProxyURL(ctx, "http://request-proxy.example:8081")
		ctx = httptransport.WithDecorator(ctx, func(next http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == "https://oauth2.googleapis.com/token" {
					decoratorCalled.Store(true)
				}
				return next.RoundTrip(req)
			})
		})

		authID := "ag-ctx-7749-" + uuid.NewString()
		auth := &cliproxyauth.Auth{
			ID:       authID,
			Provider: "antigravity",
			Metadata: map[string]any{
				"project_id":    "proj-ctx-7749",
				"access_token":  "expiring",
				"refresh_token": "refresh-ctx-7749-" + uuid.NewString(),
				"expired":       time.Now().UTC().Add(-time.Minute).Format(time.RFC3339),
			},
		}
		t.Cleanup(func() {
			if value, ok := antigravityCreditsHintRefreshByID.Load(authID); ok {
				if state, okState := value.(*antigravityCreditsHintRefreshState); okState && state != nil {
					waitForAntigravityCreditsRefresh(t, state)
				}
			}
		})

		exec := NewAntigravityExecutor(&config.Config{})
		token, updated, errToken := exec.ensureAccessToken(ctx, auth)
		if errToken != nil || token != "tok-ctx-7749" || updated == nil {
			t.Fatalf("ensureAccessToken() = (%q, %v, %v), want refreshed token", token, updated, errToken)
		}
		if !decoratorCalled.Load() {
			t.Fatal("ensureAccessToken dropped httptransport.Decorator from refresh context")
		}
		if got, _ := seenCustomVal.Load().(string); got != "marker-7749" {
			t.Fatalf("refresh context custom value = %q, want marker-7749", got)
		}
		if got, _ := seenReqProxy.Load().(string); got != "" {
			t.Fatalf("refresh context RequestProxyURL = %q, want empty (credential/global proxy only)", got)
		}
	})

	t.Run("routes OAuth refresh through credential proxy rather than RequestProxyURL", func(t *testing.T) {
		var requestProxyHits atomic.Int32
		var authProxyHits atomic.Int32
		var globalProxyHits atomic.Int32
		requestProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requestProxyHits.Add(1)
			http.Error(w, "request proxy should not be used for OAuth refresh", http.StatusBadGateway)
		}))
		defer requestProxy.Close()
		authProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			authProxyHits.Add(1)
			http.Error(w, "auth proxy reached", http.StatusBadGateway)
		}))
		defer authProxy.Close()
		globalProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			globalProxyHits.Add(1)
			http.Error(w, "global proxy should not override auth proxy", http.StatusBadGateway)
		}))
		defer globalProxy.Close()

		ctx := cliproxyexecutor.WithRequestProxyURL(context.Background(), requestProxy.URL)
		exec := NewAntigravityExecutor(&config.Config{
			SDKConfig: sdkconfig.SDKConfig{ProxyURL: globalProxy.URL},
		})
		auth := &cliproxyauth.Auth{
			ID:       "ag-proxy-iso-7749-" + uuid.NewString(),
			Provider: "antigravity",
			ProxyURL: authProxy.URL,
			Metadata: map[string]any{
				"project_id":    "proj-proxy-iso-7749",
				"access_token":  "expiring",
				"refresh_token": "refresh-proxy-iso-7749-" + uuid.NewString(),
				"expired":       time.Now().UTC().Add(-time.Minute).Format(time.RFC3339),
			},
		}

		_, _, _ = exec.ensureAccessToken(ctx, auth)
		if requestProxyHits.Load() != 0 {
			t.Fatalf("OAuth refresh used RequestProxyURL %d times, want 0", requestProxyHits.Load())
		}
		if globalProxyHits.Load() != 0 {
			t.Fatalf("OAuth refresh used global proxy %d times, want 0", globalProxyHits.Load())
		}
		if authProxyHits.Load() == 0 {
			t.Fatal("OAuth refresh did not use auth.ProxyURL")
		}
	})
}

func TestIssue7749CreditsRefreshPreservesContextValuesAndExcludesRequestProxy(t *testing.T) {
	resetAntigravityCreditsRetryState()
	t.Cleanup(resetAntigravityCreditsRetryState)

	newAuth := func(prefix string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:       prefix + "-" + uuid.NewString(),
			Provider: "antigravity",
			Metadata: map[string]any{
				"project_id":   "proj-credits-7749",
				"access_token": "warm-token-7749",
				"expired":      time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	t.Run("local queue timeout>0", func(t *testing.T) {
		var (
			decoratorCalled atomic.Bool
			seenCustomVal   atomic.Value
			seenReqProxy    atomic.Value
		)
		baseRT := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenCustomVal.Store(fmt.Sprint(req.Context().Value(issue7749ContextKey{})))
			seenReqProxy.Store(cliproxyexecutor.RequestProxyURL(req.Context()))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"tier","availableCredits":[]}}`)),
			}, nil
		})
		ctx := context.WithValue(context.Background(), issue7749ContextKey{}, "credits-local-7749")
		ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(baseRT))
		ctx = cliproxyexecutor.WithRequestProxyURL(ctx, "http://request-proxy.example:8081")
		ctx = httptransport.WithDecorator(ctx, func(next http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				decoratorCalled.Store(true)
				return next.RoundTrip(req)
			})
		})

		auth := newAuth("ag-credits-local-7749")
		exec := NewAntigravityExecutor(&config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		})
		exec.maybeRefreshAntigravityCreditsHint(ctx, auth, "warm-token-7749")

		value, ok := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(auth))
		if !ok {
			t.Fatal("expected credits refresh task state")
		}
		waitForAntigravityCreditsRefresh(t, value.(*antigravityCreditsHintRefreshState))

		if !decoratorCalled.Load() {
			t.Fatal("queueAntigravityCreditsRefresh(timeout>0) dropped httptransport.Decorator")
		}
		if got, _ := seenCustomVal.Load().(string); got != "credits-local-7749" {
			t.Fatalf("credits context custom value = %q, want credits-local-7749", got)
		}
		if got, _ := seenReqProxy.Load().(string); got != "" {
			t.Fatalf("credits context RequestProxyURL = %q, want empty", got)
		}
	})

	t.Run("home kv branch", func(t *testing.T) {
		kv := newFakeAntigravityKVClient()
		useFakeAntigravityKVClient(t, kv, true, nil)

		done := make(chan struct{})
		var (
			decoratorCalled atomic.Bool
			seenCustomVal   atomic.Value
			seenReqProxy    atomic.Value
		)
		baseRT := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenCustomVal.Store(fmt.Sprint(req.Context().Value(issue7749ContextKey{})))
			seenReqProxy.Store(cliproxyexecutor.RequestProxyURL(req.Context()))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body: &closeSignalReadCloser{
					ReadCloser: io.NopCloser(strings.NewReader(`{"paidTier":{"id":"tier","availableCredits":[]}}`)),
					closed:     done,
				},
			}, nil
		})
		ctx := context.WithValue(context.Background(), issue7749ContextKey{}, "credits-home-7749")
		ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(baseRT))
		ctx = cliproxyexecutor.WithRequestProxyURL(ctx, "http://request-proxy.example:8081")
		ctx = httptransport.WithDecorator(ctx, func(next http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				decoratorCalled.Store(true)
				return next.RoundTrip(req)
			})
		})

		auth := newAuth("ag-credits-home-7749")
		exec := NewAntigravityExecutor(&config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		})
		exec.maybeRefreshAntigravityCreditsHint(ctx, auth, "warm-token-7749")

		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for home kv background credits refresh")
		}

		if !decoratorCalled.Load() {
			t.Fatal("maybeRefreshAntigravityCreditsHint(home kv) dropped httptransport.Decorator")
		}
		if got, _ := seenCustomVal.Load().(string); got != "credits-home-7749" {
			t.Fatalf("home kv credits context custom value = %q, want credits-home-7749", got)
		}
		if got, _ := seenReqProxy.Load().(string); got != "" {
			t.Fatalf("home kv credits context RequestProxyURL = %q, want empty", got)
		}
	})

	t.Run("post-refresh queue timeout==0 excludes RequestProxyURL", func(t *testing.T) {
		var (
			decoratorCalled atomic.Bool
			seenCustomVal   atomic.Value
			seenReqProxy    atomic.Value
		)
		baseRT := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenCustomVal.Store(fmt.Sprint(req.Context().Value(issue7749ContextKey{})))
			seenReqProxy.Store(cliproxyexecutor.RequestProxyURL(req.Context()))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"tier","availableCredits":[]}}`)),
			}, nil
		})
		ctx := context.WithValue(context.Background(), issue7749ContextKey{}, "credits-postrefresh-7749")
		ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(baseRT))
		ctx = cliproxyexecutor.WithRequestProxyURL(ctx, "http://request-proxy.example:8081")
		ctx = httptransport.WithDecorator(ctx, func(next http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				decoratorCalled.Store(true)
				return next.RoundTrip(req)
			})
		})

		auth := newAuth("ag-credits-postrefresh-7749")
		exec := NewAntigravityExecutor(&config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		})
		exec.queueAntigravityCreditsRefresh(ctx, auth, "warm-token-7749", 0)

		value, ok := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(auth))
		if !ok {
			t.Fatal("expected post-refresh credits task state")
		}
		waitForAntigravityCreditsRefresh(t, value.(*antigravityCreditsHintRefreshState))

		if !decoratorCalled.Load() {
			t.Fatal("queueAntigravityCreditsRefresh(timeout==0) did not invoke httptransport.Decorator")
		}
		if got, _ := seenCustomVal.Load().(string); got != "credits-postrefresh-7749" {
			t.Fatalf("post-refresh credits context custom value = %q, want credits-postrefresh-7749", got)
		}
		if got, _ := seenReqProxy.Load().(string); got != "" {
			t.Fatalf("post-refresh credits context RequestProxyURL = %q, want empty", got)
		}
	})
}

func clearIssue7749Cooldown(t *testing.T, manager *cliproxyauth.Manager, auth *cliproxyauth.Auth, modelID string) {
	t.Helper()
	manager.MarkResult(context.Background(), cliproxyauth.Result{
		AuthID:            auth.ID,
		Provider:          auth.Provider,
		Model:             modelID,
		RouteModel:        modelID,
		Success:           true,
		CompletedResponse: true,
		CredentialVersion: auth.CredentialVersion,
		RegistrationEpoch: auth.RegistrationEpoch,
	})
}

func TestIssue7749PrepareHttpRequestPersistsRefreshedToken(t *testing.T) {
	const (
		rotatedAccess  = "access-prep-http-7749"
		rotatedRefresh = "refresh-prep-http-7749"
	)
	authID := "ag-prep-http-7749-" + uuid.NewString()
	initialRefresh := "refresh-prep-http-init-7749-" + uuid.NewString()

	var oauthCalls atomic.Int32
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.String() == "https://oauth2.googleapis.com/token":
			oauthCalls.Add(1)
			body := fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"expires_in":3600}`, rotatedAccess, rotatedRefresh)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		case strings.Contains(req.URL.Path, "loadCodeAssist"):
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"tier","availableCredits":[]}}`)),
				Request:    req,
			}, nil
		default:
			return nil, fmt.Errorf("unexpected request: %s", req.URL.String())
		}
	})

	store := newIssue7749MemoryStore()
	manager := cliproxyauth.NewManager(store, nil, nil)
	exec := NewAntigravityExecutor(&config.Config{})
	manager.RegisterExecutor(exec)

	auth := &cliproxyauth.Auth{
		ID:       authID,
		FileName: authID + ".json",
		Provider: "antigravity",
		Status:   cliproxyauth.StatusActive,
		Metadata: map[string]any{
			"type":          "antigravity",
			"email":         "ag-prep-http-7749@example.com",
			"project_id":    "proj-prep-http-7749",
			"access_token":  "expiring-prep-http-7749",
			"refresh_token": initialRefresh,
			"expired":       time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339),
		},
	}
	registered, errReg := manager.Register(context.Background(), auth)
	if errReg != nil {
		t.Fatalf("Register auth: %v", errReg)
	}
	t.Cleanup(func() {
		if value, ok := antigravityCreditsHintRefreshByID.Load(authID); ok {
			if state, okState := value.(*antigravityCreditsHintRefreshState); okState && state != nil {
				waitForAntigravityCreditsRefresh(t, state)
			}
		}
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	req1, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/one", nil)
	if errPrep := manager.PrepareHttpRequest(ctx, registered.Clone(), req1); errPrep != nil {
		t.Fatalf("PrepareHttpRequest #1 error = %v", errPrep)
	}
	if got := req1.Header.Get("Authorization"); got != "Bearer "+rotatedAccess {
		t.Fatalf("req1 Authorization = %q, want Bearer %s", got, rotatedAccess)
	}

	latest, _ := manager.GetByID(authID)
	req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/two", nil)
	if errPrep := manager.PrepareHttpRequest(ctx, latest, req2); errPrep != nil {
		t.Fatalf("PrepareHttpRequest #2 error = %v", errPrep)
	}
	if got := req2.Header.Get("Authorization"); got != "Bearer "+rotatedAccess {
		t.Fatalf("req2 Authorization = %q, want Bearer %s", got, rotatedAccess)
	}
	if got := oauthCalls.Load(); got != 1 {
		t.Fatalf("PrepareHttpRequest OAuth calls = %d, want 1", got)
	}
	savedAuth := store.get(authID)
	if savedAuth == nil || metaStringValue(savedAuth.Metadata, "refresh_token") != rotatedRefresh {
		t.Fatalf("store did not persist rotated refresh_token %q from PrepareHttpRequest", rotatedRefresh)
	}
}

func TestIssue7749PrepareRequestAuthProjectDiscoveryExcludesRequestProxy(t *testing.T) {
	resetAntigravityCreditsRetryState()
	t.Cleanup(resetAntigravityCreditsRetryState)

	t.Run("strips RequestProxyURL on both OAuth refresh and project discovery while preserving decorator", func(t *testing.T) {
		var (
			oauthReqProxy      atomic.Value
			discoveryReqProxy  atomic.Value
			decoratorCallCount atomic.Int32
		)
		baseRT := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(req.URL.String(), "oauth2.googleapis.com/token"):
				oauthReqProxy.Store(cliproxyexecutor.RequestProxyURL(req.Context()))
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-disc-access","refresh_token":"rotated-disc-refresh","expires_in":3600,"token_type":"Bearer"}`)),
				}, nil
			case strings.Contains(req.URL.String(), "loadCodeAssist"):
				discoveryReqProxy.Store(cliproxyexecutor.RequestProxyURL(req.Context()))
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"discovered-proj-ctx-7749","paidTier":{"id":"tier","availableCredits":[]}}`)),
				}, nil
			default:
				return nil, fmt.Errorf("unexpected url: %s", req.URL.String())
			}
		})

		ctx := cliproxyexecutor.WithRequestProxyURL(context.Background(), "http://127.0.0.1:19999")
		ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(baseRT))
		ctx = httptransport.WithDecorator(ctx, func(base http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				decoratorCallCount.Add(1)
				return base.RoundTrip(req)
			})
		})

		authID := "ag-proj-ctx-7749-" + uuid.NewString()
		auth := &cliproxyauth.Auth{
			ID:       authID,
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token":  "stale-disc-access",
				"refresh_token": "old-disc-refresh-" + uuid.NewString(),
				"expired":       time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339),
			},
		}
		t.Cleanup(func() {
			if value, ok := antigravityCreditsHintRefreshByID.Load(authID); ok {
				if state, okState := value.(*antigravityCreditsHintRefreshState); okState && state != nil {
					waitForAntigravityCreditsRefresh(t, state)
				}
			}
		})

		exec := NewAntigravityExecutor(&config.Config{})
		prepared, errPrep := exec.PrepareRequestAuth(ctx, auth)
		if errPrep != nil {
			t.Fatalf("PrepareRequestAuth() error = %v", errPrep)
		}
		if got := antigravityProjectIDFromAuth(prepared); got != "discovered-proj-ctx-7749" {
			t.Fatalf("project_id = %q, want discovered-proj-ctx-7749", got)
		}
		if got, _ := oauthReqProxy.Load().(string); got != "" {
			t.Fatalf("OAuth refresh RequestProxyURL = %q, want empty", got)
		}
		if got, _ := discoveryReqProxy.Load().(string); got != "" {
			t.Fatalf("project discovery RequestProxyURL = %q, want empty", got)
		}
		if decoratorCallCount.Load() < 2 {
			t.Fatalf("decorator called %d times, want >= 2 (OAuth + project discovery)", decoratorCallCount.Load())
		}
	})

	t.Run("routes project discovery through credential proxy rather than RequestProxyURL and honors caller cancel", func(t *testing.T) {
		var (
			requestProxyHits atomic.Int32
			authProxyHits    atomic.Int32
			globalProxyHits  atomic.Int32
		)
		requestProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requestProxyHits.Add(1)
			http.Error(w, "request proxy must not be used for project discovery", http.StatusBadGateway)
		}))
		defer requestProxy.Close()

		authProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			authProxyHits.Add(1)
			http.Error(w, "auth proxy reached", http.StatusBadGateway)
		}))
		defer authProxy.Close()

		globalProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			globalProxyHits.Add(1)
			http.Error(w, "global proxy should not override auth proxy", http.StatusBadGateway)
		}))
		defer globalProxy.Close()

		exec := NewAntigravityExecutor(&config.Config{
			SDKConfig: sdkconfig.SDKConfig{ProxyURL: globalProxy.URL},
		})
		authID := "ag-proj-proxy-7749-" + uuid.NewString()
		auth := &cliproxyauth.Auth{
			ID:       authID,
			Provider: "antigravity",
			ProxyURL: authProxy.URL,
			Metadata: map[string]any{
				"access_token": "valid-proj-proxy-access",
				"expired":      time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			},
		}
		t.Cleanup(func() {
			if value, ok := antigravityCreditsHintRefreshByID.Load(authID); ok {
				if state, okState := value.(*antigravityCreditsHintRefreshState); okState && state != nil {
					waitForAntigravityCreditsRefresh(t, state)
				}
			}
		})

		ctx := cliproxyexecutor.WithRequestProxyURL(context.Background(), requestProxy.URL)
		_, _ = exec.PrepareRequestAuth(ctx, auth)
		if requestProxyHits.Load() != 0 {
			t.Fatalf("project discovery used RequestProxyURL %d times, want 0", requestProxyHits.Load())
		}
		if globalProxyHits.Load() != 0 {
			t.Fatalf("project discovery used global proxy %d times, want 0", globalProxyHits.Load())
		}
		if authProxyHits.Load() == 0 {
			t.Fatal("project discovery did not use auth.ProxyURL")
		}

		// Caller cancellation must still abort project discovery.
		canceledCtx, cancel := context.WithCancel(cliproxyexecutor.WithRequestProxyURL(context.Background(), requestProxy.URL))
		cancel()
		if _, errCancel := exec.PrepareRequestAuth(canceledCtx, auth.Clone()); !errors.Is(errCancel, context.Canceled) {
			t.Fatalf("PrepareRequestAuth(canceledCtx) error = %v, want context.Canceled", errCancel)
		}
	})
}
