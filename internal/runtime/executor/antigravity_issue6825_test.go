package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	_ "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator/builtin"
)

const issue6825FirstRequest = `{"model":"gemini-3-flash","tool_choice":"auto","messages":[{"role":"user","content":"What time is it?"}],"tools":[{"type":"function","function":{"name":"get_time","parameters":{"type":"object","properties":{"tz":{"type":"string"}}}}}]}`

func TestIssue6825StreamToolIndicesAcrossChunks(t *testing.T) {
	original := []byte(issue6825FirstRequest)
	translated := sdktranslator.TranslateRequest(sdktranslator.FormatOpenAI, sdktranslator.FormatAntigravity, "gemini-3-flash", original, true)
	chunks := []string{
		`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_time","args":{"tz":"UTC"}},"thoughtSignature":"` + issue4959GeminiThoughtSignature() + `"}]}}]}}`,
		`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_time","args":{"tz":"America/Santiago"}}},{"functionCall":{"name":"get_time","args":{"tz":"Asia/Tokyo"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`,
	}
	var param any
	var indices []int64
	var arguments []string
	for _, chunk := range chunks {
		for _, out := range sdktranslator.TranslateStream(context.Background(), sdktranslator.FormatAntigravity, sdktranslator.FormatOpenAI, "gemini-3-flash", original, translated, []byte(chunk), &param) {
			for _, call := range ojson.GetBytes(out, "choices.0.delta.tool_calls").Array() {
				indices = append(indices, call.Get("index").Int())
				arguments = append(arguments, call.Get("function.arguments").String())
			}
		}
	}
	if want := []int64{0, 1, 2}; !reflect.DeepEqual(indices, want) {
		t.Errorf("stream tool indices = %v, want %v; clients must not merge distinct calls", indices, want)
	}
	if want := []string{`{"tz":"UTC"}`, `{"tz":"America/Santiago"}`, `{"tz":"Asia/Tokyo"}`}; !reflect.DeepEqual(arguments, want) {
		t.Errorf("tool arguments = %v, want %v", arguments, want)
	}
}

// issue6825Conversation keeps translation, request preparation and replay real;
// only the remote Antigravity service is replaced with a local HTTP endpoint.
type issue6825Conversation struct {
	t        *testing.T
	executor *AntigravityExecutor
	auth     *cliproxyauth.Auth
	requests chan issue6825UpstreamRequest
}

type issue6825UpstreamRequest struct {
	body []byte
	path string
}

func newIssue6825Conversation(t *testing.T, responses ...string) *issue6825Conversation {
	t.Helper()
	cache.ClearAntigravityReasoningReplayCache()
	t.Cleanup(cache.ClearAntigravityReasoningReplayCache)
	// Each fake upstream issues the same protocol fixtures under a different test credential.
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)
	requests := make(chan issue6825UpstreamRequest, 8)
	responseIndex := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read upstream request: %v", errRead)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		requests <- issue6825UpstreamRequest{body: body, path: r.URL.Path}
		response := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}}`
		if responseIndex < len(responses) {
			response = responses[responseIndex]
		}
		responseIndex++
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: %s\n\n", response)
		} else {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, response)
		}
	}))
	t.Cleanup(server.Close)
	auth := testAntigravityAuth(server.URL)
	auth.ID = "issue-6825-" + t.Name()
	auth.Metadata["project_id"] = "test-project"
	return &issue6825Conversation{t: t, executor: NewAntigravityExecutor(&config.Config{}), auth: auth, requests: requests}
}

func issue6825ToolResponse(signature, prefix string) string {
	return `{"response":{"candidates":[{"index":0,"content":{"role":"model","parts":[` + prefix + `{"functionCall":{"name":"get_time","args":{"tz":"UTC"}},"thoughtSignature":"` + signature + `"}]},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"thoughtsTokenCount":2,"totalTokenCount":17}}}`
}

func (c *issue6825Conversation) callWithContext(ctx context.Context, payload []byte, opts cliproxyexecutor.Options, enrich bool, reqMetadata map[string]any) ([]byte, issue6825UpstreamRequest) {
	c.t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	opts.SourceFormat = sdktranslator.FormatOpenAI
	req := cliproxyexecutor.Request{Model: "gemini-3-flash", Payload: payload, Metadata: reqMetadata}
	if enrich {
		req, opts = session.Enrich(req, opts)
	}
	if !opts.Stream {
		response, errExecute := c.executor.Execute(ctx, c.auth, req, opts)
		if errExecute != nil {
			c.t.Fatalf("Execute: %v", errExecute)
		}
		message := ojson.GetBytes(response.Payload, "choices.0.message")
		if !message.Exists() {
			c.t.Fatalf("missing OpenAI assistant message: %s", response.Payload)
		}
		return []byte(message.Raw), <-c.requests
	}
	response, errExecute := c.executor.ExecuteStream(ctx, c.auth, req, opts)
	if errExecute != nil {
		c.t.Fatalf("ExecuteStream: %v", errExecute)
	}
	message := []byte(`{"role":"assistant"}`)
	var calls []map[string]any
	var content, reasoning string
	for chunk := range response.Chunks {
		if chunk.Err != nil {
			c.t.Fatalf("stream: %v", chunk.Err)
		}
		for _, line := range bytes.Split(chunk.Payload, []byte("\n")) {
			line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
			delta := ojson.GetBytes(line, "choices.0.delta")
			content += delta.Get("content").String()
			reasoning += delta.Get("reasoning_content").String()
			for _, call := range delta.Get("tool_calls").Array() {
				index := int(call.Get("index").Int())
				if index != len(calls) {
					c.t.Fatalf("unexpected new tool index %d, want %d", index, len(calls))
				}
				calls = append(calls, map[string]any{"id": call.Get("id").String(), "type": "function", "function": map[string]string{"name": call.Get("function.name").String(), "arguments": call.Get("function.arguments").String()}})
			}
		}
	}
	msgDoc := ojson.NewDoc(message)
	if len(calls) > 0 {
		_ = msgDoc.Set("tool_calls", calls)
	}
	if content != "" {
		_ = msgDoc.Set("content", content)
	}
	if reasoning != "" {
		_ = msgDoc.Set("reasoning_content", reasoning)
	}
	message = msgDoc.Bytes()
	return message, <-c.requests
}

func (c *issue6825Conversation) call(payload []byte, opts cliproxyexecutor.Options, enrich bool, reqMetadata map[string]any) ([]byte, issue6825UpstreamRequest) {
	return c.callWithContext(context.Background(), payload, opts, enrich, reqMetadata)
}

func issue6825Followup(t *testing.T, assistant []byte) []byte {
	t.Helper()
	calls := ojson.GetBytes(assistant, "tool_calls").Array()
	if len(calls) == 0 {
		t.Fatalf("first round returned no tool calls: %s", assistant)
	}
	outDoc := ojson.NewDoc([]byte(issue6825FirstRequest))
	if errSet := outDoc.SetRawBytes("messages.-1", assistant); errSet != nil {
		t.Fatal(errSet)
	}
	for _, call := range calls {
		if call.Get("id").String() == "" || call.Get("function.name").String() != "get_time" || call.Get("function.arguments").String() != `{"tz":"UTC"}` {
			t.Fatalf("invalid client-visible tool call: %s", call.Raw)
		}
		if errSet := outDoc.Set("messages.-1", map[string]string{"role": "tool", "tool_call_id": call.Get("id").String(), "content": "12:00 UTC"}); errSet != nil {
			t.Fatal(errSet)
		}
	}
	return outDoc.Bytes()
}

func issue6825FirstToolSignature(t *testing.T, request []byte) string {
	t.Helper()
	for _, content := range ojson.GetBytes(request, "request.contents").Array() {
		for _, part := range content.Get("parts").Array() {
			if part.Get("functionCall.name").String() == "get_time" {
				return part.Get("thoughtSignature").String()
			}
		}
	}
	t.Fatalf("missing historical functionCall: %s", request)
	return ""
}
