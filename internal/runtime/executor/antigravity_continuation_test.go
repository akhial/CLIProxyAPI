package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityContinuationDocPreservesConversationAndRefreshesRequestID(t *testing.T) {
	if helps.AntigravityMaxContinuationLegs != 32 {
		t.Fatalf("AntigravityMaxContinuationLegs = %d, want 32", helps.AntigravityMaxContinuationLegs)
	}
	if helps.AntigravityMaxContinuationRetriesPerLeg != 3 {
		t.Fatalf("AntigravityMaxContinuationRetriesPerLeg = %d, want 3", helps.AntigravityMaxContinuationRetriesPerLeg)
	}
	if helps.AntigravityContinuationInitialBackoff != 100*time.Millisecond {
		t.Fatalf("AntigravityContinuationInitialBackoff = %s, want 100ms", helps.AntigravityContinuationInitialBackoff)
	}
	if helps.AntigravityContinuationMaxRetryBackoff != 5*time.Second {
		t.Fatalf("AntigravityContinuationMaxRetryBackoff = %s, want 5s", helps.AntigravityContinuationMaxRetryBackoff)
	}
	if helps.AntigravityContinuationMaxErrorResumeDelay != 60*time.Second {
		t.Fatalf("AntigravityContinuationMaxErrorResumeDelay = %s, want 60s", helps.AntigravityContinuationMaxErrorResumeDelay)
	}

	if !helps.IsNonTerminalAntigravityFinishReason("CONTINUATION") ||
		!helps.IsNonTerminalAntigravityFinishReason("  continuation ") {
		t.Fatal("IsNonTerminalAntigravityFinishReason should return true for CONTINUATION")
	}
	if helps.IsNonTerminalAntigravityFinishReason("STOP") ||
		helps.IsNonTerminalAntigravityFinishReason("MAX_TOKENS") ||
		helps.IsNonTerminalAntigravityFinishReason("") {
		t.Fatal("IsNonTerminalAntigravityFinishReason should return false for terminal or empty finishReason")
	}

	raw := []byte(`{
		"project": "proj-123",
		"model": "gemini-4-carbon-high",
		"requestId": "agent/casc-1/1700000000000/traj-1/3",
		"userAgent": "antigravity",
		"requestType": "agent",
		"enabledCreditTypes": ["GOOGLE_ONE_AI"],
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "write a long story"}]}],
			"tools": [{"functionDeclarations": [{"name": "read_file"}]}],
			"systemInstruction": {"role": "user", "parts": [{"text": "system"}]},
			"generationConfig": {"maxOutputTokens": 4096, "thinkingConfig": {"includeThoughts": true}},
			"continuationToken": "stale-token",
			"continuation_token": "stale-snake-token",
			"labels": {"cascade_id": "casc-1", "model_enum": "MODEL_PLACEHOLDER_M667", "request_id": "traj-1-0"},
			"sessionId": "sess-1",
			"toolConfig": {"functionCallingConfig": {"mode": "VALIDATED"}}
		}
	}`)
	baseDoc := ojson.NewDoc(raw)
	contDoc := helps.BuildAntigravityContinuationDoc(baseDoc, "next-token-base64==")
	contDoc3 := helps.BuildAntigravityContinuationDoc(baseDoc, "third-token-base64==")

	// Base doc must remain untouched (cloned cleanly).
	if !baseDoc.Get("request.contents").Exists() {
		t.Fatal("baseDoc was mutated: request.contents removed")
	}
	if got := baseDoc.Get("request.continuationToken").String(); got != "stale-token" {
		t.Fatalf("baseDoc continuationToken = %q, want stale-token", got)
	}

	// Hub 2.36.0 cloneCCPARequestWithContinuationToken (0x14256fd80) keeps
	// contents, tools, systemInstruction, and generationConfig intact on wire,
	// deleting only snake_case continuation_token and replacing continuationToken.
	for _, keptPath := range []string{
		"request.contents",
		"request.tools",
		"request.systemInstruction",
		"request.generationConfig",
	} {
		if !contDoc.Get(keptPath).Exists() {
			t.Fatalf("continuation doc dropped %s: %s", keptPath, contDoc.String())
		}
	}
	if contDoc.Get("request.continuation_token").Exists() {
		t.Fatalf("continuation doc still contains snake_case continuation_token: %s", contDoc.String())
	}

	// Verify new continuationToken is set and outer requestId is refreshed cleanly
	// in 5-segment format with unique values across consecutive legs.
	if got := contDoc.Get("request.continuationToken").String(); got != "next-token-base64==" {
		t.Fatalf("request.continuationToken = %q, want next-token-base64==", got)
	}
	leg2ReqID := contDoc.Get("requestId").String()
	leg3ReqID := contDoc3.Get("requestId").String()
	if leg2ReqID == "" || leg2ReqID == "agent/casc-1/1700000000000/traj-1/3" {
		t.Fatalf("leg 2 requestId = %q, want refreshed distinct 5-segment requestId", leg2ReqID)
	}
	if !strings.HasPrefix(leg2ReqID, "agent/casc-1/1700000000000/traj-1/") || len(strings.Split(leg2ReqID, "/")) != 5 {
		t.Fatalf("leg 2 requestId = %q, want 5-segment agent/casc-1/1700000000000/traj-1/<step>", leg2ReqID)
	}
	if leg3ReqID == leg2ReqID || !strings.HasPrefix(leg3ReqID, "agent/casc-1/1700000000000/traj-1/") {
		t.Fatalf("leg 3 requestId = %q, want distinct refreshed 5-segment requestId != %q", leg3ReqID, leg2ReqID)
	}

	// Verify all envelope, conversation, and label fields are preserved.
	checks := map[string]string{
		"project":                         "proj-123",
		"model":                           "gemini-4-carbon-high",
		"userAgent":                       "antigravity",
		"requestType":                     "agent",
		"enabledCreditTypes.0":            "GOOGLE_ONE_AI",
		"request.contents.0.parts.0.text": "write a long story",
		"request.tools.0.functionDeclarations.0.name":   "read_file",
		"request.systemInstruction.parts.0.text":        "system",
		"request.generationConfig.maxOutputTokens":      "4096",
		"request.labels.cascade_id":                     "casc-1",
		"request.labels.model_enum":                     "MODEL_PLACEHOLDER_M667",
		"request.labels.request_id":                     "traj-1-0",
		"request.sessionId":                             "sess-1",
		"request.toolConfig.functionCallingConfig.mode": "VALIDATED",
	}
	for path, want := range checks {
		if got := contDoc.Get(path).String(); got != want {
			t.Fatalf("continuation doc %s = %q, want %q", path, got, want)
		}
	}

	// Verify 2-segment requestId refreshes to a distinct <type>/<uuid> value.
	twoSegBase := ojson.NewDocString(`{"requestId":"agent/req-1","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	twoSegCont := helps.BuildAntigravityContinuationDoc(twoSegBase, "tok-two-seg")
	if got := twoSegCont.Get("requestId").String(); got == "agent/req-1" || !strings.HasPrefix(got, "agent/") {
		t.Fatalf("2-segment refreshed requestId = %q, want agent/<new-id> != agent/req-1", got)
	}

	// Verify flat top-level document handling preserves contents/tools/systemInstruction/generationConfig
	// and does not synthesize a requestId when absent.
	flatBase := ojson.NewDocString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{}],"systemInstruction":{"parts":[{"text":"sys"}]},"generationConfig":{"maxOutputTokens":100},"continuation_token":"old","sessionId":"flat-sess","toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}`)
	flatCont := helps.BuildAntigravityContinuationDoc(flatBase, "flat-tok-2")
	for _, keptPath := range []string{"contents", "tools", "systemInstruction", "generationConfig"} {
		if !flatCont.Get(keptPath).Exists() {
			t.Fatalf("flat continuation doc dropped %s: %s", keptPath, flatCont.String())
		}
	}
	if flatCont.Get("continuation_token").Exists() {
		t.Fatalf("flat continuation doc still contains continuation_token: %s", flatCont.String())
	}
	if flatCont.Get("requestId").Exists() {
		t.Fatalf("flat continuation doc synthesized unexpected requestId: %s", flatCont.String())
	}
	if got := flatCont.Get("continuationToken").String(); got != "flat-tok-2" {
		t.Fatalf("flat continuationToken = %q, want flat-tok-2", got)
	}
	if got := flatCont.Get("sessionId").String(); got != "flat-sess" {
		t.Fatalf("flat sessionId = %q, want flat-sess", got)
	}

	// Verify ExtractAntigravityContinuationToken for both nested and top-level payloads.
	tok, isCont := helps.ExtractAntigravityContinuationToken([]byte(`{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-nested"}]}}`))
	if !isCont || tok != "tok-nested" {
		t.Fatalf("ExtractAntigravityContinuationToken(nested) = (%q, %v), want (tok-nested, true)", tok, isCont)
	}
	tok, isCont = helps.ExtractAntigravityContinuationToken([]byte(`{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-top"}]}`))
	if !isCont || tok != "tok-top" {
		t.Fatalf("ExtractAntigravityContinuationToken(top) = (%q, %v), want (tok-top, true)", tok, isCont)
	}
	tok, isCont = helps.ExtractAntigravityContinuationToken([]byte(`{"response":{"candidates":[{"finishReason":"STOP"}]}}`))
	if isCont || tok != "" {
		t.Fatalf("ExtractAntigravityContinuationToken(STOP) = (%q, %v), want (\"\", false)", tok, isCont)
	}

	// Verify SynthesizeAntigravityMaxTokensPayload.
	synth := helps.SynthesizeAntigravityMaxTokensPayload([]byte(`{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-33"}],"modelVersion":"gemini-4-carbon-high"}}`))
	if got := ojson.GetBytesNoCopy(synth, "response.candidates.0.finishReason").String(); got != "MAX_TOKENS" {
		t.Fatalf("synthesized finishReason = %q, want MAX_TOKENS", got)
	}
	if ojson.GetBytesNoCopy(synth, "response.candidates.0.continuationToken").Exists() {
		t.Fatalf("synthesized payload must delete continuationToken: %s", synth)
	}
}

func TestAntigravityBuildRequestForModelDocSkipsUnfinalizedSnapshot(t *testing.T) {
	exec := NewAntigravityExecutor(&config.Config{})
	auth := newIssue7882Auth(t.Name(), "https://example.invalid")
	selection := cliproxyauth.AntigravityModelSelection{ID: "gemini-3-flash"}

	docUnary := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	_, finalUnary, unfinalizedUnary, errUnary := exec.buildRequestForModelDocInternal(context.Background(), auth, "ya29.tok", selection, docUnary, false, "", "https://example.invalid", false)
	if errUnary != nil {
		t.Fatalf("buildRequestForModelDocInternal(capture=false) error = %v", errUnary)
	}
	if len(finalUnary) == 0 {
		t.Fatal("expected non-empty final payload when captureUnfinalizedBase=false")
	}
	if unfinalizedUnary != nil {
		t.Fatalf("expected nil unfinalizedBase on ordinary unary request, got %d bytes", len(unfinalizedUnary))
	}

	docAuto := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	_, finalAuto, unfinalizedAuto, errAuto := exec.buildRequestForModelDocWithBase(context.Background(), auth, "ya29.tok", selection, docAuto, true, "", "https://example.invalid")
	if errAuto != nil {
		t.Fatalf("buildRequestForModelDocWithBase() error = %v", errAuto)
	}
	if len(finalAuto) == 0 || len(unfinalizedAuto) == 0 {
		t.Fatalf("expected both final (%d) and unfinalized (%d) payloads when captureUnfinalizedBase=true", len(finalAuto), len(unfinalizedAuto))
	}
}

func TestAntigravityStreamScannerBufferIs256MiB(t *testing.T) {
	const want = 256 * 1024 * 1024
	if helps.StreamScannerBuffer != want {
		t.Fatalf("helps.StreamScannerBuffer = %d, want %d (256 MiB)", helps.StreamScannerBuffer, want)
	}
	if streamScannerBuffer != want {
		t.Fatalf("streamScannerBuffer = %d, want %d (256 MiB)", streamScannerBuffer, want)
	}
}

func TestAntigravityContinuationRetryBackoffAnd60sGuard(t *testing.T) {
	t.Run("backoff_capped_at_5s_with_half_interval_jitter_and_honors_retry_info_floor", func(t *testing.T) {
		restoreFull := helps.SetAntigravityContinuationJitterFactorForTest(func() float64 { return 1.0 })
		if got := helps.AntigravityContinuationRetryBackoff(0, nil); got != 100*time.Millisecond {
			restoreFull()
			t.Fatalf("attempt 0 (factor=1.0) backoff = %s, want 100ms", got)
		}
		if got := helps.AntigravityContinuationRetryBackoff(1, nil); got != 200*time.Millisecond {
			restoreFull()
			t.Fatalf("attempt 1 (factor=1.0) backoff = %s, want 200ms", got)
		}
		if got := helps.AntigravityContinuationRetryBackoff(2, nil); got != 400*time.Millisecond {
			restoreFull()
			t.Fatalf("attempt 2 (factor=1.0) backoff = %s, want 400ms", got)
		}
		if got := helps.AntigravityContinuationRetryBackoff(10, nil); got != 5*time.Second {
			restoreFull()
			t.Fatalf("attempt 10 (factor=1.0) backoff = %s, want 5s cap", got)
		}
		if got := helps.AntigravityContinuationRetryBackoff(100, nil); got != 5*time.Second {
			restoreFull()
			t.Fatalf("attempt 100 (factor=1.0) backoff = %s, want 5s cap without overflow", got)
		}

		hintFloor := 12 * time.Second
		if got := helps.AntigravityContinuationRetryBackoff(0, &hintFloor); got != 12*time.Second {
			restoreFull()
			t.Fatalf("attempt 0 with 12s RetryInfo floor = %s, want 12s", got)
		}
		hintOverCap := 90 * time.Second
		if got := helps.AntigravityContinuationRetryBackoff(0, &hintOverCap); got != 100*time.Millisecond {
			restoreFull()
			t.Fatalf("attempt 0 with 90s (>60s) hint = %s, want 100ms", got)
		}
		restoreFull()

		restoreLow := helps.SetAntigravityContinuationJitterFactorForTest(func() float64 { return 0.0 })
		if got := helps.AntigravityContinuationRetryBackoff(0, nil); got != 50*time.Millisecond {
			restoreLow()
			t.Fatalf("attempt 0 (factor=0.0) backoff = %s, want 50ms", got)
		}
		if got := helps.AntigravityContinuationRetryBackoff(10, nil); got != 2500*time.Millisecond {
			restoreLow()
			t.Fatalf("attempt 10 (factor=0.0) backoff = %s, want 2.5s (0.5x of 5s cap)", got)
		}
		restoreLow()

		restoreMid := helps.SetAntigravityContinuationJitterFactorForTest(func() float64 { return 0.5 })
		if got := helps.AntigravityContinuationRetryBackoff(0, nil); got != 75*time.Millisecond {
			restoreMid()
			t.Fatalf("attempt 0 (factor=0.5) backoff = %s, want 75ms", got)
		}
		restoreMid()

		for i := 0; i < 32; i++ {
			got := helps.AntigravityContinuationRetryBackoff(10, nil)
			if got < 2500*time.Millisecond || got > 5*time.Second {
				t.Fatalf("live jittered attempt 10 backoff = %s, want within [2.5s, 5s]", got)
			}
		}
	})

	t.Run("shouldAntigravityContinuationLegRetry_enforces_60s_last_retryinfo_and_429_floor_separation", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth(t.Name(), "https://example.invalid")

		// 503 with 60s retryDelay is allowed; 61s is rejected.
		ok60, delay60 := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusServiceUnavailable, nil, []byte(`{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"60s"}]}}`))
		if !ok60 || delay60 == nil || *delay60 != 60*time.Second {
			t.Fatalf("503 with 60s delay = (%v, %v), want (true, 60s)", ok60, delay60)
		}
		ok61, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusServiceUnavailable, nil, []byte(`{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"61s"}]}}`))
		if ok61 {
			t.Fatal("503 with 61s delay must be rejected by 60s continuation error-resume ceiling")
		}

		// Multiple RetryInfo entries on 503: LAST entry wins for the non-429 floor,
		// while ceiling check still rejects if ANY entry exceeds 60s.
		okMulti, delayMulti := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusServiceUnavailable, nil, []byte(`{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"12s"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"3s"}]}}`))
		if !okMulti || delayMulti == nil || *delayMulti != 3*time.Second {
			t.Fatalf("503 with [12s, 3s] RetryInfo = (%v, %v), want (true, 3s) (last wins)", okMulti, delayMulti)
		}
		okMultiOver, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusServiceUnavailable, nil, []byte(`{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"61s"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"3s"}]}}`))
		if okMultiOver {
			t.Fatal("503 with [61s, 3s] RetryInfo must still be rejected by 60s ceiling across all signals")
		}

		// Ordinary 429 quota / RATE_LIMIT_EXCEEDED with tiny 1s delay MUST NOT resume continuation,
		// even when error.message happens to mention TPU_EXECUTE_ERROR.
		for _, body := range []string{
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1s"}]}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1s"}]}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"TPU_EXECUTE_ERROR occurred while checking quota","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"TPU_EXECUTE_ERROR","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource has been exhausted","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1s"}]}}`,
		} {
			if retryable, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, []byte(body)); retryable {
				t.Fatalf("ordinary 429 must NOT resume continuation, body=%s", body)
			}
			if !antigravityContinuationReadErrorRetryBlocked(http.StatusTooManyRequests, nil, []byte(body)) {
				t.Fatalf("ordinary 429 read-error retry must be blocked, body=%s", body)
			}
		}

		// 429 without an explicit non-capacity ErrorInfo reason, or with an exact
		// decoded transient TPU ErrorInfo reason (including JSON \uXXXX escapes and
		// truncated ErrorInfo carrying unrelated nested metadata.reason), remains
		// retryable with a nil non-429 floor.
		for _, body := range []string{
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"TPU_EXECUTE_ERROR"}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR"}]}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_\u0045RROR"}]}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PREFILL_QUEUE_OVERLOADED"}]}}`,
			`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR"}],"message":"partial`,
			`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR","metadata":{"reason":"backend_restart","tail":"cut`,
			`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_\u0045RROR","metadata":{"reason":"backend_restart","tail":"cut`,
		} {
			okTPU429, delayTPU429 := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, []byte(body))
			if !okTPU429 || delayTPU429 != nil {
				t.Fatalf("429 transient TPU body = (%v, %v), want (true, nil); body=%s", okTPU429, delayTPU429, body)
			}
			if antigravityContinuationReadErrorRetryBlocked(http.StatusTooManyRequests, nil, []byte(body)) {
				t.Fatalf("429 transient TPU read-error retry must NOT be blocked; body=%s", body)
			}
		}

		// Non-exact/unknown ErrorInfo reasons (even when containing a TPU substring),
		// unclosed direct ErrorInfo.reason strings truncated before closing quote,
		// and truncated partial JSON arrays/objects carrying QUOTA_EXHAUSTED must NOT
		// fall through to a TPU text mention in message/metadata.
		for _, body := range []string{
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR_QUOTA_EXHAUSTED"}]}}`,
			`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR_QUOTA_EXHAUSTED","metadata":{"tail":"cut`,
			`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR_QUOTA_EXHAUSTED`,
			`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR_QUOTA_EXHAUSTED`,
			`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR`,
			`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}],"message":"historical TPU_EXECUTE_ERROR`,
			`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"note":"historical TPU_EXECUTE_ERROR`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
		} {
			if retryable, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, []byte(body)); retryable {
				t.Fatalf("non-exact/truncated/mixed non-capacity 429 must NOT resume continuation, body=%s", body)
			}
			if retryable, _ := exec.shouldAntigravityContinuationLegRetryWithErr(context.Background(), auth, http.StatusTooManyRequests, nil, []byte(body), io.ErrUnexpectedEOF); retryable {
				t.Fatalf("non-exact/truncated/mixed non-capacity 429 read-error must NOT resume continuation, body=%s", body)
			}
			if !antigravityContinuationReadErrorRetryBlocked(http.StatusTooManyRequests, nil, []byte(body)) {
				t.Fatalf("non-exact/truncated/mixed non-capacity 429 read-error retry must be blocked, body=%s", body)
			}
		}

		// 429 MODEL_CAPACITY_EXHAUSTED within 60s IS allowed, but does NOT apply the non-429 RetryInfo floor
		// (returns nil floor so capacity backoff stays capped at 5s); >60s is still rejected.
		okCap, delayCap := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"15s"}]}}`))
		if !okCap {
			t.Fatal("429 MODEL_CAPACITY_EXHAUSTED with 15s delay should be retryable on continuation leg")
		}
		if delayCap != nil {
			t.Fatalf("429 MODEL_CAPACITY_EXHAUSTED returned non-429 floor %v, want nil", *delayCap)
		}
		okCap61, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"61s"}]}}`))
		if okCap61 {
			t.Fatal("429 MODEL_CAPACITY_EXHAUSTED with 61s delay must be rejected by 60s ceiling")
		}
	})
}

func TestAntigravityAccumulateUsageMetadataReconciliationAndModalities(t *testing.T) {
	leg1 := []byte(`{
		"promptTokenCount": 100,
		"cachedContentTokenCount": 60,
		"toolUsePromptTokenCount": 10,
		"candidatesTokenCount": 20,
		"thoughtsTokenCount": 5,
		"totalTokenCount": 135,
		"promptTokensDetails": [{"modality": "TEXT", "tokenCount": 80}, {"modality": "IMAGE", "tokenCount": 20}],
		"cacheTokensDetails": [{"modality": "TEXT", "tokenCount": 60}],
		"cachedContentTokenDetails": [{"modality": "TEXT", "tokenCount": 60}],
		"candidatesTokensDetails": [{"modality": "TEXT", "tokenCount": 20}],
		"toolUsePromptTokensDetails": [{"modality": "TEXT", "tokenCount": 10}]
	}`)
	leg2 := []byte(`{
		"promptTokenCount": 115,
		"cachedContentTokenCount": 75,
		"toolUsePromptTokenCount": 12,
		"candidatesTokenCount": 30,
		"thoughtsTokenCount": 8,
		"totalTokenCount": 165,
		"promptTokensDetails": [{"modality": "TEXT", "tokenCount": 95}],
		"cacheTokensDetails": [{"modality": "TEXT", "tokenCount": 75}],
		"cachedContentTokenDetails": [{"modality": "TEXT", "tokenCount": 75}],
		"candidatesTokensDetails": [{"modality": "TEXT", "tokenCount": 30}, {"modality": "AUDIO", "tokenCount": 4}],
		"toolUsePromptTokensDetails": [{"modality": "TEXT", "tokenCount": 12}]
	}`)

	merged := helps.AccumulateAntigravityUsageMetadata(leg1, leg2)
	if got := ojson.GetBytesNoCopy(merged, "promptTokenCount").Int(); got != 115 {
		t.Fatalf("promptTokenCount = %d, want 115 (latest, not summed); merged=%s", got, merged)
	}
	if got := ojson.GetBytesNoCopy(merged, "cachedContentTokenCount").Int(); got != 75 {
		t.Fatalf("cachedContentTokenCount = %d, want 75 (latest); merged=%s", got, merged)
	}
	if got := ojson.GetBytesNoCopy(merged, "toolUsePromptTokenCount").Int(); got != 12 {
		t.Fatalf("toolUsePromptTokenCount = %d, want 12 (latest); merged=%s", got, merged)
	}
	if got := ojson.GetBytesNoCopy(merged, "candidatesTokenCount").Int(); got != 50 {
		t.Fatalf("candidatesTokenCount = %d, want 50 (20+30); merged=%s", got, merged)
	}
	if got := ojson.GetBytesNoCopy(merged, "thoughtsTokenCount").Int(); got != 13 {
		t.Fatalf("thoughtsTokenCount = %d, want 13 (5+8); merged=%s", got, merged)
	}
	// totalTokenCount = latest prompt(115) + summed candidates(50) + summed thoughts(13) + latest toolUsePrompt(12) = 190
	if got := ojson.GetBytesNoCopy(merged, "totalTokenCount").Int(); got != 190 {
		t.Fatalf("totalTokenCount = %d, want 190; merged=%s", got, merged)
	}

	// Verify modality detail arrays: latest for prompt/cache/toolUse, summed for candidates.
	toMap := func(field string) map[string]int64 {
		res := make(map[string]int64)
		for _, item := range ojson.GetBytesNoCopy(merged, field).Array() {
			res[item.Get("modality").String()] = item.Get("tokenCount").Int()
		}
		return res
	}
	if got := toMap("promptTokensDetails"); got["TEXT"] != 95 || got["IMAGE"] != 20 {
		t.Fatalf("promptTokensDetails = %v, want TEXT:95 IMAGE:20", got)
	}
	if got := toMap("cacheTokensDetails"); got["TEXT"] != 75 {
		t.Fatalf("cacheTokensDetails = %v, want TEXT:75", got)
	}
	if got := toMap("cachedContentTokenDetails"); got["TEXT"] != 75 {
		t.Fatalf("cachedContentTokenDetails = %v, want TEXT:75", got)
	}
	if got := toMap("candidatesTokensDetails"); got["TEXT"] != 50 || got["AUDIO"] != 4 {
		t.Fatalf("candidatesTokensDetails = %v, want TEXT:50 AUDIO:4", got)
	}
	if got := toMap("toolUsePromptTokensDetails"); got["TEXT"] != 12 {
		t.Fatalf("toolUsePromptTokensDetails = %v, want TEXT:12", got)
	}

	// Leg 3 omitting promptTokenCount, cachedContentTokenCount, toolUsePromptTokenCount,
	// and modality arrays must preserve prior values.
	leg3Omitted := []byte(`{"candidatesTokenCount":10,"thoughtsTokenCount":2,"totalTokenCount":12}`)
	merged3 := helps.AccumulateAntigravityUsageMetadata(merged, leg3Omitted)
	if got := ojson.GetBytesNoCopy(merged3, "promptTokenCount").Int(); got != 115 {
		t.Fatalf("leg3 omitted promptTokenCount = %d, want preserved 115; merged=%s", got, merged3)
	}
	if got := ojson.GetBytesNoCopy(merged3, "cachedContentTokenCount").Int(); got != 75 {
		t.Fatalf("leg3 omitted cachedContentTokenCount = %d, want preserved 75; merged=%s", got, merged3)
	}
	if got := ojson.GetBytesNoCopy(merged3, "toolUsePromptTokenCount").Int(); got != 12 {
		t.Fatalf("leg3 omitted toolUsePromptTokenCount = %d, want preserved 12; merged=%s", got, merged3)
	}
	if got := ojson.GetBytesNoCopy(merged3, "candidatesTokenCount").Int(); got != 60 {
		t.Fatalf("leg3 candidatesTokenCount = %d, want 60; merged=%s", got, merged3)
	}
	if got := ojson.GetBytesNoCopy(merged3, "thoughtsTokenCount").Int(); got != 15 {
		t.Fatalf("leg3 thoughtsTokenCount = %d, want 15; merged=%s", got, merged3)
	}
	if got := ojson.GetBytesNoCopy(merged3, "totalTokenCount").Int(); got != 202 {
		t.Fatalf("leg3 totalTokenCount = %d, want 202 (115+60+15+12); merged=%s", got, merged3)
	}

	// Leg 4 explicitly reporting 0 for promptTokenCount, cachedContentTokenCount,
	// toolUsePromptTokenCount, and latest modality counts MUST update those fields
	// to 0 (not keep stale values) and recompute totalTokenCount.
	leg4ExplicitZero := []byte(`{"promptTokenCount":0,"cachedContentTokenCount":0,"toolUsePromptTokenCount":0,"candidatesTokenCount":5,"cacheTokensDetails":[{"modality":"TEXT","tokenCount":0}],"toolUsePromptTokensDetails":[{"modality":"TEXT","tokenCount":0}]}`)
	merged4 := helps.AccumulateAntigravityUsageMetadata(merged3, leg4ExplicitZero)
	if got := ojson.GetBytesNoCopy(merged4, "promptTokenCount").Int(); got != 0 {
		t.Fatalf("leg4 explicit promptTokenCount=0 got %d, want 0; merged=%s", got, merged4)
	}
	if got := ojson.GetBytesNoCopy(merged4, "cachedContentTokenCount").Int(); got != 0 {
		t.Fatalf("leg4 explicit cachedContentTokenCount=0 got %d, want 0; merged=%s", got, merged4)
	}
	if got := ojson.GetBytesNoCopy(merged4, "toolUsePromptTokenCount").Int(); got != 0 {
		t.Fatalf("leg4 explicit toolUsePromptTokenCount=0 got %d, want 0; merged=%s", got, merged4)
	}
	if got := ojson.GetBytesNoCopy(merged4, "cacheTokensDetails.0.tokenCount").Int(); got != 0 {
		t.Fatalf("leg4 explicit cacheTokensDetails[0].tokenCount=0 got %d, want 0; merged=%s", got, merged4)
	}
	if got := ojson.GetBytesNoCopy(merged4, "toolUsePromptTokensDetails.0.tokenCount").Int(); got != 0 {
		t.Fatalf("leg4 explicit toolUsePromptTokensDetails[0].tokenCount=0 got %d, want 0; merged=%s", got, merged4)
	}
	if got := ojson.GetBytesNoCopy(merged4, "totalTokenCount").Int(); got != 80 {
		t.Fatalf("leg4 totalTokenCount = %d, want 80 (0+65+15+0); merged=%s", got, merged4)
	}

	// Direct 2-leg contrast: omitted promptTokenCount preserves 50 (total=55),
	// while explicit promptTokenCount=0 updates to 0 (total=5).
	basePrompt50 := []byte(`{"promptTokenCount":50}`)
	withOmittedPrompt := helps.AccumulateAntigravityUsageMetadata(basePrompt50, []byte(`{"candidatesTokenCount":5}`))
	if gotP, gotT := ojson.GetBytesNoCopy(withOmittedPrompt, "promptTokenCount").Int(), ojson.GetBytesNoCopy(withOmittedPrompt, "totalTokenCount").Int(); gotP != 50 || gotT != 55 {
		t.Fatalf("omitted promptTokenCount got (prompt=%d, total=%d), want (50, 55); merged=%s", gotP, gotT, withOmittedPrompt)
	}
	withZeroPrompt := helps.AccumulateAntigravityUsageMetadata(basePrompt50, []byte(`{"promptTokenCount":0,"candidatesTokenCount":5}`))
	if gotP, gotT := ojson.GetBytesNoCopy(withZeroPrompt, "promptTokenCount").Int(), ojson.GetBytesNoCopy(withZeroPrompt, "totalTokenCount").Int(); gotP != 0 || gotT != 5 {
		t.Fatalf("explicit promptTokenCount=0 got (prompt=%d, total=%d), want (0, 5); merged=%s", gotP, gotT, withZeroPrompt)
	}
}

func TestAntigravityContinuationBudgetExhaustedRespectsStopRulesAndRejectsCode9(t *testing.T) {
	t.Run("stream_and_claude_nonstream_reject_inband_grpc_code_9_as_error", func(t *testing.T) {
		for _, mode := range []string{"stream", "claude_nonstream"} {
			t.Run(mode, func(t *testing.T) {
				_ = installFakeTPUSleeper(t, nil)
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					if calls.Add(1) == 1 {
						_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"tok-code9-2"}]}}`+"\n\n")
						return
					}
					_, _ = io.WriteString(w, "data: "+`{"error":{"code":9,"message":"The input token count exceeds the maximum number of tokens allowed"}}`+"\n\n")
				}))
				defer srv.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth(t.Name(), srv.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				var gotErr error
				if mode == "stream" {
					res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
						Model:   "gemini-4-carbon-high",
						Payload: []byte(`{"model":"gemini-4-carbon-high","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatOpenAI,
						ResponseFormat: sdktranslator.FormatOpenAI,
						Stream:         true,
					})
					gotErr = errStream
					if gotErr == nil && res != nil {
						for chunk := range res.Chunks {
							if chunk.Err != nil {
								gotErr = chunk.Err
							}
						}
					}
				} else {
					_, gotErr = exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
						Model:   "claude-sonnet-4-6",
						Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatClaude,
						ResponseFormat: sdktranslator.FormatClaude,
					})
				}
				if gotErr == nil {
					t.Fatal("expected error for gRPC code 9 FAILED_PRECONDITION, got synthetic MAX_TOKENS success")
				}
			})
		}
	})

	t.Run("configured_request_scoped_stop_rule_takes_precedence_over_synthetic_max_tokens", func(t *testing.T) {
		for _, mode := range []string{"stream", "claude_nonstream"} {
			for _, inBand := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s_inband=%v", mode, inBand), func(t *testing.T) {
					_ = installFakeTPUSleeper(t, nil)
					var calls atomic.Int32
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.ReadAll(r.Body)
						if calls.Add(1) == 1 {
							w.Header().Set("Content-Type", "text/event-stream")
							w.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"leg1"}]},"finishReason":"CONTINUATION","continuationToken":"tok-stop-2"}]}}`+"\n\n")
							return
						}
						errJSON := `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"max_output_tokens has already been exhausted"}}`
						if inBand {
							w.Header().Set("Content-Type", "text/event-stream")
							w.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(w, "data: "+errJSON+"\n\n")
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, errJSON)
					}))
					defer srv.Close()

					cfg := &config.Config{
						OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{
							"antigravity": {{
								Status: http.StatusBadRequest,
								Match:  []string{"has already been exhausted"},
								Action: cliproxyauth.RequestScopedActionStop,
							}},
						},
					}
					exec := NewAntigravityExecutor(cfg)
					auth := newIssue7882Auth(t.Name(), srv.URL)
					t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

					var gotErr error
					if mode == "stream" {
						res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
							Model:   "gemini-4-carbon-high",
							Payload: []byte(`{"model":"gemini-4-carbon-high","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
						}, cliproxyexecutor.Options{
							SourceFormat:   sdktranslator.FormatOpenAI,
							ResponseFormat: sdktranslator.FormatOpenAI,
							Stream:         true,
						})
						gotErr = errStream
						if gotErr == nil && res != nil {
							for chunk := range res.Chunks {
								if chunk.Err != nil {
									gotErr = chunk.Err
								}
							}
						}
					} else {
						_, gotErr = exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
							Model:   "claude-sonnet-4-6",
							Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
						}, cliproxyexecutor.Options{
							SourceFormat:   sdktranslator.FormatClaude,
							ResponseFormat: sdktranslator.FormatClaude,
						})
					}
					if gotErr == nil {
						t.Fatal("expected request-scoped stop rule error, got synthetic MAX_TOKENS success")
					}
				})
			}
		}
	})
}

func TestAntigravityLazyProjectDiscoveryCachesPaidTierPerCredential(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	var passACount atomic.Int32
	var passBCount atomic.Int32
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		switch req.Header.Get("Authorization") {
		case "Bearer tok-lazy-a":
			switch passACount.Add(1) {
			case 1:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"proj-lazy-a","currentTier":{"id":"free-tier"}}`)),
				}, nil
			case 2:
				if !strings.Contains(string(body), `"cloudaicompanionProject":"proj-lazy-a"`) {
					t.Errorf("pass 2 missing cloudaicompanionProject: %s", body)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"proj-lazy-a","paidTier":{"id":"g1-pro-tier"}}`)),
				}, nil
			default:
				t.Errorf("unexpected extra loadCodeAssist call for authA")
				return nil, errors.New("unexpected extra call")
			}
		case "Bearer tok-lazy-b":
			passBCount.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"proj-lazy-b","currentTier":{"id":"free-tier"}}`)),
			}, nil
		default:
			t.Errorf("unexpected Authorization header: %s", req.Header.Get("Authorization"))
			return nil, errors.New("unexpected auth")
		}
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	exec := NewAntigravityExecutor(&config.Config{})

	authA := &cliproxyauth.Auth{
		ID:                "auth-lazy-tier-a",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "tok-lazy-a",
			"refresh_token": "rt-lazy-a",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	authB := &cliproxyauth.Auth{
		ID:                "auth-lazy-tier-b",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "tok-lazy-b",
			"refresh_token": "rt-lazy-b",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}

	projectIDA, errProjA := exec.projectIDForRequest(ctx, authA, "tok-lazy-a", true)
	if errProjA != nil {
		t.Fatalf("projectIDForRequest(authA) error = %v", errProjA)
	}
	if projectIDA != "proj-lazy-a" {
		t.Fatalf("projectIDA = %q, want proj-lazy-a", projectIDA)
	}
	if passACount.Load() != 2 {
		t.Fatalf("authA loadCodeAssist passes = %d, want 2", passACount.Load())
	}
	// Shared auth metadata must NOT be mutated by lazy discovery.
	if _, exists := authA.Metadata["paid_tier"]; exists {
		t.Fatalf("authA.Metadata[paid_tier] was mutated unexpectedly: %v", authA.Metadata["paid_tier"])
	}
	if _, exists := authA.Metadata["project_id"]; exists {
		t.Fatalf("authA.Metadata[project_id] was mutated unexpectedly: %v", authA.Metadata["project_id"])
	}

	// Subsequent tier resolution for authA uses cached pass-2 paidTier.
	if got := resolveAntigravityUserTierWithSelection(authA, cliproxyauth.AntigravityModelSelection{}); got != "g1-pro-tier" {
		t.Fatalf("resolveAntigravityUserTierWithSelection(authA) = %q, want g1-pro-tier", got)
	}
	// Second lazy project lookup hits cache without extra loadCodeAssist calls.
	if projectIDA2, errProjA2 := exec.projectIDForRequest(ctx, authA, "tok-lazy-a", true); errProjA2 != nil || projectIDA2 != "proj-lazy-a" {
		t.Fatalf("cached projectIDForRequest(authA) = (%q, %v), want (proj-lazy-a, nil)", projectIDA2, errProjA2)
	}
	if passACount.Load() != 2 {
		t.Fatalf("expected cache hit on second lookup, got %d loadCodeAssist calls", passACount.Load())
	}

	// Explicit metadata or live selection tier still takes precedence over cached lazy paidTier.
	if got := resolveAntigravityUserTierWithSelection(authA, cliproxyauth.AntigravityModelSelection{AICodeUserTier: "g1-ultra-tier"}); got != "g1-ultra-tier" {
		t.Fatalf("selection tier priority = %q, want g1-ultra-tier", got)
	}
	authAExplicit := authA.Clone()
	authAExplicit.Metadata["paid_tier"] = "explicit-paid-tier"
	if got := resolveAntigravityUserTierWithSelection(authAExplicit, cliproxyauth.AntigravityModelSelection{}); got != "explicit-paid-tier" {
		t.Fatalf("explicit metadata paid_tier priority = %q, want explicit-paid-tier", got)
	}

	// Matching explicit project_id reuses the cached paidTier; switching project_id
	// to a different project under the same auth/grant/generation must NOT reuse it.
	authASameProject := authA.Clone()
	authASameProject.Metadata["project_id"] = "proj-lazy-a"
	if got := antigravityCachedLazyPaidTier(authASameProject); got != "g1-pro-tier" {
		t.Fatalf("antigravityCachedLazyPaidTier(same project) = %q, want g1-pro-tier", got)
	}
	if got := resolveAntigravityUserTierWithSelection(authASameProject, cliproxyauth.AntigravityModelSelection{}); got != "g1-pro-tier" {
		t.Fatalf("resolveAntigravityUserTierWithSelection(same project) = %q, want g1-pro-tier", got)
	}
	authASwitchedProject := authA.Clone()
	authASwitchedProject.Metadata["project_id"] = "proj-switched-b"
	if got := antigravityCachedLazyPaidTier(authASwitchedProject); got != "" {
		t.Fatalf("antigravityCachedLazyPaidTier(switched project) = %q, want empty", got)
	}
	if got := resolveAntigravityUserTierWithSelection(authASwitchedProject, cliproxyauth.AntigravityModelSelection{}); got != "" {
		t.Fatalf("resolveAntigravityUserTierWithSelection(switched project) = %q, want empty", got)
	}

	// Per-credential isolation: authB must NOT see authA's cached paidTier.
	if got := resolveAntigravityUserTierWithSelection(authB, cliproxyauth.AntigravityModelSelection{}); got != "" {
		t.Fatalf("authB before discovery resolved tier = %q, want empty", got)
	}
	projectIDB, errProjB := exec.projectIDForRequest(ctx, authB, "tok-lazy-b", true)
	if errProjB != nil || projectIDB != "proj-lazy-b" {
		t.Fatalf("projectIDForRequest(authB) = (%q, %v), want (proj-lazy-b, nil)", projectIDB, errProjB)
	}
	if got := resolveAntigravityUserTierWithSelection(authB, cliproxyauth.AntigravityModelSelection{}); got != "" {
		t.Fatalf("authB without paidTier resolved tier = %q, want empty", got)
	}
	if passBCount.Load() != 2 {
		t.Fatalf("authB loadCodeAssist passes = %d, want 2", passBCount.Load())
	}
}

type failingAfterPrefixReadCloser struct {
	prefix *strings.Reader
	err    error
}

func (r *failingAfterPrefixReadCloser) Read(p []byte) (int, error) {
	if r.prefix != nil && r.prefix.Len() > 0 {
		return r.prefix.Read(p)
	}
	return 0, r.err
}

func (r *failingAfterPrefixReadCloser) Close() error {
	return nil
}

type captureAntigravityUnaryUsagePlugin struct {
	authID  string
	records chan usage.Record
}

func (p *captureAntigravityUnaryUsagePlugin) HandleUsage(_ context.Context, record usage.Record) {
	if p == nil || record.AuthID != p.authID {
		return
	}
	select {
	case p.records <- record:
	default:
	}
}

func TestAntigravityUnaryReplayDoesNotCommitNonTerminalPlaceholderFinishReason(t *testing.T) {
	const model = "gemini-4-carbon-high"
	existingSig := issue4959GeminiThoughtSignature()
	incompleteSig := existingSig[:len(existingSig)-4] + "AAAA"
	if incompleteSig == existingSig {
		incompleteSig = existingSig[:len(existingSig)-4] + "BBBB"
	}

	cases := []struct {
		name      string
		useSettle bool
		body      string
	}{
		{
			name:      "settle with FINISH_REASON_UNSPECIFIED",
			useSettle: true,
			body:      `{"response":{"candidates":[{"content":{"parts":[{"text":"partial","thoughtSignature":"` + incompleteSig + `"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}]}}`,
		},
		{
			name:      "settle with string zero",
			useSettle: true,
			body:      `{"candidates":[{"content":{"parts":[{"text":"partial","thoughtSignature":"` + incompleteSig + `"}]},"finishReason":"0"}]}`,
		},
		{
			name:      "settle with numeric zero",
			useSettle: true,
			body:      `{"candidates":[{"content":{"parts":[{"text":"partial","thoughtSignature":"` + incompleteSig + `"}]},"finishReason":0}]}`,
		},
		{
			name:      "settle with snake_case finish_reason unspecified",
			useSettle: true,
			body:      `{"response":{"candidates":[{"content":{"parts":[{"text":"partial","thoughtSignature":"` + incompleteSig + `"}]},"finish_reason":"FINISH_REASON_UNSPECIFIED"}]}}`,
		},
		{
			name:      "cacheFromResponse with FINISH_REASON_UNSPECIFIED",
			useSettle: false,
			body:      `{"response":{"candidates":[{"content":{"parts":[{"text":"partial","thoughtSignature":"` + incompleteSig + `"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}]}}`,
		},
		{
			name:      "cacheFromResponse with string zero",
			useSettle: false,
			body:      `{"candidates":[{"content":{"parts":[{"text":"partial","thoughtSignature":"` + incompleteSig + `"}]},"finishReason":"0"}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionID := "sess-p2-nonterminal-" + strings.ReplaceAll(tc.name, " ", "-")
			ctx := internalcache.WithSignatureCacheScope(context.Background(), "auth-p2-"+sessionID)
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatOpenAI,
				Metadata: map[string]any{
					cliproxyexecutor.CallerScopeMetadataKey: "caller-p2-" + sessionID,
				},
			}
			turn1Payload := []byte(`{"sessionId":"` + sessionID + `","request":{"contents":[{"role":"user","parts":[{"text":"turn one"}]}]}}`)
			turn2Payload := []byte(`{"sessionId":"` + sessionID + `","request":{"contents":[{"role":"user","parts":[{"text":"turn one"}]},{"role":"model","parts":[{"text":"answer one"}]},{"role":"user","parts":[{"text":"turn two"}]}]}}`)

			// Seed existing committed replay record with existingSig.
			turn1Doc := ojson.NewDoc(turn1Payload)
			scope, _, errPrep := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, model, cliproxyexecutor.Request{}, opts, turn1Doc)
			if errPrep != nil {
				t.Fatalf("turn 1 prepare error = %v", errPrep)
			}
			seedBody := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"answer one","thoughtSignature":"` + existingSig + `"}]},"finishReason":"STOP"}]}}`)
			cacheAntigravityReasoningReplayFromResponse(ctx, scope, turn1Doc.Bytes(), seedBody)

			// Prepare a fresh scope against the seeded cache (fresh cacheSnapshot),
			// then attempt to settle/cache an incomplete response with a non-terminal placeholder finishReason.
			retryDoc := ojson.NewDoc(turn1Payload)
			scope2, _, errPrep2 := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, model, cliproxyexecutor.Request{}, opts, retryDoc)
			if errPrep2 != nil {
				t.Fatalf("retry prepare error = %v", errPrep2)
			}
			if tc.useSettle {
				settleAntigravityUnaryContinuationReplay(ctx, "auth-p2-"+sessionID, "", false, false, "", scope2, retryDoc.Bytes(), []byte(tc.body))
			} else {
				cacheAntigravityReasoningReplayFromResponse(ctx, scope2, retryDoc.Bytes(), []byte(tc.body))
			}

			// Verify the existing committed replay signature was NOT overwritten by the incomplete turn.
			verifyDoc := ojson.NewDoc(turn2Payload)
			if _, _, errVerify := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, model, cliproxyexecutor.Request{}, opts, verifyDoc); errVerify != nil {
				t.Fatalf("verify prepare error = %v", errVerify)
			}
			if got := verifyDoc.Get("request.contents.1.parts.0.thoughtSignature").String(); got != existingSig {
				t.Fatalf("existing replay signature overwritten: got %q, want %q", got, existingSig)
			}
		})
	}

	// Verify an omitted finishReason still commits via fallback.
	t.Run("omitted finishReason still commits", func(t *testing.T) {
		sessionID := "sess-p2-omitted-finish"
		ctx := internalcache.WithSignatureCacheScope(context.Background(), "auth-p2-"+sessionID)
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAI,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-p2-" + sessionID,
			},
		}
		turn1Payload := []byte(`{"sessionId":"` + sessionID + `","request":{"contents":[{"role":"user","parts":[{"text":"turn one"}]}]}}`)
		turn2Payload := []byte(`{"sessionId":"` + sessionID + `","request":{"contents":[{"role":"user","parts":[{"text":"turn one"}]},{"role":"model","parts":[{"text":"answer omitted"}]},{"role":"user","parts":[{"text":"turn two"}]}]}}`)

		turn1Doc := ojson.NewDoc(turn1Payload)
		scope, _, errPrep := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, model, cliproxyexecutor.Request{}, opts, turn1Doc)
		if errPrep != nil {
			t.Fatalf("turn 1 prepare error = %v", errPrep)
		}
		omittedBody := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"answer omitted","thoughtSignature":"` + existingSig + `"}]}}]}}`)
		settleAntigravityUnaryContinuationReplay(ctx, "auth-p2-"+sessionID, "", false, false, "", scope, turn1Doc.Bytes(), omittedBody)

		turn2Doc := ojson.NewDoc(turn2Payload)
		if _, _, errPrep2 := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, model, cliproxyexecutor.Request{}, opts, turn2Doc); errPrep2 != nil {
			t.Fatalf("turn 2 prepare error = %v", errPrep2)
		}
		if got := turn2Doc.Get("request.contents.1.parts.0.thoughtSignature").String(); got != existingSig {
			t.Fatalf("omitted finishReason replay signature = %q, want %q", got, existingSig)
		}
	})
}
