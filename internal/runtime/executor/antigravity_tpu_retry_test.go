package executor

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type failingBodyReadCloser struct {
	prefix []byte
	read   bool
	err    error
}

func (f *failingBodyReadCloser) Read(p []byte) (int, error) {
	if !f.read && len(f.prefix) > 0 {
		f.read = true
		n := copy(p, f.prefix)
		f.prefix = f.prefix[n:]
		if len(f.prefix) > 0 {
			f.read = false
		}
		return n, nil
	}
	return 0, f.err
}

func (f *failingBodyReadCloser) Close() error { return nil }

func installFakeTPUSleeper(t *testing.T, fn func(ctx context.Context, d time.Duration) error) *[]time.Duration {
	t.Helper()
	var mu sync.Mutex
	var sleeps []time.Duration
	prev := antigravityTPURetrySleep
	antigravityTPURetrySleep = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		sleeps = append(sleeps, d)
		mu.Unlock()
		if fn != nil {
			return fn(ctx, d)
		}
		if ctx != nil {
			return ctx.Err()
		}
		return nil
	}
	t.Cleanup(func() {
		antigravityTPURetrySleep = prev
	})
	return &sleeps
}

type countingRefreshAntigravityExecutor struct {
	*AntigravityExecutor
	refreshCalls atomic.Int32
	refreshFn    func(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error)
}

func (e *countingRefreshAntigravityExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	e.refreshCalls.Add(1)
	if e.refreshFn != nil {
		return e.refreshFn(ctx, auth)
	}
	return e.AntigravityExecutor.Refresh(ctx, auth)
}
