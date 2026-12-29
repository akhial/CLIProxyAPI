package cache

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func withMockSignatureCacheConfig(t *testing.T, start time.Time, maxEntries, maxBytes int) *time.Time {
	t.Helper()
	useFakeSignatureKVClient(t, newFakeSignatureKVClient(), false, nil)
	ClearSignatureCache("")

	prevNow := signatureCacheNow
	prevMaxEntries := signatureCacheMaxEntries
	prevMaxBytes := signatureCacheMaxBytes

	now := start
	signatureCacheNow = func() time.Time { return now }
	signatureCacheMaxEntries = maxEntries
	signatureCacheMaxBytes = maxBytes

	t.Cleanup(func() {
		ClearSignatureCache("")
		signatureCacheNow = prevNow
		signatureCacheMaxEntries = prevMaxEntries
		signatureCacheMaxBytes = prevMaxBytes
	})
	return &now
}

func makeTestSignature(prefix string, totalLen int) string {
	if totalLen < MinValidSignatureLen {
		totalLen = MinValidSignatureLen
	}
	if len(prefix) >= totalLen {
		return prefix[:totalLen]
	}
	return prefix + strings.Repeat("s", totalLen-len(prefix))
}

func TestSignatureCacheEnforcesMaxEntriesWithLRUEviction(t *testing.T) {
	now := withMockSignatureCacheConfig(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 8, SignatureCacheMaxBytes)

	for i := 0; i < 8; i++ {
		*now = now.Add(time.Second)
		CacheSignature(testModelName, fmt.Sprintf("text-%d", i), makeTestSignature(fmt.Sprintf("sig-%d-", i), 64))
	}

	// Promote text-0 via sliding-TTL read so text-1 becomes the oldest entry.
	*now = now.Add(10 * time.Second)
	if got := GetCachedSignature(testModelName, "text-0"); !strings.HasPrefix(got, "sig-0-") {
		t.Fatalf("expected text-0 to hit before eviction, got %q", got)
	}

	// Inserting additional entries must trigger eviction and respect the max entry cap.
	for i := 8; i < 12; i++ {
		*now = now.Add(time.Second)
		CacheSignature(testModelName, fmt.Sprintf("text-%d", i), makeTestSignature(fmt.Sprintf("sig-%d-", i), 64))
	}

	if gotEntries := signatureCacheTotalEntries.Load(); gotEntries > 8 {
		t.Fatalf("signatureCacheTotalEntries = %d, want <= 8", gotEntries)
	}
	if got := GetCachedSignature(testModelName, "text-1"); got != "" {
		t.Fatalf("expected oldest untouched entry text-1 to be evicted, got %q", got)
	}
	if got := GetCachedSignature(testModelName, "text-0"); !strings.HasPrefix(got, "sig-0-") {
		t.Fatalf("expected recently accessed entry text-0 to survive LRU eviction, got %q", got)
	}
	if got := GetCachedSignature(testModelName, "text-11"); !strings.HasPrefix(got, "sig-11-") {
		t.Fatalf("expected newest entry text-11 to be retained, got %q", got)
	}
}

func TestSignatureCacheEnforcesMaxBytesCap(t *testing.T) {
	const maxBytes = 4096
	now := withMockSignatureCacheConfig(t, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), 1000, maxBytes)

	for i := 0; i < 12; i++ {
		*now = now.Add(time.Second)
		sig := makeTestSignature(fmt.Sprintf("big-%02d-", i), 1024)
		CacheSignature(testModelName, fmt.Sprintf("big-text-%d", i), sig)
	}

	if gotBytes := signatureCacheTotalBytes.Load(); gotBytes > maxBytes {
		t.Fatalf("signatureCacheTotalBytes = %d, want <= %d", gotBytes, maxBytes)
	}
	if got := GetCachedSignature(testModelName, "big-text-0"); got != "" {
		t.Fatalf("expected oldest large entry big-text-0 to be evicted, got len=%d", len(got))
	}
	if got := GetCachedSignature(testModelName, "big-text-11"); !strings.HasPrefix(got, "big-11-") {
		t.Fatalf("expected newest large entry big-text-11 to survive, got %q", got)
	}
}

func TestSignatureCacheCompactsMapAfterTTLExpiry(t *testing.T) {
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	now := withMockSignatureCacheConfig(t, start, SignatureCacheMaxEntries, SignatureCacheMaxBytes)

	// Populate 200 entries so peakLen exceeds signatureCacheCompactMinPeak.
	for i := 0; i < 200; i++ {
		CacheSignature(testModelName, fmt.Sprintf("old-text-%d", i), makeTestSignature(fmt.Sprintf("old-%d-", i), 64))
	}

	// Advance clock near TTL and add 10 fresh entries that should survive pruning.
	*now = start.Add(ThoughtSignatureTTL() - time.Minute)
	for i := 0; i < 10; i++ {
		CacheSignature(testModelName, fmt.Sprintf("fresh-text-%d", i), makeTestSignature(fmt.Sprintf("fresh-%d-", i), 64))
	}

	groupKey := signatureCacheGroupKey(testModelName, "")
	val, ok := signatureCache.Load(groupKey)
	if !ok {
		t.Fatalf("expected group bucket %q to exist", groupKey)
	}
	sc := val.(*groupCache)
	sc.mu.RLock()
	peakBefore := sc.peakLen
	sc.mu.RUnlock()
	if peakBefore < 210 {
		t.Fatalf("peakLen before purge = %d, want >= 210", peakBefore)
	}

	// Advance past TTL of old entries while keeping fresh entries alive.
	*now = start.Add(ThoughtSignatureTTL() + time.Minute)
	purgeExpiredCaches()

	sc.mu.RLock()
	lenAfter := len(sc.entries)
	peakAfter := sc.peakLen
	sc.mu.RUnlock()
	if lenAfter != 10 {
		t.Fatalf("live entries after purge = %d, want 10", lenAfter)
	}
	if peakAfter != 10 {
		t.Fatalf("peakLen after compaction = %d, want 10 (map was not compacted)", peakAfter)
	}
	if gotEntries := signatureCacheTotalEntries.Load(); gotEntries != 10 {
		t.Fatalf("signatureCacheTotalEntries after purge = %d, want 10", gotEntries)
	}
	if got := GetCachedSignature(testModelName, "old-text-0"); got != "" {
		t.Fatalf("expected expired entry old-text-0 to be purged, got %q", got)
	}
	if got := GetCachedSignature(testModelName, "fresh-text-9"); !strings.HasPrefix(got, "fresh-9-") {
		t.Fatalf("expected fresh entry fresh-text-9 to remain cached, got %q", got)
	}
}

func TestCodexReasoningReplayCacheEnforcesAggregateByteCap(t *testing.T) {
	ClearCodexReasoningReplayCache()
	prevCap := codexReasoningReplayMaxTotalBytes
	codexReasoningReplayMaxTotalBytes = 2048
	t.Cleanup(func() {
		codexReasoningReplayMaxTotalBytes = prevCap
		ClearCodexReasoningReplayCache()
	})

	item := validCodexReasoningReplayItemForTest(17)
	for i := 0; i < 40; i++ {
		if !CacheCodexReasoningReplayItem("gpt-5.4", fmt.Sprintf("byte-cap-session-%d", i), item) {
			t.Fatalf("CacheCodexReasoningReplayItem(%d) returned false", i)
		}
	}

	codexReasoningReplayMu.Lock()
	gotBytes := codexReasoningReplayTotalBytes
	gotEntries := len(codexReasoningReplayEntries)
	codexReasoningReplayMu.Unlock()

	if gotBytes > 2048 {
		t.Fatalf("codexReasoningReplayTotalBytes = %d, want <= 2048", gotBytes)
	}
	if gotEntries == 0 {
		t.Fatal("expected newest replay entries to remain cached")
	}
	if _, ok := GetCodexReasoningReplayItem("gpt-5.4", "byte-cap-session-39"); !ok {
		t.Fatal("expected newest replay session to remain cached")
	}
}
