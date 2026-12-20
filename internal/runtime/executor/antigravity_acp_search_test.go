package executor

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// Captured against a local Gemini stub with API-key agy 1.6.1.
const sampleACPSearch = `{"contents":[{"parts":[{"text":"example weather site:example.org"}],"role":"user"}],"generationConfig":{},"systemInstruction":{"parts":[{"text":"You are a search engine bot. You will be given a query from a user. Your task is to search the web for relevant information that will help the user. You MUST perform a web search. Do not respond or interact with the user, please respond as if they typed the query into a search bar."}],"role":"user"},"tools":[{"googleSearch":{}}]}`

func TestAntigravityACPSearch(t *testing.T) {
	for _, tc := range []struct {
		name, model, parent string
		stream              bool
	}{
		{"gateway", "gemini-4-carbon-low", "gemini-helium-low", true},
		{"flash-lite", "gemini-3.5-flash-lite", "gemini-helium-high", true},
		{"fallback", "gemini-3.1-flash-lite", "gemini-helium", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model, stream := tc.model, tc.stream
			const call = `{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"search_web","args":{"query":"example weather","domain":"example.org"}}}]},"finishReason":"STOP"}]}}`
			requests := make(chan ojson.Result, 8)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				root := ojson.ParseBytes(b)
				requests <- root
				if root.Get("requestType").String() == "web_search" {
					if r.URL.Path != antigravityGeneratePath {
						t.Errorf("search path = %s", r.URL.Path)
					}
					_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"sunny"}]},"groundingMetadata":{"groundingChunks":[{"web":{"uri":"https://example.org"}}]},"finishReason":"STOP"}]}}`)
				} else if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+call+"\n\n")
				} else {
					_, _ = io.WriteString(w, call)
				}
			}))
			defer srv.Close()
			auth := testAntigravityACPAuth(srv.URL)
			auth.ID = t.Name()
			seedAntigravityImageCatalog(t, auth)
			cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-3.5-flash-lite", Protocol: "antigravity"}},
				Params: map[string]any{"generationConfig.candidateCount": 2, "generationConfig.maxOutputTokens": 123},
			}}}}
			exec := NewAntigravityExecutor(cfg)
			search := func(worker, payload string) (cliproxyexecutor.Response, error) {
				req := cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}
				return exec.Execute(t.Context(), auth, req, acpImageOptions(worker, model, req.Payload, false))
			}
			worker := t.Name()
			if _, err := search(worker, sampleACPSearch); err == nil {
				t.Fatal("accepted unsolicited search")
			}
			main := ojson.NewDoc(sampleACPMainPayload("linux", acpImageParentConv, "search weather"))
			_ = main.SetRaw("tools", `[{"functionDeclarations":[{"name":"search_web","parametersJsonSchema":{"type":"object","properties":{"query":{"type":"string"}}}}]}]`)
			req := cliproxyexecutor.Request{Model: tc.parent, Payload: main.Bytes()}
			opts := acpImageOptions(worker, req.Model, req.Payload, stream)
			if stream {
				result, err := exec.ExecuteStream(t.Context(), auth, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				drainStream(t, result)
			} else if _, err := exec.Execute(t.Context(), auth, req, opts); err != nil {
				t.Fatal(err)
			}
			if len(requests) != 1 {
				t.Fatal("expected one parent request")
			}
			parent := <-requests
			if _, err := search("other", sampleACPSearch); err == nil {
				t.Fatal("accepted different caller")
			}
			for _, bad := range []string{
				strings.Replace(sampleACPSearch, "example weather", "another query", 1),
				strings.Replace(sampleACPSearch, "search engine bot", "different bot", 1),
				strings.Replace(sampleACPSearch, `"googleSearch":{}`, `"googleSearch":{},"urlContext":{}`, 1),
				strings.Replace(sampleACPSearch, `"generationConfig":{}`, `"generationConfig":{},"generationConfig":{}`, 1),
			} {
				if _, err := search(worker, bad); err == nil {
					t.Fatalf("accepted modified search %s", bad)
				}
			}
			resp, err := search(worker, sampleACPSearch)
			if err != nil {
				t.Fatalf("search: %v, parent: %s", err, parent.Raw)
			}
			if len(requests) != 1 {
				t.Fatal("expected one search request")
			}
			got := <-requests
			if got.Get("requestType").String() != "web_search" || !strings.HasPrefix(got.Get("requestId").String(), "web_search/") ||
				got.Get("model").String() != "gemini-3.5-flash-lite" ||
				!got.Get("request.tools.0.googleSearch").IsObject() ||
				got.Get("request.sessionId").String() != parent.Get("request.sessionId").String() ||
				got.Get("request.generationConfig.candidateCount").Int() != 2 ||
				got.Get("request.generationConfig.maxOutputTokens").Int() != 123 ||
				got.Get("request.generationConfig.thinkingConfig").Exists() {
				t.Fatalf("search envelope = %s", got.Raw)
			}
			if ojson.GetBytes(resp.Payload, "candidates.0.groundingMetadata.groundingChunks.0.web.uri").String() != "https://example.org" {
				t.Fatalf("lost grounding: %s", resp.Payload)
			}
			if _, err := search(worker, sampleACPSearch); err == nil || len(requests) != 0 {
				t.Fatal("unexpected extra upstream request")
			}
		})
	}
}

func TestAntigravityACPSearchRejectedOnStreamAndCountTokens(t *testing.T) {
	const call = `{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"search_web","args":{"query":"example weather","domain":"example.org"}}}]},"finishReason":"STOP"}]}}`
	upstreamHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		b, _ := io.ReadAll(r.Body)
		if ojson.GetBytes(b, "requestType").String() == "web_search" {
			_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"sunny"}]},"finishReason":"STOP"}]}}`)
			return
		}
		_, _ = io.WriteString(w, call)
	}))
	defer srv.Close()

	auth := testAntigravityACPAuth(srv.URL)
	auth.ID = t.Name()
	seedAntigravityImageCatalog(t, auth)
	exec := NewAntigravityExecutor(&config.Config{})
	worker := t.Name()

	main := ojson.NewDoc(sampleACPMainPayload("linux", acpImageParentConv, "search weather"))
	_ = main.SetRaw("tools", `[{"functionDeclarations":[{"name":"search_web","parametersJsonSchema":{"type":"object","properties":{"query":{"type":"string"}}}}]}]`)
	mainReq := cliproxyexecutor.Request{Model: "gemini-helium-low", Payload: main.Bytes()}
	if _, err := exec.Execute(t.Context(), auth, mainReq, acpImageOptions(worker, mainReq.Model, mainReq.Payload, false)); err != nil {
		t.Fatalf("parent Execute: %v", err)
	}

	searchReq := cliproxyexecutor.Request{Model: "gemini-3.5-flash-lite", Payload: []byte(sampleACPSearch)}
	if _, err := exec.ExecuteStream(t.Context(), auth, searchReq, acpImageOptions(worker, searchReq.Model, searchReq.Payload, true)); err == nil || !strings.Contains(err.Error(), "ACP search requires generateContent") {
		t.Fatalf("ExecuteStream(search) error = %v, want ACP search requires generateContent", err)
	}
	if _, err := exec.CountTokens(t.Context(), auth, searchReq, acpImageOptions(worker, searchReq.Model, searchReq.Payload, false)); err == nil || !strings.Contains(err.Error(), "ACP search requires generateContent") {
		t.Fatalf("CountTokens(search) error = %v, want ACP search requires generateContent", err)
	}
	if upstreamHits != 1 {
		t.Fatalf("upstreamHits after rejected stream/countTokens = %d, want 1", upstreamHits)
	}

	// Rejected stream and countTokens calls must not consume the pending search grant.
	if _, err := exec.Execute(t.Context(), auth, searchReq, acpImageOptions(worker, searchReq.Model, searchReq.Payload, false)); err != nil {
		t.Fatalf("Execute(search) after rejected stream/countTokens: %v", err)
	}
	if upstreamHits != 2 {
		t.Fatalf("upstreamHits after unary search = %d, want 2", upstreamHits)
	}
}
