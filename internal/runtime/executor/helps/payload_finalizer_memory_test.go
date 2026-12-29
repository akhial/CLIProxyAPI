package helps

import (
	"bytes"
	"context"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestNewPayloadFinalizerDoesNotCaptureOptsOriginalRequest(t *testing.T) {
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{
					Name:         "gemini-2.5-pro",
					Protocol:     "antigravity",
					FromProtocol: "claude",
				}},
				Params: map[string]any{"generationConfig.temperature": 0.4},
			}},
		},
	}

	collected := make(chan struct{})
	buildFinalizer := func() PayloadFinalizer {
		largeOriginal := make([]byte, 2<<20)
		copy(largeOriginal, `{"model":"gemini-2.5-pro"}`)
		runtime.AddCleanup(&largeOriginal[0], func(ch chan struct{}) {
			close(ch)
		}, collected)

		req := cliproxyexecutor.Request{Model: "gemini-2.5-pro"}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: largeOriginal,
			Headers:         http.Header{"User-Agent": {"claude-cli/1.0"}},
		}
		return NewPayloadFinalizer(cfg, "antigravity", "gemini-2.5-pro", "antigravity", "request", nil, req, opts)
	}

	fn := buildFinalizer()
	if fn == nil {
		t.Fatal("expected non-nil finalizer")
	}

	// Trigger GC while fn is still alive and verify opts.OriginalRequest is collected.
	freed := false
	for range 12 {
		runtime.GC()
		runtime.Gosched()
		select {
		case <-collected:
			freed = true
		default:
		}
		if freed {
			break
		}
	}
	if !freed {
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		runtime.GC()
		select {
		case <-collected:
			freed = true
		case <-timer.C:
		}
	}
	if !freed {
		t.Fatal("opts.OriginalRequest was still retained by PayloadFinalizer closure after GC")
	}

	// Verify fn still uses the hoisted sourceFormat after opts.OriginalRequest was freed.
	doc := ojson.NewDocString(`{"request":{"model":"gemini-2.5-pro","generationConfig":{}}}`)
	ctx := WithPayloadFinalizer(context.Background(), fn)
	FinalizePayloadDoc(ctx, doc)
	runtime.KeepAlive(fn)

	if got := doc.Get("request.generationConfig.temperature").Float(); got != 0.4 {
		t.Fatalf("request.generationConfig.temperature = %v, want 0.4 (doc=%s)", got, doc.String())
	}
}

func TestNewPayloadFinalizerDefaultRulesPreserveOriginalSnapshotAndHandleEmptyOriginal(t *testing.T) {
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Default: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gpt-5.4", FromProtocol: "openai-response"}},
				Params: map[string]any{"temperature": 0.3, "top_p": 0.8},
			}},
		},
	}
	req := cliproxyexecutor.Request{Model: "gpt-5.4"}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}

	t.Run("non_empty_original_snapshot_isolated", func(t *testing.T) {
		original := []byte(`{"model":"gpt-5.4","temperature":0.9}`)
		fn := NewPayloadFinalizer(cfg, "codex", "gpt-5.4", "codex", "", original, req, opts)
		copy(original, `{"model":"gpt-5.4","unrelated_k":0.9}`)

		doc := ojson.NewDocString(`{"model":"gpt-5.4"}`)
		fn.FinalizeDoc(doc)
		if doc.Get("temperature").Exists() {
			t.Fatalf("expected temperature from original snapshot to suppress default, got %s", doc.String())
		}
		if got := doc.Get("top_p").Float(); got != 0.8 {
			t.Fatalf("top_p = %v, want 0.8", got)
		}
	})

	t.Run("empty_original_applies_defaults", func(t *testing.T) {
		fn := NewPayloadFinalizer(cfg, "codex", "gpt-5.4", "codex", "", nil, req, opts)
		doc := ojson.NewDocString(`{"model":"gpt-5.4"}`)
		fn.FinalizeDoc(doc)
		if got := doc.Get("temperature").Float(); got != 0.3 {
			t.Fatalf("temperature = %v, want 0.3", got)
		}
		if got := doc.Get("top_p").Float(); got != 0.8 {
			t.Fatalf("top_p = %v, want 0.8", got)
		}
	})
}

func TestPayloadReplacePlainAndSubtreePathsAvoidFullDocFlatten(t *testing.T) {
	prefix := []byte(`{"request":{"systemInstruction":{"parts":[{"text":"hello hero"}]},"generationConfig":{"temperature":0.5},"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"audio/mp3","data":"`)
	suffix := []byte(`"}}]}]}}`)
	body := make([]byte, 0, len(prefix)+(4<<20)+len(suffix))
	body = append(body, prefix...)
	body = append(body, bytes.Repeat([]byte("A"), 4<<20)...)
	body = append(body, suffix...)

	cases := []struct {
		name  string
		paths []string
	}{
		{
			name:  "plain_concrete_paths",
			paths: []string{"systemInstruction.parts.0.text", "systemInstruction.parts.0.text"},
		},
		{
			name:  "subtree_query_path",
			paths: []string{"systemInstruction.parts.#.text"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule := &config.PayloadReplaceRule{
				Target:       config.PayloadReplaceTarget{Paths: tc.paths},
				Replacements: []config.PayloadReplacement{{"hero": "friend"}},
			}

			// Mutate an unrelated field first so doc has pending patches that would
			// trigger a full 4 MiB flat() if doc.Get("@this") were called.
			doc := ojson.NewDoc(body)
			if errSet := doc.Set("request.generationConfig.temperature", 0.7); errSet != nil {
				t.Fatalf("doc.Set failed: %v", errSet)
			}
			var writes []string
			mutated := replacePayloadTextDoc(doc, "antigravity", "request", rule, 0, func(p string) {
				writes = append(writes, p)
			})
			if !mutated {
				t.Fatal("expected replacePayloadTextDoc to mutate matching text")
			}
			if got := doc.Get("request.systemInstruction.parts.0.text").String(); got != "hello friend" {
				t.Fatalf("replaced text = %q, want %q", got, "hello friend")
			}
			if len(writes) != 1 || writes[0] != "request.systemInstruction.parts.0.text" {
				t.Fatalf("writes = %v, want [request.systemInstruction.parts.0.text]", writes)
			}

			res := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					d := ojson.NewDoc(body)
					_ = d.Set("request.generationConfig.temperature", 0.7)
					_ = replacePayloadTextDoc(d, "antigravity", "request", rule, 0, func(string) {})
				}
			})
			if res.AllocedBytesPerOp() >= 1<<20 {
				t.Fatalf("replacePayloadTextDoc allocated %d B/op on 4 MiB payload (triggered full-doc flatten), want < 1 MiB", res.AllocedBytesPerOp())
			}
		})
	}
}
