package executor

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func enableIssue7888LocalKV(t *testing.T) {
	t.Helper()
	homekv.ClearCurrent()
	internalcache.ClearAntigravityReasoningReplayCache()
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatalf("kvstore.ShutdownLocal() setup error = %v", errShutdown)
	}
	dbPath := filepath.Join(t.TempDir(), "issue7888-kv.db")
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

func newIssue7888TestAuth(id string) *cliproxyauth.Auth {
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

func issue7888ReplayItems(t *testing.T, auth *cliproxyauth.Auth, model string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) ([][]byte, bool) {
	t.Helper()
	ctx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
	scope := antigravityReasoningReplayScopeFromRequestDoc(ctx, model, req, opts, ojson.NewDocString("{}"))
	if !scope.valid() {
		t.Fatalf("expected valid replay scope for model=%q format=%s", model, opts.SourceFormat)
	}
	items, found, errGet := internalcache.GetAntigravityReasoningReplayItemsRequired(context.Background(), scope.modelName, scope.sessionKey)
	if errGet != nil {
		t.Fatalf("GetAntigravityReasoningReplayItemsRequired(%q, %q) error = %v", scope.modelName, scope.sessionKey, errGet)
	}
	return items, found
}

func issue7888ItemsContain(items [][]byte, needle string) bool {
	for _, item := range items {
		if strings.Contains(string(item), needle) {
			return true
		}
	}
	return false
}
