package executor

import (
	"bytes"
	"container/list"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
)

func TestAntigravityReplayContextFingerprintsLargeInlineDataMatchesLegacyWithLowAllocs(t *testing.T) {
	const audioSize = 2 << 20
	audio := strings.Repeat("QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVphYmNkZWZnaGlqa2xtbm9wcXJzdHV2d3h5ejAxMjM0NTY3ODkrLw==", audioSize/88+1)[:audioSize]

	cases := []struct {
		name    string
		payload []byte
	}{
		{
			name: "top_level_inlineData",
			payload: []byte(`{"request":{"systemInstruction":{"parts":[{"text":"listen carefully"}]},"contents":[` +
				`{"role":"user","parts":[{"inlineData":{"mimeType":"audio/mp3","data":"` + audio + `"}},{"text":"transcribe"}]},` +
				`{"role":"model","parts":[{"thought":true,"text":"thinking","thoughtSignature":"sig-1"},{"functionCall":{"id":"call-1","name":"lookup","args":{"b":2,"a":1}},"extra_content":{"google":{"thought_signature":"sig-2"}}}]},` +
				`{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"lookup","response":{"ok":true}}}]}` +
				`]}}`),
		},
		{
			name: "nested_functionResponse_inlineData",
			payload: []byte(`{"request":{"contents":[` +
				`{"role":"user","parts":[{"text":"read audio"}]},` +
				`{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read_file","args":{"path":"clip.mp3"}},"thoughtSignature":"sig-call"}]},` +
				`{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"read_file","parts":[{"inlineData":{"mimeType":"audio/mp3","data":"` + audio + `"}}],"response":{"result":"ok"}}}]}` +
				`]}}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			index := newAntigravityReplayRequestIndex(tc.payload)
			for i := 0; i <= len(index.contents); i++ {
				got := index.contextFingerprint(i)
				want := legacyAntigravityReplayContextFingerprint(tc.payload, i)
				if got != want {
					t.Fatalf("contextFingerprint(%d) = %q, want %q", i, got, want)
				}
			}

			// Measure allocations for computing all prefix fingerprints over the 2 MiB audio payload.
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			freshIndex := newAntigravityReplayRequestIndex(tc.payload)
			hash1 := freshIndex.contextFingerprint(len(freshIndex.contents))
			runtime.ReadMemStats(&after)

			if hash1 == "" {
				t.Fatal("expected non-empty context fingerprint")
			}
			// Recomputing must be deterministic.
			hash2 := newAntigravityReplayRequestIndex(tc.payload).contextFingerprint(len(freshIndex.contents))
			if hash1 != hash2 {
				t.Fatalf("non-deterministic fingerprint: %q vs %q", hash1, hash2)
			}

			// Streaming directly into SHA-256 must not copy or unmarshal the 2 MiB base64 body.
			const maxAllowedAllocs = audioSize / 4
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAllowedAllocs {
				t.Fatalf("contextFingerprint allocated %d bytes for a %d-byte inlineData payload, want <= %d",
					allocated, audioSize, maxAllowedAllocs)
			}
		})
	}
}

func stringAliasesSlice(s string, buf []byte) bool {
	if len(s) == 0 || len(buf) == 0 {
		return false
	}
	sPtr := uintptr(unsafe.Pointer(unsafe.StringData(s)))
	bStart := uintptr(unsafe.Pointer(unsafe.SliceData(buf)))
	bEnd := bStart + uintptr(len(buf))
	return sPtr >= bStart && sPtr < bEnd
}

func bytesAliasSlice(b, buf []byte) bool {
	if len(b) == 0 || len(buf) == 0 {
		return false
	}
	ptr := uintptr(unsafe.Pointer(unsafe.SliceData(b)))
	bStart := uintptr(unsafe.Pointer(unsafe.SliceData(buf)))
	bEnd := bStart + uintptr(len(buf))
	return ptr >= bStart && ptr < bEnd
}

func TestAntigravityReasoningReplayAccumulatorDoesNotPinRequestPayload(t *testing.T) {
	const audioSize = 2 << 20
	payload := []byte(`{"request":{"systemInstruction":{"parts":[{"text":"sys"}]},"contents":[` +
		`{"role":"user","parts":[{"inlineData":{"mimeType":"audio/mp3","data":"` + strings.Repeat("A", audioSize) + `"}}]},` +
		`{"role":"model","parts":[{"text":"step","thoughtSignature":"sig-valid-1234567890"},{"functionCall":{"id":"call-1","name":"read_file","args":{"path":"clip.mp3"}},"thoughtSignature":"sig-call-1234567890"}]},` +
		`{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"read_file","response":{"result":"ok"}}}]}` +
		`]}}`)

	// Construct scope strings that initially alias payload to verify the constructor detaches them.
	aliasedModel := unsafe.String(unsafe.SliceData(payload[2:9]), 7)
	aliasedSession := unsafe.String(unsafe.SliceData(payload[10:20]), 10)
	scope := antigravityReasoningReplayScope{
		modelName:                   aliasedModel,
		sessionKey:                  aliasedSession,
		recordCompactionContextHash: true,
	}

	acc := newAntigravityReasoningReplayAccumulator(scope, payload)
	if acc == nil {
		t.Fatal("newAntigravityReasoningReplayAccumulator returned nil")
	}

	if stringAliasesSlice(acc.scope.modelName, payload) {
		t.Fatal("accumulator.scope.modelName aliases requestPayload")
	}
	if stringAliasesSlice(acc.scope.sessionKey, payload) {
		t.Fatal("accumulator.scope.sessionKey aliases requestPayload")
	}
	if stringAliasesSlice(acc.responseContextHash, payload) {
		t.Fatal("accumulator.responseContextHash aliases requestPayload")
	}
	if stringAliasesSlice(acc.responseCompactionContextHash, payload) {
		t.Fatal("accumulator.responseCompactionContextHash aliases requestPayload")
	}
	for i, item := range acc.items {
		if bytesAliasSlice(item, payload) {
			t.Fatalf("accumulator.items[%d] aliases requestPayload", i)
		}
	}
	for sig := range acc.seenSignatures {
		if stringAliasesSlice(sig, payload) {
			t.Fatalf("accumulator.seenSignatures key aliases requestPayload")
		}
	}

	expectedContextHash := acc.responseContextHash
	expectedCompactionHash := acc.responseCompactionContextHash
	expectedItemCount := len(acc.items)

	// Poisoning the original payload buffer must have zero effect on the accumulator.
	for i := range payload {
		payload[i] = 'X'
	}
	if acc.responseContextHash != expectedContextHash || acc.responseCompactionContextHash != expectedCompactionHash {
		t.Fatal("mutating requestPayload corrupted accumulator hashes")
	}
	if len(acc.items) != expectedItemCount || expectedItemCount == 0 {
		t.Fatalf("unexpected accumulator items count: got=%d want=%d", len(acc.items), expectedItemCount)
	}
}

func resetPendingContinuationReplaysForTest(t *testing.T, start time.Time, maxBytes int) *time.Time {
	t.Helper()
	prevNow := antigravityPendingContinuationReplayNow
	prevMax := antigravityPendingContinuationReplayMaxBytes
	clock := start
	antigravityPendingContinuationReplayNow = func() time.Time { return clock }
	antigravityPendingContinuationReplayMaxBytes = maxBytes

	antigravityPendingContinuationReplays.Lock()
	antigravityPendingContinuationReplays.entries = make(map[string]*list.Element)
	antigravityPendingContinuationReplays.order = list.New()
	antigravityPendingContinuationReplays.totalBytes = 0
	antigravityPendingContinuationReplays.Unlock()

	t.Cleanup(func() {
		antigravityPendingContinuationReplayNow = prevNow
		antigravityPendingContinuationReplayMaxBytes = prevMax
		antigravityPendingContinuationReplays.Lock()
		antigravityPendingContinuationReplays.entries = make(map[string]*list.Element)
		antigravityPendingContinuationReplays.order = list.New()
		antigravityPendingContinuationReplays.totalBytes = 0
		antigravityPendingContinuationReplays.Unlock()
	})
	return &clock
}

func makePendingContinuationTestAccumulator(session string, itemPayloadSize int) *antigravityReasoningReplayAccumulator {
	item := []byte(`{"type":"thought_signature","contentIndex":1,"partIndex":0,"thoughtSignature":"` + strings.Repeat("a", itemPayloadSize) + `"}`)
	return &antigravityReasoningReplayAccumulator{
		scope: antigravityReasoningReplayScope{
			modelName:  "gemini-3-flash",
			sessionKey: session,
		},
		items:     [][]byte{item},
		itemBytes: len(item),
	}
}

func TestAntigravityPendingContinuationReplaysGlobalByteCapAndExpiryPruning(t *testing.T) {
	if antigravityPendingContinuationReplayMaxTotalBytes != 32<<20 {
		t.Fatalf("antigravityPendingContinuationReplayMaxTotalBytes = %d, want %d", antigravityPendingContinuationReplayMaxTotalBytes, 32<<20)
	}
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	sample := makePendingContinuationTestAccumulator("sess-0", 1024)
	entryBytes := sample.approxBytes()
	budget := entryBytes*2 + 64
	clock := resetPendingContinuationReplaysForTest(t, base, budget)

	const authScope = "auth-scope-test"

	// Store 3 entries; budget fits 2, so tok-0 must be evicted oldest-first.
	for i := 0; i < 3; i++ {
		*clock = base.Add(time.Duration(i) * time.Minute)
		acc := makePendingContinuationTestAccumulator(fmt.Sprintf("sess-%d", i), 1024)
		storeAntigravityPendingContinuationReplay(authScope, fmt.Sprintf("tok-%d", i), acc)
		antigravityPendingContinuationReplays.Lock()
		gotTotal := antigravityPendingContinuationReplays.totalBytes
		antigravityPendingContinuationReplays.Unlock()
		if gotTotal > budget {
			t.Fatalf("after store %d totalBytes=%d exceeds budget=%d", i, gotTotal, budget)
		}
	}

	if got := peekAntigravityPendingContinuationReplay(authScope, "tok-0"); got != nil {
		t.Fatal("expected tok-0 to be evicted by byte budget")
	}
	if got := peekAntigravityPendingContinuationReplay(authScope, "tok-1"); got == nil {
		t.Fatal("expected tok-1 to remain")
	}
	if got := peekAntigravityPendingContinuationReplay(authScope, "tok-2"); got == nil {
		t.Fatal("expected tok-2 to remain")
	}

	// Oversized single entry must be rejected without exceeding budget.
	oversized := makePendingContinuationTestAccumulator("oversized", budget+1024)
	storeAntigravityPendingContinuationReplay(authScope, "tok-huge", oversized)
	if got := peekAntigravityPendingContinuationReplay(authScope, "tok-huge"); got != nil {
		t.Fatal("oversized continuation replay should not be stored")
	}

	// Advance past TTL and store one fresh entry; expired entries must be actively pruned on store.
	*clock = base.Add(antigravityPendingContinuationReplayTTL + 10*time.Minute)
	fresh := makePendingContinuationTestAccumulator("fresh", 1024)
	storeAntigravityPendingContinuationReplay(authScope, "tok-fresh", fresh)

	antigravityPendingContinuationReplays.Lock()
	entryCount := len(antigravityPendingContinuationReplays.entries)
	totalAfterPrune := antigravityPendingContinuationReplays.totalBytes
	antigravityPendingContinuationReplays.Unlock()
	if entryCount != 1 {
		t.Fatalf("expected expired entries pruned on store, remaining count=%d, want 1", entryCount)
	}
	if totalAfterPrune != fresh.approxBytes() {
		t.Fatalf("totalBytes after prune=%d, want %d", totalAfterPrune, fresh.approxBytes())
	}

	// Clearing must reset totalBytes to 0.
	clearAntigravityPendingContinuationReplays(authScope, nil, "tok-fresh")
	antigravityPendingContinuationReplays.Lock()
	finalTotal := antigravityPendingContinuationReplays.totalBytes
	antigravityPendingContinuationReplays.Unlock()
	if finalTotal != 0 {
		t.Fatalf("totalBytes after clear=%d, want 0", finalTotal)
	}
}

func TestAntigravityPendingContinuationReplayPreservesCacheSnapshotGuard(t *testing.T) {
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	resetPendingContinuationReplaysForTest(t, base, antigravityPendingContinuationReplayMaxTotalBytes)
	cache.ClearAntigravityReasoningReplayCache()
	t.Cleanup(cache.ClearAntigravityReasoningReplayCache)

	const (
		authScope = "auth-scope-cas"
		model     = "gemini-3-flash"
		session   = "session-cas-guard"
		contTok   = "cont-token-cas"
	)
	pad := strings.Repeat("s", 64)
	initialItem := []byte(`{"type":"thought_signature","contentIndex":1,"partIndex":0,"thoughtSignature":"initial-sig-` + pad + `"}`)
	if !cache.CacheAntigravityReasoningReplayItems(model, session, [][]byte{initialItem}) {
		t.Fatal("failed to seed initial replay cache")
	}
	_, snap, found, errSnap := cache.GetAntigravityReasoningReplayItemsWithSnapshotRequired(t.Context(), model, session)
	if errSnap != nil || !found {
		t.Fatalf("snapshot read failed: found=%v err=%v", found, errSnap)
	}

	staleItem := []byte(`{"type":"thought_signature","contentIndex":1,"partIndex":0,"thoughtSignature":"stale-continuation-sig-` + pad + `"}`)
	acc := &antigravityReasoningReplayAccumulator{
		scope: antigravityReasoningReplayScope{
			modelName:     model,
			sessionKey:    session,
			cacheSnapshot: snap,
		},
		items:     [][]byte{staleItem},
		itemBytes: len(staleItem),
		terminal:  true,
	}
	if acc.approxBytes() < snap.ApproxBytes()+len(staleItem) {
		t.Fatalf("approxBytes() = %d, want >= snapshot (%d) + item (%d)", acc.approxBytes(), snap.ApproxBytes(), len(staleItem))
	}
	storeAntigravityPendingContinuationReplay(authScope, contTok, acc)

	// Another turn commits newer state for the same session while the continuation is pending.
	newerItem := []byte(`{"type":"thought_signature","contentIndex":1,"partIndex":0,"thoughtSignature":"newer-turn-sig-` + pad + `"}`)
	if !cache.CacheAntigravityReasoningReplayItems(model, session, [][]byte{newerItem}) {
		t.Fatal("failed to commit newer replay item")
	}

	resumed := peekAntigravityPendingContinuationReplay(authScope, contTok)
	if resumed == nil {
		t.Fatal("expected pending continuation replay")
	}
	if !resumed.Commit(t.Context()) {
		t.Fatal("expected stale continuation Commit to settle without error")
	}
	got, ok := cache.GetAntigravityReasoningReplayItems(model, session)
	if !ok || len(got) != 1 || !bytes.Contains(got[0], []byte("newer-turn-sig")) {
		t.Fatalf("cached replay items after stale continuation commit = %q, want newer-turn-sig preserved", got)
	}
}
