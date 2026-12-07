package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type antigravityThinkingGroupsKV struct {
	*fakeAntigravityKVClient
	catalogReads int
}

func (c *antigravityThinkingGroupsKV) KVGet(ctx context.Context, key string) ([]byte, bool, error) {
	if strings.HasPrefix(key, "antigravity:model-enums:v1:") {
		c.catalogReads++
	}
	return c.fakeAntigravityKVClient.KVGet(ctx, key)
}

type antigravityThinkingGroupsDispatcher struct {
	t     *testing.T
	auths []*cliproxyauth.Auth
	calls int
}

func (*antigravityThinkingGroupsDispatcher) HeartbeatOK() bool { return true }

func (*antigravityThinkingGroupsDispatcher) AbortAmbiguousDispatch() {}

func (d *antigravityThinkingGroupsDispatcher) RPopAuth(_ context.Context, model, _ string, _ http.Header, _ int) ([]byte, error) {
	if d.calls >= len(d.auths) {
		return nil, fmt.Errorf("unexpected Home dispatch %d", d.calls+1)
	}
	auth := d.auths[d.calls]
	d.calls++
	return mustAntigravityJSON(d.t, map[string]any{
		"model": model, "provider": "antigravity", "auth": auth,
		"model_info": map[string]any{"id": model, "type": "gemini", "thinking": map[string]any{"levels": []string{"low", "high"}}},
	}), nil
}

func captureAntigravityThinkingGroupRequest(t *testing.T, cfg *config.Config, auth *cliproxyauth.Auth, model string, format sdktranslator.Format, payload, path string, requested ...string) ojson.Result {
	t.Helper()
	const response = `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}}`
	var body []byte
	var gotPath string
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		var errRead error
		body, errRead = io.ReadAll(r.Body)
		if errRead != nil {
			return nil, errRead
		}
		out, contentType := response, "application/json"
		if path == antigravityStreamPath {
			out, contentType = "data: "+response+"\n\n", "text/event-stream"
		} else if path == antigravityCountTokensPath {
			out = `{"totalTokens":2}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(out)), Header: http.Header{"Content-Type": []string{contentType}}}, nil
	}))
	exec := NewAntigravityExecutor(cfg)
	req := cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}
	opts := cliproxyexecutor.Options{SourceFormat: format, ResponseFormat: sdktranslator.FormatGemini, OriginalRequest: req.Payload}
	if len(requested) > 0 {
		opts.Metadata = map[string]any{cliproxyexecutor.RequestedModelMetadataKey: requested[0]}
	}
	switch path {
	case antigravityCountTokensPath:
		if _, errCount := exec.CountTokens(ctx, auth, req, opts); errCount != nil {
			t.Fatal(errCount)
		}
	case antigravityStreamPath:
		result, errStream := exec.ExecuteStream(ctx, auth, req, opts)
		if errStream != nil {
			t.Fatal(errStream)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
	default:
		if _, errExecute := exec.Execute(ctx, auth, req, opts); errExecute != nil {
			t.Fatal(errExecute)
		}
	}
	if gotPath != path || len(body) == 0 {
		t.Fatalf("request path = %q, want %q; body=%s", gotPath, path, body)
	}
	return ojson.ParseBytes(body)
}

func assertAntigravityThinkingGroupRequest(t *testing.T, got ojson.Result, modelPath, model, enum, level string, maxTokens int64) {
	t.Helper()
	for path, want := range map[string]string{
		modelPath:                   model,
		"request.labels.model_enum": enum,
		"request.generationConfig.thinkingConfig.thinkingLevel": level,
	} {
		value := got.Get(path)
		if value.Str != want || value.Exists() != (want != "") {
			t.Errorf("%s = %s, want %q; body=%s", path, value.Raw, want, got.Raw)
		}
	}
	value := got.Get("request.generationConfig.maxOutputTokens")
	if value.Int() != maxTokens || value.Exists() != (maxTokens > 0) {
		t.Errorf("maxOutputTokens = %s, want %d; body=%s", value.Raw, maxTokens, got.Raw)
	}
}
