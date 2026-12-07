package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func newAntigravity401TestAuth(id, baseURL, accessToken, refreshToken string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:         id,
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": baseURL},
		Metadata: map[string]any{
			"project_id":    "proj-401-test",
			"paid_tier":     "g1-pro-tier",
			"access_token":  accessToken,
			"refresh_token": refreshToken,
			"expires_in":    int64(3600),
			"timestamp":     time.Now().UnixMilli(),
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			"type":          antigravityAuthType,
		},
	}
}

type trackingReadCloser struct {
	remaining int
	readBytes int
	closed    atomic.Bool
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > r.remaining {
		n = r.remaining
	}
	for i := 0; i < n; i++ {
		p[i] = 'x'
	}
	r.remaining -= n
	r.readBytes += n
	return n, nil
}

func (r *trackingReadCloser) Close() error {
	r.closed.Store(true)
	return nil
}

func TestAntigravityRefresh408And429PreserveTransientStatusCodes(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"transient_error","error_description":"retry later"}`)),
				}, nil
			})
			exec := NewAntigravityExecutor(&config.Config{})
			auth := newAntigravity401TestAuth("auth-refresh-transient", "https://ag.test", "tok", "rt-transient-"+http.StatusText(status))
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			_, errRefresh := exec.Refresh(ctx, auth)
			if errRefresh == nil {
				t.Fatalf("Refresh() error = nil, want status %d", status)
			}
			if got := antigravityStatusCodeFromError(errRefresh); got != status {
				t.Fatalf("Refresh() status = %d, want %d (err=%v)", got, status, errRefresh)
			}
		})
	}
}

type antigravityCloseInspectReadCloser struct {
	io.Reader
	onClose func()
}

func (c *antigravityCloseInspectReadCloser) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return nil
}

type partialErrReadCloser struct {
	data []byte
	off  int
	err  error
}

func (r *partialErrReadCloser) Read(p []byte) (int, error) {
	if r.off < len(r.data) {
		n := copy(p, r.data[r.off:])
		r.off += n
		return n, nil
	}
	return 0, r.err
}

func (r *partialErrReadCloser) Close() error { return nil }
