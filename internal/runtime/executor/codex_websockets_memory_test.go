package executor

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

func TestCodexWebsocketSessionTerminalResponseIDsCap(t *testing.T) {
	sess := &codexWebsocketSession{}
	conn := &websocket.Conn{}
	sess.resetTerminalError(conn)

	const total = codexWebsocketMaxTerminalResponseIDs + 44
	sess.activeMu.Lock()
	for i := 0; i < total; i++ {
		sess.recordTerminalResponseIDLocked(fmt.Sprintf("resp-%d", i))
	}
	// Re-recording an existing ID must not inflate the order slice or evict live entries.
	sess.recordTerminalResponseIDLocked(fmt.Sprintf("resp-%d", total-1))
	mapLen := len(sess.terminalResponseIDs)
	orderLen := len(sess.terminalResponseOrder)
	sess.activeMu.Unlock()

	if mapLen != codexWebsocketMaxTerminalResponseIDs {
		t.Fatalf("terminalResponseIDs len = %d, want %d", mapLen, codexWebsocketMaxTerminalResponseIDs)
	}
	if orderLen != codexWebsocketMaxTerminalResponseIDs {
		t.Fatalf("terminalResponseOrder len = %d, want %d", orderLen, codexWebsocketMaxTerminalResponseIDs)
	}

	sess.activeMu.Lock()
	for i := 0; i < 44; i++ {
		if _, ok := sess.terminalResponseIDs[fmt.Sprintf("resp-%d", i)]; ok {
			sess.activeMu.Unlock()
			t.Fatalf("expected oldest response id resp-%d to be evicted", i)
		}
	}
	for i := 44; i < total; i++ {
		if _, ok := sess.terminalResponseIDs[fmt.Sprintf("resp-%d", i)]; !ok {
			sess.activeMu.Unlock()
			t.Fatalf("expected recent response id resp-%d to be retained", i)
		}
	}
	sess.activeMu.Unlock()

	newestID := fmt.Sprintf("resp-%d", total-1)
	sess.rememberEffort([]byte(`{"response":{"id":"`+newestID+`"}}`), "high")
	if got := sess.parentEffort(newestID); got != "high" {
		t.Fatalf("parentEffort(%q) = %q, want %q", newestID, got, "high")
	}

	// Resetting onto a new connection must clear both map and eviction order slice.
	nextConn := &websocket.Conn{}
	sess.resetTerminalError(nextConn)
	sess.activeMu.Lock()
	afterMapLen := len(sess.terminalResponseIDs)
	afterOrderLen := len(sess.terminalResponseOrder)
	sess.activeMu.Unlock()
	if afterMapLen != 0 || afterOrderLen != 0 {
		t.Fatalf("after resetTerminalError: map=%d order=%d, want 0/0", afterMapLen, afterOrderLen)
	}
}

func TestCompressCodexRequestDocZstdPool(t *testing.T) {
	if got := compressCodexRequestDocZstd(nil, 100); got != nil {
		t.Fatalf("nil doc compressed to %d bytes, want nil", len(got))
	}
	tiny := ojson.NewDocString(`{"a":1}`)
	if got := compressCodexRequestDocZstd(tiny, tiny.Len()); got != nil {
		t.Fatalf("incompressible tiny doc returned %d bytes, want nil", len(got))
	}

	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatalf("zstd.NewReader: %v", err)
	}
	defer dec.Close()

	// Sequential reuse verifies no frame or buffer state leaks across pooled calls.
	for i := 0; i < 16; i++ {
		text := strings.Repeat(fmt.Sprintf("chunk-%02d-payload-", i), 256)
		doc := ojson.NewDocString(`{"model":"gpt-5.4","input":[{"role":"user","content":""}]}`)
		if errSet := doc.Set("input.0.content", text); errSet != nil {
			t.Fatalf("doc.Set: %v", errSet)
		}
		plain := doc.Bytes()
		compressed := compressCodexRequestDocZstd(doc, len(plain))
		if len(compressed) == 0 {
			t.Fatalf("iter %d: expected compressed bytes", i)
		}
		if len(compressed) >= len(plain) {
			t.Fatalf("iter %d: compressed len %d >= plain len %d", i, len(compressed), len(plain))
		}
		decoded, errDecode := dec.DecodeAll(compressed, nil)
		if errDecode != nil {
			t.Fatalf("iter %d: zstd decode failed: %v", i, errDecode)
		}
		if !bytes.Equal(decoded, plain) {
			t.Fatalf("iter %d: decoded payload mismatch", i)
		}
	}

	// Concurrent reuse verifies sync.Pool isolation across goroutines.
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			localDec, errDec := zstd.NewReader(nil)
			if errDec != nil {
				errCh <- errDec
				return
			}
			defer localDec.Close()
			for i := 0; i < 12; i++ {
				text := strings.Repeat(fmt.Sprintf("w%d-i%d-content-", worker, i), 128)
				doc := ojson.NewDocString(`{"model":"gpt-5.4","input":[{"role":"user","content":""}]}`)
				if errSet := doc.Set("input.0.content", text); errSet != nil {
					errCh <- errSet
					return
				}
				plain := doc.Bytes()
				compressed := compressCodexRequestDocZstd(doc, len(plain))
				if len(compressed) == 0 {
					errCh <- fmt.Errorf("worker %d iter %d: expected compressed output", worker, i)
					return
				}
				decoded, errDecode := localDec.DecodeAll(compressed, nil)
				if errDecode != nil {
					errCh <- fmt.Errorf("worker %d iter %d: decode error: %w", worker, i, errDecode)
					return
				}
				if !bytes.Equal(decoded, plain) {
					errCh <- fmt.Errorf("worker %d iter %d: round-trip mismatch", worker, i)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for errWorker := range errCh {
		t.Fatal(errWorker)
	}
}

func TestCodexWebsocketPreparedCompactForDuplexAfterWrite(t *testing.T) {
	largeText := strings.Repeat("a", 256<<10)
	clientDoc := ojson.NewDocString(`{
		"model": "gpt-5.4",
		"instructions": "be helpful",
		"service_tier": "priority",
		"previous_response_id": "resp_prev",
		"reasoning": {"effort": "high"},
		"tools": [{"type": "image_generation", "model": "gpt-image-1.5", "size": "1024x1024", "quality": "high"}],
		"input": [
			{"type": "message", "role": "user", "content": ""},
			{"type": "configuration_update", "reasoning": {"effort": "medium"}}
		]
	}`)
	if errSet := clientDoc.Set("input.0.content", largeText); errSet != nil {
		t.Fatalf("clientDoc.Set: %v", errSet)
	}
	origPayload := []byte(`{"event_id":"evt-123","model":"gpt-5.4","input":"` + largeText + `"}`)

	p := &codexWebsocketPrepared{
		originalPayload: origPayload,
		clientBody:      clientDoc.Bytes(),
		wsHeaders:       http.Header{"Authorization": []string{"Bearer secret"}},
	}
	p.compactForDuplexAfterWrite()

	if p.originalPayload != nil {
		t.Fatal("expected originalPayload to be cleared")
	}
	if p.wsHeaders != nil {
		t.Fatal("expected wsHeaders to be cleared")
	}
	if got := p.turnEventID(); got != "evt-123" {
		t.Fatalf("turnEventID = %q, want evt-123", got)
	}
	if len(p.clientBody) >= 2048 {
		t.Fatalf("compacted clientBody len = %d, expected < 2048", len(p.clientBody))
	}
	if !p.hasImageMetadata || p.imageModel != "gpt-image-1.5" || p.imageDetails == nil {
		t.Fatalf("image metadata not preserved: has=%v model=%q details=%+v", p.hasImageMetadata, p.imageModel, p.imageDetails)
	}
	if got := ojson.GetBytesNoCopy(p.clientBody, "reasoning.effort").String(); got != "high" {
		t.Fatalf("reasoning.effort = %q, want high", got)
	}
	if got := ojson.GetBytesNoCopy(p.clientBody, "service_tier").String(); got != "priority" {
		t.Fatalf("service_tier = %q, want priority", got)
	}
	if got := ojson.GetBytesNoCopy(p.clientBody, "previous_response_id").String(); got != "resp_prev" {
		t.Fatalf("previous_response_id = %q, want resp_prev", got)
	}
	if effort, updated := thinking.ExtractCodexUsageEffort(p.clientBody); !updated || effort != "medium" {
		t.Fatalf("ExtractCodexUsageEffort = (%q, %v), want (medium, true)", effort, updated)
	}
}
