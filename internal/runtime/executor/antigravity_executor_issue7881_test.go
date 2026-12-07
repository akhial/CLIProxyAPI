package executor

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func enableIssue7881LocalKV(t *testing.T) {
	t.Helper()
	homekv.ClearCurrent()
	internalcache.ClearAntigravityReasoningReplayCache()
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatalf("kvstore.ShutdownLocal() setup error = %v", errShutdown)
	}
	dbPath := filepath.Join(t.TempDir(), "issue7881-kv.db")
	if errCfg := kvstore.ConfigureLocal(true, dbPath); errCfg != nil {
		t.Fatalf("kvstore.ConfigureLocal(true, %q) error = %v", dbPath, errCfg)
	}
	t.Cleanup(func() {
		internalcache.ClearAntigravityReasoningReplayCache()
		homekv.ClearCurrent()
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Errorf("kvstore.ShutdownLocal() cleanup error = %v", errShutdown)
		}
	})
}

func newIssue7881TestAuth(id string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       id,
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token":  "token-" + id,
			"refresh_token": "refresh-" + id,
			"project_id":    "project-1",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
}

type issue7881StepStreamBody struct {
	chunk      []byte
	sent       bool
	onSecondRd func() error
	closeOnce  sync.Once
}

func (b *issue7881StepStreamBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		n := copy(p, b.chunk)
		return n, nil
	}
	if b.onSecondRd != nil {
		return 0, b.onSecondRd()
	}
	return 0, io.EOF
}

func (b *issue7881StepStreamBody) Close() error {
	b.closeOnce.Do(func() {})
	return nil
}

func TestAntigravityIssue7881_CommitPersistsWithCanceledContextInKVMode(t *testing.T) {
	enableIssue7881LocalKV(t)

	const (
		model      = "gemini-3.8-flash-high"
		sessionKey = "responses:issue7881-direct-commit"
	)
	signature := strings.Repeat("a", 128)

	_, snapshot, found, errGet := internalcache.GetAntigravityReasoningReplayItemsWithSnapshotRequired(context.Background(), model, sessionKey)
	if errGet != nil || found {
		t.Fatalf("initial KV read = found %v err %v, want miss without error", found, errGet)
	}

	scope := antigravityReasoningReplayScope{
		modelName:     model,
		sessionKey:    sessionKey,
		cacheSnapshot: snapshot,
	}
	reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
	acc := newAntigravityReasoningReplayAccumulator(scope, reqPayload)
	acc.ObserveSSELine([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_direct","name":"lookup","args":{"k":"v"}},"thoughtSignature":"` + signature + `"}]},"finishReason":"STOP"}]}}`))

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	acc.Commit(canceledCtx)

	items, persisted, errAfter := internalcache.GetAntigravityReasoningReplayItemsRequired(context.Background(), model, sessionKey)
	if errAfter != nil {
		t.Fatalf("post-commit KV read error = %v", errAfter)
	}
	if !persisted || len(items) == 0 {
		t.Fatalf("Commit(canceledCtx) dropped terminal replay state in KV mode: persisted=%v items=%d", persisted, len(items))
	}
	var hasSig bool
	for _, item := range items {
		if strings.Contains(string(item), signature) {
			hasSig = true
			break
		}
	}
	if !hasSig {
		t.Fatalf("persisted items did not contain expected thoughtSignature: %q", items)
	}
}
