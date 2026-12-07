package executor

import (
	"bytes"
	"context"
	"fmt"
	"github.com/MoeForge/moego/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/protobuf/encoding/protowire"
)

func testGeminiSignaturePayload() string {
	payload := append([]byte{0x0A}, bytes.Repeat([]byte{0x56}, 48)...)
	return base64.StdEncoding.EncodeToString(payload)
}

// testFakeClaudeSignature returns a base64 string starting with 'E' that passes
// the lightweight hasValidClaudeSignature check but has invalid protobuf content
// (first decoded byte 0x12 is correct, but no valid protobuf field 2 follows),
// so it fails deep validation in strict mode.
func testFakeClaudeSignature() string {
	return base64.StdEncoding.EncodeToString([]byte{0x12, 0xFF, 0xFE, 0xFD})
}

func issue4959GeminiThoughtSignature() string {
	return "EjQKMgEMOdbHO0Gd+c9Mxk4ELwPGbpCEcp2mFfYYLix2UVtBH3fL8GECc4+JITVnHF4qZDsA"
}

// issue4959ResponsesModelFirstPayload is the #4959 Responses history: a
// next:function reasoning carrier, then function_call / function_call_output,
// then trailing assistant turns. Trailing model turns are left for a follow-up.
func issue4959ResponsesModelFirstPayload() []byte {
	carrier := "cpa-gemini-responses-carrier-v1:next:function:" + base64.RawStdEncoding.EncodeToString([]byte(issue4959GeminiThoughtSignature()))
	return []byte(`{"model":"gemini-3.7-flash-high","input":[` +
		`{"type":"reasoning","id":"rs_resp_test_detached_before_0","summary":[],"encrypted_content":"` + carrier + `"},` +
		`{"type":"function_call","call_id":"call_bash_1","name":"Bash","arguments":"{\"command\":\"true\"}"},` +
		`{"type":"function_call_output","call_id":"call_bash_1","output":"ok"},` +
		`{"role":"assistant","content":[{"type":"output_text","text":"first"}]},` +
		`{"role":"assistant","content":[{"type":"output_text","text":"second"}]}` +
		`]}`)
}

func contentHasNamedPart(content ojson.Result, partKind, name string) bool {
	for _, part := range content.Get("parts").Array() {
		if part.Get(partKind+".name").String() == name {
			return true
		}
	}
	return false
}

func assertIssue4959LeadingUserContents(t *testing.T, contents []ojson.Result) {
	t.Helper()
	if len(contents) < 3 {
		t.Fatalf("contents too short: %d", len(contents))
	}
	leadingText := contents[0].Get("parts.0.text")
	if contents[0].Get("role").String() != "user" || !leadingText.Exists() || leadingText.String() != "" {
		t.Fatalf("synthetic leading user missing: %s", contents[0].Raw)
	}
	if contents[1].Get("role").String() != "model" || !contentHasNamedPart(contents[1], "functionCall", "Bash") {
		t.Fatalf("function call is not immediately after the synthetic user: %s", contents[1].Raw)
	}
	if !contentHasNamedPart(contents[2], "functionResponse", "Bash") {
		t.Fatalf("function response missing or moved: %s", contents[2].Raw)
	}
}

func testAntigravityAuth(baseURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		Attributes: map[string]string{
			"base_url": baseURL,
		},
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
		},
	}
}

func invalidClaudeThinkingPayload() []byte {
	return []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "bad", "signature": "` + testFakeClaudeSignature() + `"},
					{"type": "text", "text": "hello"}
				]
			}
		]
	}`)
}

func newSignatureDebugHook(t *testing.T) *test.Hook {
	t.Helper()

	previousLevel := log.GetLevel()
	log.SetLevel(log.DebugLevel)
	hook := test.NewLocal(log.StandardLogger())
	t.Cleanup(func() {
		hook.Reset()
		log.SetLevel(previousLevel)
	})
	return hook
}

func assertSignatureDebugDoesNotLeak(t *testing.T, hook *test.Hook, forbidden string) {
	t.Helper()

	if forbidden == "" {
		return
	}
	for _, entry := range hook.AllEntries() {
		if strings.Contains(entry.Message, forbidden) {
			t.Fatalf("debug log leaked signature in message: %q", entry.Message)
		}
		for key, value := range entry.Data {
			if strings.Contains(fmt.Sprint(value), forbidden) {
				t.Fatalf("debug log leaked signature in field %q: %v", key, value)
			}
		}
	}
}

func TestSanitizeAntigravityGeminiRequestSignaturesFinalizesParallelCalls(t *testing.T) {
	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, []byte{0x01, 0x0c, 0x39, 0xd6, 0xc7, 0x34})
	encoded := protowire.AppendTag(nil, 2, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, inner)
	nativeSignature := base64.StdEncoding.EncodeToString(encoded)

	tests := []struct {
		name               string
		firstSignature     string
		secondSignature    string
		wantFirstSignature string
	}{
		{
			name:               "synthetic",
			wantFirstSignature: "skip_thought_signature_validator",
		},
		{
			name:               "native",
			firstSignature:     nativeSignature,
			secondSignature:    "skip_thought_signature_validator",
			wantFirstSignature: nativeSignature,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payloadDoc := ojson.NewDoc([]byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"first","args":{}}},{"functionCall":{"name":"second","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"first","response":{"result":"ok"}}},{"functionResponse":{"name":"second","response":{"result":"ok"}}}]}]}}`))
			if tt.firstSignature != "" {
				_ = payloadDoc.Set("request.contents.0.parts.0.thoughtSignature", tt.firstSignature)
			}
			if tt.secondSignature != "" {
				_ = payloadDoc.Set("request.contents.0.parts.1.thoughtSignature", tt.secondSignature)
			}
			payload := payloadDoc.Bytes()

			output := sanitizeAntigravityGeminiRequestSignatures("gemini-3.5-flash", payload)
			if got := ojson.GetBytes(output, "request.contents.0.parts.0.thoughtSignature").String(); got != tt.wantFirstSignature {
				t.Fatalf("first signature = %q, want %q; output=%s", got, tt.wantFirstSignature, output)
			}
			if signature := ojson.GetBytes(output, "request.contents.0.parts.1.thoughtSignature"); signature.Exists() {
				t.Fatalf("second parallel call should remain unsigned; output=%s", output)
			}
			if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "model" {
				t.Fatalf("functionResponse role = %q, want native Antigravity model role; output=%s", got, output)
			}
		})
	}
}

func TestAntigravityGeminiSignatureNormalizationDoesNotRepeatLogs(t *testing.T) {
	hook := newSignatureDebugHook(t)
	payload := []byte(`{"contents":[{"role":"model","parts":[` +
		`{"functionCall":{"name":"first","args":{}},"thoughtSignature":"` + issue4959GeminiThoughtSignature() + `"},` +
		`{"functionCall":{"name":"second","args":{}},"thoughtSignature":"skip_thought_signature_validator"},` +
		`{"functionCall":{"name":"third","args":{}},"thoughtSignature":"google#skip_thought_signature_validator"}]}]}`)
	translationReq := sdktranslator.RequestEnvelope{Model: "gemini-3.8-flash-high", Stream: true}
	original, working, errTranslate := helps.TranslateRequestEnvelopePairWithCodexMultiAgentV2(t.Context(), nil, &config.Config{},
		sdktranslator.FormatGemini, sdktranslator.FormatAntigravity, translationReq, payload, payload)
	if errTranslate != nil {
		t.Fatalf("translate request pair: %v", errTranslate)
	}
	working = sanitizeAntigravityGeminiRequestSignatures(translationReq.Model, working)

	if got := ojson.GetBytes(working, "request.contents.0.parts.0.thoughtSignature").String(); got != issue4959GeminiThoughtSignature() {
		t.Fatalf("native signature changed: %s", working)
	}
	for _, body := range [][]byte{original, working} {
		for _, index := range []int{1, 2} {
			if ojson.GetBytes(body, fmt.Sprintf("request.contents.0.parts.%d.thoughtSignature", index)).Exists() {
				t.Fatalf("sibling bypass was not removed: %s", body)
			}
		}
	}
	sanitizeLogs := 0
	for _, entry := range hook.AllEntries() {
		if strings.HasPrefix(entry.Message, "gemini request: suppressed repeated thoughtSignature sanitizations") {
			t.Fatalf("suppressed repeated log should no longer be emitted: %q", entry.Message)
		}
		if strings.HasPrefix(entry.Message, "gemini request: sanitized ") {
			sanitizeLogs++
		}
	}
	if sanitizeLogs != 1 {
		t.Fatalf("expected exactly 1 aggregate log entry, got %d", sanitizeLogs)
	}
}

func TestAntigravitySensitiveWordsObfuscatesSystemInstructionOnly(t *testing.T) {
	executor := NewAntigravityExecutor(&config.Config{
		Antigravity: config.AntigravityConfig{SensitiveWords: []string{"proxy"}},
	})
	payload := []byte(`{"request":{"systemInstruction":{"parts":[{"text":"Use proxy safely"}]},"contents":[{"role":"user","parts":[{"text":"proxy remains unchanged"}]}]}}`)

	got := executor.obfuscateSensitiveWords(payload)
	if systemText := ojson.GetBytes(got, "request.systemInstruction.parts.0.text").String(); systemText != "Use p\u034Froxy safely" {
		t.Fatalf("system instruction = %q, want CGJ obfuscation", systemText)
	}
	if contentText := ojson.GetBytes(got, "request.contents.0.parts.0.text").String(); contentText != "proxy remains unchanged" {
		t.Fatalf("content text = %q, want unchanged", contentText)
	}
}

func TestAntigravitySensitiveWordsReplaceFromYAML(t *testing.T) {
	cfg, errParse := config.ParseConfigBytes([]byte(`antigravity:
  sensitive-words:
    - "Codex"
    - "GPT-5"
  sensitive-words-replace:
    "You are Codex, an agent based on GPT-5.": "You are a helpful coding assistant."
`))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	executor := NewAntigravityExecutor(cfg)
	payload := []byte(`{"request":{"systemInstruction":{"parts":[{"text":"You are Codex, an agent based on GPT-5. Avoid mentioning Codex."}]},"contents":[{"role":"user","parts":[{"text":"You are Codex, an agent based on GPT-5."}]}]}}`)

	got := executor.obfuscateSensitiveWords(payload)
	systemText := ojson.GetBytes(got, "request.systemInstruction.parts.0.text").String()
	wantSystem := "You are a helpful coding assistant. Avoid mentioning C\u034Fodex."
	if systemText != wantSystem {
		t.Fatalf("systemInstruction = %q, want %q", systemText, wantSystem)
	}
	contentText := ojson.GetBytes(got, "request.contents.0.parts.0.text").String()
	if contentText != "You are Codex, an agent based on GPT-5." {
		t.Fatalf("contents = %q, want unchanged", contentText)
	}
}

func TestAntigravitySensitivePatternsReplaceFromYAML(t *testing.T) {
	cfg, errParse := config.ParseConfigBytes([]byte(`antigravity:
  sensitive-words:
    - "omp"
    - "RFC 2119"
  sensitive-patterns-replace:
    - pattern: '(?m)^RFC 2119[^\n]*\n?'
      replacement: ""
    - pattern: '(?s)<system[-_](conventions|directive)>.*?</system[-_](conventions|directive)>\n?'
      replacement: ""
    - pattern: '(?m)^You are omp[^\n]*\n?'
      replacement: ""
`))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	executor := NewAntigravityExecutor(cfg)
	payload := []byte(`{"request":{"systemInstruction":{"parts":[{"text":"You are omp's trusted coding assistant.\nRFC 2119 keywords: MUST, REQUIRED.\n<system-conventions>\nRFC 2119 applies.\n</system-conventions>\nKeep this instruction for omp."}]},"contents":[{"role":"user","parts":[{"text":"You are omp's trusted coding assistant."}]}]}}`)

	got := executor.obfuscateSensitiveWords(payload)
	systemText := ojson.GetBytes(got, "request.systemInstruction.parts.0.text").String()
	wantSystem := "Keep this instruction for o\u034Fmp."
	if systemText != wantSystem {
		t.Fatalf("systemInstruction = %q, want %q", systemText, wantSystem)
	}
	contentText := ojson.GetBytes(got, "request.contents.0.parts.0.text").String()
	if contentText != "You are omp's trusted coding assistant." {
		t.Fatalf("contents = %q, want unchanged", contentText)
	}
}

func issue5358ResponsesTrailingReasoningPayload() []byte {
	carrier := "cpa-gemini-responses-carrier-v1:previous:text:" + base64.RawStdEncoding.EncodeToString([]byte(issue4959GeminiThoughtSignature()))
	return []byte(`{"model":"gemini-3.7-flash-high","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},` +
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"world"}]},` +
		`{"type":"reasoning","id":"rs_resp_test_detached_after_1","summary":[],"encrypted_content":"` + carrier + `","internal_chat_message_metadata_passthrough":{"turn_id":"uuid-1"}}` +
		`]}`)
}

func issue6524ResponsesTrailingToolOutputPayload(output string) []byte {
	return []byte(`{"model":"gemini-3-flash","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"look at a.png"}]},` +
		`{"type":"function_call","call_id":"call_1","name":"view_image","arguments":"{\"path\":\"a.png\"}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":` + output + `}` +
		`],"tools":[{"type":"function","name":"view_image","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}`)
}

func issue6524CaptureStreamContents(t *testing.T, payload []byte) []ojson.Result {
	t.Helper()
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
			return
		}
		captured <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
	auth := testAntigravityAuth(server.URL)
	auth.Metadata["project_id"] = "project-1"
	result, errExecute := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}
	body := <-captured
	contents := ojson.GetBytes(body, "request.contents").Array()
	if len(contents) < 2 {
		t.Fatalf("request.contents too short; body=%s", body)
	}
	return contents
}

func TestNormalizeAntigravityGeminiFunctionResponseRolesOrdersMixedParallelResponses(t *testing.T) {
	payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{"file":"one"}}},{"functionCall":{"id":"call-2","name":"read","args":{"file":"two"}}}]},{"role":"user","parts":[{"text":"results follow"},{"functionResponse":{"id":"call-2","name":"read","response":{"result":"two"}}},{"text":"continue"},{"functionResponse":{"id":"call-1","name":"read","response":{"result":"one"}}}]}]}}`)
	if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(payload); errValidate != nil {
		t.Fatalf("ID-matched permuted input should pass pairing validation: %v", errValidate)
	}
	output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
	if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "user" {
		t.Fatalf("mixed functionResponse/user content role = %q, want user; output=%s", got, output)
	}
	parts := ojson.GetBytes(output, "request.contents.1.parts").Array()
	if len(parts) != 4 {
		t.Fatalf("mixed response parts = %d, want 4; output=%s", len(parts), output)
	}
	if got := parts[0].Get("functionResponse.id").String(); got != "call-1" {
		t.Fatalf("first functionResponse.id = %q, want call-1; output=%s", got, output)
	}
	if got := parts[1].Get("functionResponse.id").String(); got != "call-2" {
		t.Fatalf("second functionResponse.id = %q, want call-2; output=%s", got, output)
	}
	if got := parts[2].Get("text").String(); got != "results follow" {
		t.Fatalf("first trailing text = %q; output=%s", got, output)
	}
	if got := parts[3].Get("text").String(); got != "continue" {
		t.Fatalf("second trailing text = %q; output=%s", got, output)
	}
	if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate != nil {
		t.Fatalf("normalized mixed parallel responses are invalid: %v; output=%s", errValidate, output)
	}
}

func TestNormalizeAntigravityGeminiFunctionResponseRolesOrdersParallelResponses(t *testing.T) {
	payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{"file":"one"}}},{"functionCall":{"id":"call-2","name":"read","args":{"file":"two"}}}]},{"role":" Model ","parts":[{"functionResponse":{"id":"call-2","name":"read","response":{"result":"two"}}},{"functionResponse":{"id":"call-1","name":"read","response":{"result":"one"}}}]}]}}`)
	output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
	if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "model" {
		t.Fatalf("functionResponse role = %q, want model; output=%s", got, output)
	}
	if got := ojson.GetBytes(output, "request.contents.1.parts.0.functionResponse.id").String(); got != "call-1" {
		t.Fatalf("first functionResponse.id = %q, want call-1; output=%s", got, output)
	}
	if got := ojson.GetBytes(output, "request.contents.1.parts.1.functionResponse.id").String(); got != "call-2" {
		t.Fatalf("second functionResponse.id = %q, want call-2; output=%s", got, output)
	}
	if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate != nil {
		t.Fatalf("normalized parallel responses are invalid: %v; output=%s", errValidate, output)
	}
}

func TestNormalizeAntigravityGeminiFunctionResponseRolesDoesNotCrossEmptyContentBoundary(t *testing.T) {
	for _, boundary := range []string{
		`{"role":"user","parts":[]}`,
		`{"role":"user"}`,
		`{"role":"user","parts":null}`,
	} {
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{}}},{"functionCall":{"id":"call-2","name":"read","args":{}}}]},` + boundary + `,{"role":"user","parts":[{"functionResponse":{"id":"call-2","name":"read","response":{"result":"two"}}},{"functionResponse":{"id":"call-1","name":"read","response":{"result":"one"}}}]}]}}`)
		output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
		if got := ojson.GetBytes(output, "request.contents.2.role").String(); got != "model" {
			t.Fatalf("pure functionResponse role = %q, want model; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.2.parts.0.functionResponse.id").String(); got != "call-2" {
			t.Fatalf("response crossed content boundary %s and was reordered: first id=%q; output=%s", boundary, got, output)
		}
		if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate == nil {
			t.Fatalf("responses crossing content boundary %s were accepted: %s", boundary, output)
		}
	}
}

func TestNormalizeAntigravityGeminiFunctionResponseRolesIgnoresNullAndNonObjectToolFields(t *testing.T) {
	t.Run("plain user turn with null functionResponse preserves user role", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello","functionResponse":null}]}]}}`)
		output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
		if got := ojson.GetBytes(output, "request.contents.0.role").String(); got != "user" {
			t.Fatalf("user turn role = %q, want user; output=%s", got, output)
		}
		if !bytes.Equal(output, payload) {
			t.Fatalf("expected payload unchanged, got=%s", output)
		}
	})

	t.Run("intervening user turn with null functionResponse survives replay and pairing validation", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"get_weather","args":{"city":"Tokyo"}}}]},{"role":"user","parts":[{"text":"hello","functionResponse":null}]},{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"get_weather","response":{"temp":20}}}]}]}}`)
		doc := ojson.NewDoc(payload)
		sanitizeAntigravityGeminiRequestSignaturesDoc("gemini-3.6-flash-high", doc)
		if _, _, errReplay := prepareAntigravityGeminiReasoningReplayPayloadDoc(
			context.Background(),
			"gemini-3.6-flash-high",
			cliproxyexecutor.Request{},
			cliproxyexecutor.Options{},
			doc,
		); errReplay != nil {
			t.Fatalf("prepareAntigravityGeminiReasoningReplayPayloadDoc() unexpected error: %v; payload=%s", errReplay, doc.Bytes())
		}
		output := doc.Bytes()
		if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "user" {
			t.Fatalf("intervening user turn role = %q, want user; output=%s", got, output)
		}
		if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate != nil {
			t.Fatalf("ValidateGeminiFunctionCallPairing() error = %v; output=%s", errValidate, output)
		}
	})

	t.Run("null functionCall does not shadow sibling functionResponse or pollute pending calls", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"text":"calling","functionCall":null},{"functionCall":{"id":"call-1","name":"read","args":{}}},{"functionCall":{"id":"call-2","name":"write","args":{}}}]},{"role":"user","parts":[{"functionCall":null,"functionResponse":{"id":"call-2","name":"write","response":{"ok":2}}},{"functionCall":null,"functionResponse":{"id":"call-1","name":"read","response":{"ok":1}}}]}]}}`)
		output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
		if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "model" {
			t.Fatalf("pure functionResponse role = %q, want model; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.0.functionResponse.id").String(); got != "call-1" {
			t.Fatalf("first response id = %q, want call-1; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.1.functionResponse.id").String(); got != "call-2" {
			t.Fatalf("second response id = %q, want call-2; output=%s", got, output)
		}
		if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate != nil {
			t.Fatalf("ValidateGeminiFunctionCallPairing() error = %v; output=%s", errValidate, output)
		}
	})

	t.Run("null functionCall on text part in mixed response turn does not block response reordering", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{}}},{"functionCall":{"id":"call-2","name":"write","args":{}}}]},{"role":"user","parts":[{"text":"note","functionCall":null},{"functionResponse":{"id":"call-2","name":"write","response":{"ok":2}}},{"functionResponse":{"id":"call-1","name":"read","response":{"ok":1}}}]}]}}`)
		output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
		if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "user" {
			t.Fatalf("mixed turn role = %q, want user; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.0.functionResponse.id").String(); got != "call-1" {
			t.Fatalf("first response id = %q, want call-1; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.1.functionResponse.id").String(); got != "call-2" {
			t.Fatalf("second response id = %q, want call-2; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.2.text").String(); got != "note" {
			t.Fatalf("trailing text part = %q, want note; output=%s", got, output)
		}
	})

	t.Run("non-object functionResponse field does not rewrite user role to model", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello","functionResponse":"invalid"}]}]}}`)
		output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
		if got := ojson.GetBytes(output, "request.contents.0.role").String(); got != "user" {
			t.Fatalf("user turn role = %q, want user; output=%s", got, output)
		}
		if !bytes.Equal(output, payload) {
			t.Fatalf("expected payload unchanged, got=%s", output)
		}
	})
}

func TestNormalizeAntigravityGeminiFunctionResponseRolesHandlesSnakeCaseToolParts(t *testing.T) {
	t.Run("snake_case name repair reordering and role normalization pass pairing validation", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"function_call":{"id":"call_1","name":"get_weather","args":{"city":"Tokyo"}}},{"function_call":{"id":"call_2","name":"read_file","args":{"path":"README.md"}}}]},{"role":"user","parts":[{"function_response":{"id":"call_2","name":"","response":{"ok":true}}},{"function_response":{"id":"call_1","name":"unknown","response":{"temp":20}}}]}]}}`)
		doc := ojson.NewDoc(payload)
		sanitizeAntigravityGeminiRequestSignaturesDoc("gemini-3.6-flash-high", doc)
		if _, _, errReplay := prepareAntigravityGeminiReasoningReplayPayloadDoc(
			context.Background(),
			"gemini-3.6-flash-high",
			cliproxyexecutor.Request{},
			cliproxyexecutor.Options{},
			doc,
		); errReplay != nil {
			t.Fatalf("prepareAntigravityGeminiReasoningReplayPayloadDoc() unexpected error: %v; payload=%s", errReplay, doc.Bytes())
		}
		output := doc.Bytes()
		if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "model" {
			t.Fatalf("snake_case function_response role = %q, want model; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.0.function_response.id").String(); got != "call_1" {
			t.Fatalf("first snake_case response id = %q, want call_1; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.0.function_response.name").String(); got != "get_weather" {
			t.Fatalf("first snake_case response name = %q, want get_weather; output=%s", got, output)
		}
		if ojson.GetBytes(output, "request.contents.1.parts.0.functionResponse").Exists() {
			t.Fatalf("repaired snake_case part must not synthesize camelCase functionResponse key: %s", output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.1.function_response.id").String(); got != "call_2" {
			t.Fatalf("second snake_case response id = %q, want call_2; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.1.function_response.name").String(); got != "read_file" {
			t.Fatalf("second snake_case response name = %q, want read_file; output=%s", got, output)
		}
		if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate != nil {
			t.Fatalf("ValidateGeminiFunctionCallPairing() error = %v; output=%s", errValidate, output)
		}
		if again := normalizeAntigravityGeminiFunctionResponseRoles(output); !bytes.Equal(again, output) {
			t.Fatalf("snake_case normalization is not idempotent: again=%s output=%s", again, output)
		}
	})

	t.Run("mixed camelCase and snake_case turns pair and preserve non-response user parts", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"get_weather","args":{}}},{"function_call":{"id":"call_2","name":"read_file","args":{}}}]},{"role":"user","parts":[{"text":"note"},{"functionResponse":{"id":"call_2","name":"unknown","response":{"ok":2}}},{"function_response":{"id":"call_1","name":"unknown","response":{"ok":1}}}]}]}}`)
		output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
		if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "user" {
			t.Fatalf("mixed response+text turn role = %q, want user; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.0.function_response.id").String(); got != "call_1" {
			t.Fatalf("parts[0].function_response.id = %q, want call_1; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.0.function_response.name").String(); got != "get_weather" {
			t.Fatalf("parts[0].function_response.name = %q, want get_weather; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.1.functionResponse.id").String(); got != "call_2" {
			t.Fatalf("parts[1].functionResponse.id = %q, want call_2; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.1.functionResponse.name").String(); got != "read_file" {
			t.Fatalf("parts[1].functionResponse.name = %q, want read_file; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.2.text").String(); got != "note" {
			t.Fatalf("parts[2].text = %q, want note; output=%s", got, output)
		}
		if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate != nil {
			t.Fatalf("ValidateGeminiFunctionCallPairing() error = %v; output=%s", errValidate, output)
		}
	})
}

func TestRepairAntigravityGeminiFunctionResponseNamesHandlesSnakeCaseAndNullShadowing(t *testing.T) {
	payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":null,"function_call":{"id":"call_1","name":"get_weather","args":{}}}]},{"role":"user","parts":[{"functionResponse":null,"function_response":{"id":"call_1","name":"unknown","response":{"ok":true}}}]}]}}`)
	output := repairAntigravityGeminiFunctionResponseNames(payload)
	if got := ojson.GetBytes(output, "request.contents.1.parts.0.function_response.name").String(); got != "get_weather" {
		t.Fatalf("function_response.name = %q, want get_weather; output=%s", got, output)
	}
	if got := ojson.GetBytes(output, "request.contents.1.parts.0.functionResponse"); got.Type != ojson.Null {
		t.Fatalf("functionResponse should remain null, got type=%v raw=%s; output=%s", got.Type, got.Raw, output)
	}
	if again := repairAntigravityGeminiFunctionResponseNames(output); !bytes.Equal(again, output) {
		t.Fatalf("repair is not idempotent: again=%s output=%s", again, output)
	}
}

func TestAntigravityExecutor_GeminiTargetPreservesGeminiThinkingCarrier(t *testing.T) {
	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, []byte{0x01, 0x0c, 0x39, 0xd6, 0xc7, 0x34})
	encoded := protowire.AppendTag(nil, 2, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, inner)
	validSignature := base64.StdEncoding.EncodeToString(encoded)
	payload := []byte(`{"messages":[{"role":"assistant","content":[{"type":"text","text":"answer"},{"type":"thinking","thinking":"","signature":"` + validSignature + `"},{"type":"thinking","thinking":"","signature":"invalid"}]}]}`)

	output, err := validateAntigravityRequestSignatures(context.Background(), "gemini-3.6-flash-high", sdktranslator.FormatClaude, payload)
	if err != nil {
		t.Fatalf("validateAntigravityRequestSignatures() error = %v", err)
	}
	content := ojson.GetBytes(output, "messages.0.content").Array()
	if len(content) != 2 {
		t.Fatalf("content length = %d, want text plus valid Gemini carrier: %s", len(content), output)
	}
	if got := content[1].Get("signature").String(); got != validSignature {
		t.Fatalf("preserved signature = %q, want Gemini carrier", got)
	}
}

func TestAntigravityExecutor_StrictBypassStripsInvalidSignature(t *testing.T) {
	previousCache := cache.SignatureCacheEnabled()
	previousStrict := cache.SignatureBypassStrictMode()
	cache.SetSignatureCacheEnabled(false)
	cache.SetSignatureBypassStrictMode(true)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previousCache)
		cache.SetSignatureBypassStrictMode(previousStrict)
	})

	payload := invalidClaudeThinkingPayload()
	from := sdktranslator.FromString("claude")

	output, err := validateAntigravityRequestSignatures(context.Background(), "claude-sonnet-4-5-thinking", from, payload)
	if err != nil {
		t.Fatalf("strict bypass should strip invalid signatures instead of rejecting request: %v", err)
	}
	parts := ojson.GetBytes(output, "messages.0.content").Array()
	if len(parts) != 1 {
		t.Fatalf("content length = %d, want 1 after invalid thinking strip: %s", len(parts), output)
	}
	if got := parts[0].Get("type").String(); got != "text" {
		t.Fatalf("remaining part type = %q, want text: %s", got, output)
	}
}

func TestAntigravityExecutor_StrictBypassLogsStrippedInvalidSignature(t *testing.T) {
	previousCache := cache.SignatureCacheEnabled()
	previousStrict := cache.SignatureBypassStrictMode()
	cache.SetSignatureCacheEnabled(false)
	cache.SetSignatureBypassStrictMode(true)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previousCache)
		cache.SetSignatureBypassStrictMode(previousStrict)
	})

	hook := newSignatureDebugHook(t)
	rawSignature := testFakeClaudeSignature()
	payload := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "bad", "signature": "` + rawSignature + `"},
					{"type": "text", "text": "hello"}
				]
			}
		]
	}`)
	from := sdktranslator.FromString("claude")

	if _, err := validateAntigravityRequestSignatures(context.Background(), "claude-sonnet-4-5-thinking", from, payload); err != nil {
		t.Fatalf("strict bypass should strip invalid signatures instead of rejecting request: %v", err)
	}

	found := false
	for _, entry := range hook.AllEntries() {
		if entry.Level != log.DebugLevel {
			continue
		}
		if entry.Data["component"] != "signature_sanitizer" ||
			entry.Data["executor"] != "antigravity" ||
			entry.Data["action"] != "drop_thinking_blocks" ||
			entry.Data["stage"] != "strict_bypass" {
			continue
		}
		if entry.Data["count"] != 1 {
			t.Fatalf("debug drop count = %v, want 1", entry.Data["count"])
		}
		found = true
	}
	if !found {
		t.Fatal("expected debug log for stripped Antigravity Claude thinking signature")
	}
	assertSignatureDebugDoesNotLeak(t, hook, rawSignature)
}

func TestClaudeExecutor_LogsSanitizedClaudeUpstreamSignatures(t *testing.T) {
	hook := newSignatureDebugHook(t)
	rawSignature := "skip_thought_signature_validator"
	body := []byte(`{
		"model": "claude-sonnet-4-5",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "bad", "signature": "` + rawSignature + `"},
					{"type": "text", "text": "hello"},
					{"type": "tool_use", "id": "call_123", "name": "get_weather", "input": {}, "signature": "` + rawSignature + `"}
				]
			}
		]
	}`)

	output := sanitizeClaudeMessagesForClaudeUpstreamWithDebug(context.Background(), body, "claude-sonnet-4-5")
	parts := ojson.GetBytes(output, "messages.0.content").Array()
	if len(parts) != 2 {
		t.Fatalf("content length = %d, want 2 after invalid thinking strip: %s", len(parts), output)
	}
	if parts[1].Get("signature").Exists() {
		t.Fatalf("tool_use signature should be removed before Claude upstream: %s", output)
	}

	found := false
	for _, entry := range hook.AllEntries() {
		if entry.Level != log.DebugLevel {
			continue
		}
		if entry.Data["component"] != "signature_sanitizer" ||
			entry.Data["executor"] != "claude" ||
			entry.Data["action"] != "sanitize_claude_messages" {
			continue
		}
		if entry.Data["dropped_blocks"] != 1 {
			t.Fatalf("dropped_blocks = %v, want 1", entry.Data["dropped_blocks"])
		}
		if entry.Data["dropped_signatures"] != 1 {
			t.Fatalf("dropped_signatures = %v, want 1", entry.Data["dropped_signatures"])
		}
		found = true
	}
	if !found {
		t.Fatal("expected debug log for Claude upstream signature sanitization")
	}
	assertSignatureDebugDoesNotLeak(t, hook, rawSignature)
}

func TestAntigravityExecutor_NonStrictBypassSkipsPrecheck(t *testing.T) {
	previousCache := cache.SignatureCacheEnabled()
	previousStrict := cache.SignatureBypassStrictMode()
	cache.SetSignatureCacheEnabled(false)
	cache.SetSignatureBypassStrictMode(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previousCache)
		cache.SetSignatureBypassStrictMode(previousStrict)
	})

	payload := invalidClaudeThinkingPayload()
	from := sdktranslator.FromString("claude")

	_, err := validateAntigravityRequestSignatures(context.Background(), "claude-sonnet-4-5-thinking", from, payload)
	if err != nil {
		t.Fatalf("non-strict bypass should skip precheck, got: %v", err)
	}
}

func TestAntigravityExecutor_CacheModeSkipsPrecheck(t *testing.T) {
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(true)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
	})

	payload := invalidClaudeThinkingPayload()
	from := sdktranslator.FromString("claude")

	_, err := validateAntigravityRequestSignatures(context.Background(), "claude-sonnet-4-5-thinking", from, payload)
	if err != nil {
		t.Fatalf("cache mode should skip precheck, got: %v", err)
	}
}
