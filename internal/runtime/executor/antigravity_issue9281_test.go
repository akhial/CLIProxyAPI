package executor

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func installIssue9281DebugHook(t *testing.T) *logtest.Hook {
	t.Helper()
	logger := log.StandardLogger()
	oldLevel := logger.GetLevel()
	oldHooks := logger.ReplaceHooks(make(log.LevelHooks))
	oldOutput := logger.Out
	logger.SetLevel(log.DebugLevel)
	logger.SetOutput(io.Discard)
	hook := logtest.NewLocal(logger)
	t.Cleanup(func() {
		logger.SetLevel(oldLevel)
		logger.ReplaceHooks(oldHooks)
		logger.SetOutput(oldOutput)
	})
	return hook
}

func newIssue9281TestAuth(id string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       id,
		Index:    "idx-" + id,
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "token-9281",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-9281",
		},
	}
}

type issue9281BlockingStreamBody struct {
	ctx        context.Context
	initial    []byte
	sentInit   bool
	readingCh  chan struct{}
	signalOnce sync.Once
}

func (b *issue9281BlockingStreamBody) Read(p []byte) (int, error) {
	if !b.sentInit && len(b.initial) > 0 {
		b.sentInit = true
		n := copy(p, b.initial)
		b.initial = b.initial[n:]
		if len(b.initial) > 0 {
			b.sentInit = false
		}
		return n, nil
	}
	b.signalOnce.Do(func() {
		if b.readingCh != nil {
			close(b.readingCh)
		}
	})
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *issue9281BlockingStreamBody) Close() error {
	return nil
}

func TestIssue9281_ReplayLedgerAndContextHashLogsCarryRequestID(t *testing.T) {
	internalcache.ClearAntigravityReasoningReplayCache()
	t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

	hook := installIssue9281DebugHook(t)
	const reqID = "019b9281-0000-7000-8000-444455556666"
	ctx := logging.WithRequestID(context.Background(), reqID)

	const modelName = "gemini-4-helium"
	sessionID := "sess-9281-ctx-hash"
	callID := "cpa_gemini_0123456789abcdef0123456789abcdef"

	doc := ojson.NewDocString(`{"request":{"sessionId":"` + sessionID + `","contents":[{"role":"user","parts":[{"text":"changed context"}]},{"role":"model","parts":[{"functionCall":{"id":"` + callID + `","name":"lookup","args":{"q":"a"}}}]}]}}`)
	req := cliproxyexecutor.Request{
		Model:   modelName,
		Payload: doc.Bytes(),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
	}
	scope := antigravityReasoningReplayScopeFromRequestDoc(ctx, modelName, req, opts, doc)
	if !scope.valid() {
		t.Fatal("expected valid replay scope")
	}

	item := []byte(`{"type":"function_call_part","call_id":"` + callID + `","name":"lookup","args":{"q":"a"},"thoughtSignature":"EjQKMgEMOdbHO0Gd+c9Mxk4ELwPGbpCEcp2mFfYYLix2UVtBH3fL8GECc4+JITVnHF4qZDsA","contextHash":"deadbeef"}`)
	if _, errReplace := internalcache.ReplaceAntigravityReasoningReplayItemsIfUnchanged(ctx, scope.modelName, scope.sessionKey, internalcache.AntigravityReasoningReplaySnapshot{}, [][]byte{item}); errReplace != nil {
		t.Fatalf("seed replay cache: %v", errReplace)
	}

	_, _, errApply := applyAntigravityReasoningReplayCacheDoc(ctx, modelName, req, opts, doc)
	if errApply != nil {
		t.Fatalf("applyAntigravityReasoningReplayCacheDoc error: %v", errApply)
	}

	var sawLedger, sawContextHashReject bool
	for _, entry := range hook.AllEntries() {
		switch {
		case strings.Contains(entry.Message, "antigravity replay: ledger items="):
			sawLedger = true
			if got := entry.Data["request_id"]; got != reqID {
				t.Errorf("replay ledger log missing request_id: got %v, want %q (msg=%q)", got, reqID, entry.Message)
			}
		case strings.Contains(entry.Message, "antigravity replay: context hash rejected"):
			sawContextHashReject = true
			if got := entry.Data["request_id"]; got != reqID {
				t.Errorf("replay context hash rejection log missing request_id: got %v, want %q (msg=%q)", got, reqID, entry.Message)
			}
		}
	}
	if !sawLedger {
		t.Error("expected antigravity replay ledger debug log")
	}
	if !sawContextHashReject {
		t.Error("expected antigravity replay context hash rejection debug log")
	}
}
