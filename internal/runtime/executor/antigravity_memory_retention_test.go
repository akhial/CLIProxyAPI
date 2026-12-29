package executor

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	antigravitygemini "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/antigravity/gemini"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type antigravityRetentionRoundTripper func(*http.Request) (*http.Response, error)

func (fn antigravityRetentionRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type antigravityWireBodyProbe struct {
	weak.Pointer[byte]
	size    int
	largest int
}

func (p *antigravityWireBodyProbe) Write(b []byte) (int, error) {
	p.size += len(b)
	if len(b) > p.largest {
		p.Pointer, p.largest = weak.Make(&b[0]), len(b)
	}
	return len(b), nil
}

func TestExtractAntigravityACPSearchMetaAndRecordParity(t *testing.T) {
	const (
		callerMeta   = "worker-acp-search-meta-parity"
		callerLegacy = "worker-acp-search-legacy-parity"
		wantSession  = "session-acp-meta-1234567890"
	)

	makeReq := func() []byte {
		return []byte(`{"requestType":"agent","request":{"sessionId":"` + wantSession + `","tools":[{"functionDeclarations":[{"name":"search_web"}]}]},"padding":"` + strings.Repeat("p", 2048) + `"}`)
	}
	resp := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"search_web","args":{"query":"example weather","domain":"example.org"}}}]}}]}`)

	// Negative cases: missing caller, non-agent requestType, missing sessionId, missing search_web tool.
	if meta := helps.ExtractAntigravityACPSearchMeta(cliproxyexecutor.Options{}, makeReq()); meta.Active() {
		t.Fatal("expected inactive meta for default caller")
	}
	optsMeta := cliproxyexecutor.Options{
		Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerMeta},
	}
	if meta := helps.ExtractAntigravityACPSearchMeta(optsMeta, []byte(`{"requestType":"checkpoint","request":{"sessionId":"s1","tools":[{"functionDeclarations":[{"name":"search_web"}]}]}}`)); meta.Active() {
		t.Fatal("expected inactive meta for non-agent requestType")
	}
	if meta := helps.ExtractAntigravityACPSearchMeta(optsMeta, []byte(`{"requestType":"agent","request":{"tools":[{"functionDeclarations":[{"name":"search_web"}]}]}}`)); meta.Active() {
		t.Fatal("expected inactive meta when sessionId is missing")
	}
	if meta := helps.ExtractAntigravityACPSearchMeta(optsMeta, []byte(`{"requestType":"agent","request":{"sessionId":"s1","tools":[{"functionDeclarations":[{"name":"read_file"}]}]}}`)); meta.Active() {
		t.Fatal("expected inactive meta when search_web is not declared")
	}

	// Positive meta path: mutate request buffer in place after extraction to verify detachment.
	reqBuf := makeReq()
	meta := helps.ExtractAntigravityACPSearchMeta(optsMeta, reqBuf)
	if !meta.Active() {
		t.Fatal("expected active meta for valid ACP search request")
	}
	for i := range reqBuf {
		reqBuf[i] = 'X'
	}
	helps.RecordAntigravityACPSearchCallsWithMeta(meta, resp)

	// Positive legacy path for direct parity comparison.
	optsLegacy := cliproxyexecutor.Options{
		Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerLegacy},
	}
	helps.RecordAntigravityACPSearchCalls(optsLegacy, makeReq(), resp)

	// Verify both paths authorize a follow-up ACP search with the exact same sessionId.
	auth := testAntigravityACPAuth("https://antigravity.test")
	for _, tc := range []struct {
		name   string
		caller string
	}{
		{"meta", callerMeta},
		{"legacy", callerLegacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDoc([]byte(`{"request":` + sampleACPSearch + `}`))
			followOpts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatGemini,
				OriginalRequest: []byte(sampleACPSearch),
				Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: tc.caller},
			}
			acpMeta, errACP := helps.ApplyAntigravityACPRequestDoc(doc, followOpts, auth, "proj-acp-test", "gemini-3.5-flash-lite", "")
			if errACP != nil {
				t.Fatalf("ApplyAntigravityACPRequestDoc() error = %v", errACP)
			}
			if !acpMeta.Matched || !acpMeta.IsSearch || acpMeta.SessionID != wantSession {
				t.Fatalf("ApplyAntigravityACPRequestDoc() = %+v, want Matched=true IsSearch=true SessionID=%q", acpMeta, wantSession)
			}
			if got := doc.Get("request.sessionId").String(); got != wantSession {
				t.Fatalf("doc request.sessionId = %q, want %q", got, wantSession)
			}
		})
	}
}

func TestPrepareAntigravityRequestSkipsOriginalTranslatedCloneWithoutDefaultRules(t *testing.T) {
	const (
		convID = "22222222-3333-4444-8555-666666666666"
		model  = "gemini-3-flash"
	)
	auth := testAntigravityACPAuth("https://antigravity.test")
	body := sampleACPMainPayload("linux", convID, "hello memory retention")
	req := cliproxyexecutor.Request{Model: model, Payload: body}
	opts := acpImageOptions(t.Name(), model, body, true)

	t.Run("no_payload_default_rules", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: model, Protocol: "antigravity"}},
					Params: map[string]any{"generationConfig.temperature": 0.25},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		for _, countTokens := range []bool{false, true} {
			prepared, errPrepare := exec.prepareAntigravityRequest(t.Context(), auth, req, opts, model, !countTokens, countTokens, helps.AntigravityACPRequestInfo{})
			if errPrepare != nil {
				t.Fatalf("prepareAntigravityRequest(countTokens=%t) error = %v", countTokens, errPrepare)
			}
			if len(prepared.translated) == 0 {
				t.Fatalf("prepareAntigravityRequest(countTokens=%t) produced empty translated payload", countTokens)
			}
			if prepared.originalTranslated != nil {
				t.Fatalf("prepareAntigravityRequest(countTokens=%t) cloned originalTranslated (%d bytes) when Payload.Default is empty", countTokens, len(prepared.originalTranslated))
			}
		}
	})

	t.Run("with_payload_default_rules_preserves_final_barrier", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Default: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: model, Protocol: "antigravity"}},
					Params: map[string]any{
						"generationConfig.topP":        0.77,
						"generationConfig.temperature": 0.42,
					},
				}},
			},
		}
		// Seed topP in the incoming payload while omitting temperature so Default
		// must preserve topP and inject temperature at the final semantic barrier.
		reqDoc := ojson.NewDoc(body)
		if errSet := reqDoc.Set("generationConfig.topP", 0.91); errSet != nil {
			t.Fatalf("set topP: %v", errSet)
		}
		withTopP := reqDoc.Bytes()
		reqWithTopP := cliproxyexecutor.Request{Model: model, Payload: withTopP}
		optsWithTopP := acpImageOptions(t.Name(), model, withTopP, true)

		exec := NewAntigravityExecutor(cfg)
		prepared, errPrepare := exec.prepareAntigravityRequest(t.Context(), auth, reqWithTopP, optsWithTopP, model, true, false, helps.AntigravityACPRequestInfo{})
		if errPrepare != nil {
			t.Fatalf("prepareAntigravityRequest() error = %v", errPrepare)
		}
		if len(prepared.originalTranslated) == 0 || len(prepared.translated) == 0 {
			t.Fatalf("expected both originalTranslated and translated to be populated")
		}
		if &prepared.originalTranslated[0] == &prepared.translated[0] {
			t.Fatal("expected originalTranslated and translated to use separate backing arrays when Default rules match")
		}

		doc := ojson.NewDoc(prepared.translated)
		finalize := helps.NewPayloadFinalizerWithSourceModels(cfg, exec.Identifier(), prepared.model.ID, "antigravity", "request", prepared.originalTranslated, reqWithTopP, optsWithTopP, model)
		reqCtx := withAntigravityRequestOptions(helps.WithPayloadFinalizer(t.Context(), finalize), optsWithTopP, reqWithTopP)
		built, errBuild := exec.buildRequestForModelDocRouted(reqCtx, auth, prepared.token, prepared.model.AntigravityModelSelection, doc, true, "", "https://antigravity.test", false)
		if errBuild != nil {
			t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
		}
		if got := ojson.GetBytesNoCopy(built.payload, "request.generationConfig.topP").Float(); got != 0.91 {
			t.Fatalf("generationConfig.topP = %v, want 0.91 (preserved from original)", got)
		}
		if got := ojson.GetBytesNoCopy(built.payload, "request.generationConfig.temperature").Float(); got != 0.42 {
			t.Fatalf("generationConfig.temperature = %v, want 0.42 (applied by Payload.Default)", got)
		}
	})
}

func TestBuildRequestForModelDocRoutedUnfinalizedBaseAndDirectDedupe(t *testing.T) {
	const model = "gemini-3-flash"
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: model, Protocol: "antigravity"}},
				Params: map[string]any{"generationConfig.temperature": 0.15},
			}},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := testAntigravityACPAuth("https://antigravity.test")
	selection := cliproxyauth.SelectAntigravityModel(t.Context(), auth, model, "", cfg)

	raw := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]},"parent":"projects/temp"}}`)
	doc := ojson.NewDoc(raw)
	req := cliproxyexecutor.Request{Model: model, Payload: raw}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}
	finalize := helps.NewPayloadFinalizerWithSourceModels(cfg, exec.Identifier(), selection.ID, "antigravity", "request", nil, req, opts, model)
	reqCtx := withAntigravityRequestOptions(helps.WithPayloadFinalizer(t.Context(), finalize), opts, req)

	built, errBuild := exec.buildRequestForModelDocRouted(reqCtx, auth, "tok-test", selection, doc, true, "", "https://antigravity.test", true)
	if errBuild != nil {
		t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
	}
	if len(built.unfinalizedBase) == 0 {
		t.Fatal("expected non-empty unfinalizedBase when captureUnfinalizedBase=true")
	}
	if ojson.GetBytesNoCopy(built.unfinalizedBase, "request.aicode").Exists() || ojson.GetBytesNoCopy(built.unfinalizedBase, "request.parent").Exists() {
		t.Fatalf("unfinalizedBase leaked v1alpha-only fields: %s", built.unfinalizedBase)
	}
	if ojson.GetBytesNoCopy(built.unfinalizedBase, "request.generationConfig.temperature").Exists() {
		t.Fatalf("unfinalizedBase must not contain post-finalization overrides: %s", built.unfinalizedBase)
	}
	if got := ojson.GetBytesNoCopy(built.unfinalizedBase, "enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
		t.Fatalf("unfinalizedBase enabledCreditTypes.0 = %q, want GOOGLE_ONE_AI", got)
	}
	if got := ojson.GetBytesNoCopy(built.payload, "request.generationConfig.temperature").Float(); got != 0.15 {
		t.Fatalf("final payload temperature = %v, want 0.15", got)
	}

	// Direct caller of geminiToAntigravityDocForAuthWithACP must still deduplicate duplicate keys.
	dupDoc := ojson.NewDoc([]byte(`{"requestType":"chat","requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`))
	isAgent := geminiToAntigravityDocForAuthWithACP(dupDoc, selection, "proj-acp-test", auth, false, false, false, helps.AntigravityACPRequestMeta{})
	if isAgent {
		t.Fatalf("expected first-wins requestType=chat after deduplication, got isAgent=true (doc=%s)", dupDoc.String())
	}
	if got := dupDoc.Get("requestType").String(); got != "chat" {
		t.Fatalf("requestType = %q, want chat", got)
	}
}

func TestAntigravityExecuteStreamReleasesPayloadsPostFirstByte(t *testing.T) {
	const (
		convID      = "33333333-4444-4555-8666-777777777777"
		model       = "gemini-3-flash"
		paddingSize = 2 << 20
	)

	for _, tc := range []struct {
		name string
		gzip bool
	}{
		{"native_gemini_passthrough_releases_buffers_after_first_chunk_plain", false},
		{"native_gemini_passthrough_releases_buffers_after_first_chunk_gzip", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			if tc.gzip {
				gzipMin := 0
				cfg.Antigravity.GzipRequestMinBytes = &gzipMin
			}
			exec := NewAntigravityExecutor(cfg)

			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var bodyReader io.Reader = r.Body
				if tc.gzip {
					if enc := r.Header.Get("Content-Encoding"); enc != "gzip" {
						t.Errorf("upstream Content-Encoding = %q, want gzip", enc)
						http.Error(w, "missing gzip", http.StatusBadRequest)
						return
					}
					gz, errGZ := gzip.NewReader(r.Body)
					if errGZ != nil {
						t.Errorf("gzip.NewReader: %v", errGZ)
						http.Error(w, errGZ.Error(), http.StatusBadRequest)
						return
					}
					defer func() {
						if errClose := gz.Close(); errClose != nil {
							t.Errorf("close gzip reader: %v", errClose)
						}
					}()
					bodyReader = gz
				}
				n, errCopy := io.Copy(io.Discard, bodyReader)
				if errCopy != nil {
					t.Errorf("read upstream request body: %v", errCopy)
					return
				}
				if n < paddingSize {
					t.Errorf("upstream consumed %d bytes, want >= %d", n, paddingSize)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"first\"}]}}]}}\n\n")
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"second\"}]}}]}}\n\n")
				if flusher != nil {
					flusher.Flush()
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"done\"}]},\"finishReason\":\"STOP\"}]}}\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}))
			defer srv.Close()
			defer unblock()

			auth := testAntigravityACPAuth(srv.URL)
			transport := srv.Client().Transport
			upstreamProbeCh := make(chan antigravityWireBodyProbe, 1)
			rt := antigravityRetentionRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.GetBody != nil {
					replay, errReplay := r.GetBody()
					if errReplay != nil {
						return nil, errReplay
					}
					var probe antigravityWireBodyProbe
					_, errCopy := io.Copy(&probe, replay)
					if errClose := replay.Close(); errClose != nil {
						return nil, errClose
					}
					if errCopy != nil {
						return nil, errCopy
					}
					upstreamProbeCh <- probe
				}
				return transport.RoundTrip(r)
			})

			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))

			// Allocate the large request payload inside an isolated helper so this test
			// stack frame never pins req, opts, or the original payload slice.
			startStream := func() (*cliproxyexecutor.StreamResult, weak.Pointer[byte]) {
				payload := sampleACPMainPayload("linux", convID, "hello "+strings.Repeat("a", paddingSize))
				origWeak := weak.Make(&payload[0])
				req := cliproxyexecutor.Request{Model: model, Payload: payload}
				opts := acpImageOptions(t.Name(), model, payload, true)
				res, errStream := exec.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				return res, origWeak
			}

			res, origWeak := startStream()
			var gotChunks []string
			for len(gotChunks) < 2 {
				chunk, ok := <-res.Chunks
				if !ok {
					t.Fatalf("stream closed after %d chunks, want at least 2", len(gotChunks))
				}
				if chunk.Err != nil {
					t.Fatalf("unexpected stream chunk error: %v", chunk.Err)
				}
				gotChunks = append(gotChunks, string(chunk.Payload))
			}
			if !strings.Contains(gotChunks[0], `"first"`) || !strings.Contains(gotChunks[1], `"second"`) {
				t.Fatalf("unexpected initial chunks: %q", gotChunks)
			}

			wireProbe := <-upstreamProbeCh
			if wireProbe.size == 0 {
				t.Fatal("expected non-empty wire body probe")
			}

			// Stream is still open over real net/http transport. Both the original
			// request buffer and the wire/compressed request buffer must be collectible now.
			for i := 0; i < 6 && (origWeak.Value() != nil || wireProbe.Value() != nil); i++ {
				runtime.GC()
			}
			if origWeak.Value() != nil {
				t.Error("original request payload still reachable while Gemini passthrough stream is paused post-first-byte")
			}
			if wireProbe.Value() != nil {
				t.Error("upstream wire request payload still reachable while Gemini passthrough stream is paused post-first-byte")
			}

			// Finish stream cleanly.
			unblock()
			sawDone := false
			for chunk := range res.Chunks {
				if chunk.Err != nil {
					t.Fatalf("stream chunk error during drain: %v", chunk.Err)
				}
				if strings.Contains(string(chunk.Payload), `"done"`) {
					sawDone = true
				}
			}
			if !sawDone {
				t.Fatal("expected final chunk containing \"done\"")
			}
		})
	}

	t.Run("pre_first_byte_retry_preserves_request_body", func(t *testing.T) {
		prevSleep := antigravityTPURetrySleep
		antigravityTPURetrySleep = func(context.Context, time.Duration) error { return nil }
		t.Cleanup(func() { antigravityTPURetrySleep = prevSleep })

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityACPAuth("https://antigravity.test")
		var attempts atomic.Int32
		var firstBody, secondBody []byte
		rt := antigravityRetentionRoundTripper(func(r *http.Request) (*http.Response, error) {
			b, errRead := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if errRead != nil {
				return nil, errRead
			}
			n := attempts.Add(1)
			if n == 1 {
				firstBody = b
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader("data: {\"error\":{\"code\":503,\"status\":\"UNAVAILABLE\",\"message\":\"TPU_EXECUTE_ERROR: transient\"}}\n\n")),
					Request:    r,
				}, nil
			}
			secondBody = b
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"recovered\"}]},\"finishReason\":\"STOP\"}]}}\n\n")),
				Request:    r,
			}, nil
		})

		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
		payload := sampleACPMainPayload("linux", convID, "retry before first byte")
		req := cliproxyexecutor.Request{Model: model, Payload: payload}
		opts := acpImageOptions(t.Name(), model, payload, true)
		res, errStream := exec.ExecuteStream(ctx, auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var out bytes.Buffer
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected chunk error after pre-first-byte retry: %v", chunk.Err)
			}
			out.Write(chunk.Payload)
		}
		if attempts.Load() != 2 {
			t.Fatalf("upstream attempts = %d, want 2", attempts.Load())
		}
		if len(firstBody) == 0 || !bytes.Equal(firstBody, secondBody) {
			t.Fatalf("retry body mismatch: len(first)=%d len(second)=%d", len(firstBody), len(secondBody))
		}
		if !strings.Contains(out.String(), `"recovered"`) {
			t.Fatalf("stream output = %q, want recovered chunk", out.String())
		}
	})

	t.Run("gemini_renamed_tool_restored_after_post_first_byte_release", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityACPAuth("https://antigravity.test")

		const rawToolName = "mcp/tool.with.slashes"
		sanitizedName := util.SanitizeFunctionName(rawToolName)
		if sanitizedName == rawToolName {
			t.Fatalf("test setup: expected %q to require sanitization", rawToolName)
		}

		payloadDoc := ojson.NewDoc(sampleACPMainPayload("linux", convID, "call renamed tool"))
		if errSet := payloadDoc.SetRaw("tools", `[{"functionDeclarations":[{"name":"`+rawToolName+`","description":"Renamed tool","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}]}]`); errSet != nil {
			t.Fatalf("set tools: %v", errSet)
		}
		payload := payloadDoc.Bytes()

		sseBody := strings.Join([]string{
			`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"calling"}]}}]}}`,
			``,
			`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"` + sanitizedName + `","args":{"q":"ok"}}}]},"finishReason":"STOP"}]}}`,
			``,
			``,
		}, "\n")
		rt := antigravityRetentionRoundTripper(func(r *http.Request) (*http.Response, error) {
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseBody)),
				Request:    r,
			}, nil
		})
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
		req := cliproxyexecutor.Request{Model: model, Payload: payload}
		opts := acpImageOptions(t.Name(), model, payload, true)
		res, errStream := exec.ExecuteStream(ctx, auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var out bytes.Buffer
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected chunk error: %v", chunk.Err)
			}
			out.Write(chunk.Payload)
		}
		if !strings.Contains(out.String(), `"`+rawToolName+`"`) {
			t.Fatalf("expected restored original tool name %q in stream output: %s", rawToolName, out.String())
		}
	})

	t.Run("custom_registered_translator_receives_full_request_buffers_across_chunks", func(t *testing.T) {
		var sawCalls atomic.Int32
		var missingBuffers atomic.Int32
		sdktranslator.Default().Register(
			sdktranslator.FormatGemini,
			sdktranslator.FormatAntigravity,
			antigravitygemini.ConvertGeminiRequestToAntigravity,
			sdktranslator.ResponseTransform{
				Stream: func(ctx context.Context, modelName string, originalReq, translatedReq, rawJSON []byte, param *any) [][]byte {
					if !bytes.Equal(bytes.TrimSpace(rawJSON), []byte("[DONE]")) {
						sawCalls.Add(1)
						if len(originalReq) == 0 || len(translatedReq) == 0 {
							missingBuffers.Add(1)
						}
					}
					return antigravitygemini.ConvertAntigravityResponseToGemini(ctx, modelName, originalReq, translatedReq, rawJSON, param)
				},
				NonStream:  antigravitygemini.ConvertAntigravityResponseToGeminiNonStream,
				TokenCount: antigravitygemini.GeminiTokenCount,
			},
		)
		t.Cleanup(func() {
			sdktranslator.Default().RegisterFirstChunkOriginalStream(
				sdktranslator.FormatGemini,
				sdktranslator.FormatAntigravity,
				antigravitygemini.ConvertGeminiRequestToAntigravity,
				sdktranslator.ResponseTransform{
					Stream:     antigravitygemini.ConvertAntigravityResponseToGemini,
					NonStream:  antigravitygemini.ConvertAntigravityResponseToGeminiNonStream,
					TokenCount: antigravitygemini.GeminiTokenCount,
				},
			)
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityACPAuth("https://antigravity.test")
		sseBody := strings.Join([]string{
			`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"one"}]}}]}}`,
			``,
			`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"two"}]},"finishReason":"STOP"}]}}`,
			``,
			``,
		}, "\n")
		rt := antigravityRetentionRoundTripper(func(r *http.Request) (*http.Response, error) {
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseBody)),
				Request:    r,
			}, nil
		})
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
		payload := sampleACPMainPayload("linux", convID, "custom translator test")
		req := cliproxyexecutor.Request{Model: model, Payload: payload}
		opts := acpImageOptions(t.Name(), model, payload, true)
		res, errStream := exec.ExecuteStream(ctx, auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected chunk error: %v", chunk.Err)
			}
		}
		if sawCalls.Load() < 2 {
			t.Fatalf("expected >= 2 custom stream calls, got %d", sawCalls.Load())
		}
		if missingBuffers.Load() != 0 {
			t.Fatalf("custom non-opt-in stream transform saw %d calls with missing request buffers", missingBuffers.Load())
		}
	})
}

func TestAntigravityCountTokensSkipsRequestLogBodyWhenDisabled(t *testing.T) {
	const (
		convID = "44444444-5555-4666-8777-888888888888"
		model  = "gemini-3-flash"
	)
	cfg := &config.Config{}
	cfg.RequestLog = false
	exec := NewAntigravityExecutor(cfg)
	auth := testAntigravityACPAuth("https://antigravity.test")

	rt := antigravityRetentionRoundTripper(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"totalTokens":123}`)),
			Request:    r,
		}, nil
	})

	capture := logging.NewDeferredAPICapture()
	defer capture.Close()
	ctx := logging.WithDeferredAPICapture(t.Context(), capture)
	ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(rt))

	marker := "UNIQUE_COUNT_TOKENS_LARGE_MARKER_" + strings.Repeat("Z", 1024)
	payload := sampleACPMainPayload("linux", convID, marker)
	req := cliproxyexecutor.Request{Model: model, Payload: payload}
	opts := acpImageOptions(t.Name(), model, payload, false)

	resp, errCount := exec.CountTokens(ctx, auth, req, opts)
	if errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "totalTokens").Int(); got != 123 {
		t.Fatalf("totalTokens = %d, want 123 (payload=%s)", got, resp.Payload)
	}
	rendered := capture.RenderAPIRequests()
	if bytes.Contains(rendered, []byte(marker)) {
		t.Fatal("CountTokens recorded full request payload into deferred capture when RequestLog=false")
	}
}
