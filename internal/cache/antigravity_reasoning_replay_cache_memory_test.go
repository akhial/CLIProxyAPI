package cache

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func antigravityReplayMemoryItem(prefix string, padBytes int) []byte {
	sig := prefix + "-" + strings.Repeat("s", padBytes)
	return []byte(`{"type":"thought_signature","contentIndex":1,"partIndex":0,"thoughtSignature":"` + sig + `"}`)
}

func assertAntigravityReplayTotalBytesAccurate(t *testing.T) int {
	t.Helper()
	antigravityReasoningReplayMu.Lock()
	defer antigravityReasoningReplayMu.Unlock()
	sum := 0
	for key, entry := range antigravityReasoningReplayEntries {
		wantEntryBytes := antigravityReasoningReplayItemsBytes(entry.Items)
		if entry.Bytes != wantEntryBytes {
			t.Fatalf("entry %q tracked Bytes=%d, actual=%d", key, entry.Bytes, wantEntryBytes)
		}
		sum += entry.Bytes
	}
	if antigravityReasoningReplayTotalBytes != sum {
		t.Fatalf("antigravityReasoningReplayTotalBytes=%d, actual sum=%d", antigravityReasoningReplayTotalBytes, sum)
	}
	return sum
}

func withAntigravityReplayMemoryControls(t *testing.T, start time.Time, maxTotalBytes int) *time.Time {
	t.Helper()
	ClearAntigravityReasoningReplayCache()
	prevNow := antigravityReasoningReplayNow
	prevMax := antigravityReasoningReplayMaxTotalBytes
	clock := start
	antigravityReasoningReplayNow = func() time.Time { return clock }
	antigravityReasoningReplayMaxTotalBytes = maxTotalBytes
	t.Cleanup(func() {
		antigravityReasoningReplayNow = prevNow
		antigravityReasoningReplayMaxTotalBytes = prevMax
		ClearAntigravityReasoningReplayCache()
	})
	return &clock
}

func TestAntigravityReasoningReplayCacheGlobalByteCapEvictsOldestAndTracksBytes(t *testing.T) {
	const model = "gemini-3.6-flash-high"
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	sampleItem := antigravityReplayMemoryItem("sess-0", 1024)
	normalized, ok := normalizeAntigravityReasoningReplayItems([][]byte{sampleItem})
	if !ok {
		t.Fatal("failed to normalize sample item")
	}
	entrySize := antigravityReasoningReplayItemsBytes(normalized)

	// Allow at most 3 entries worth of bytes in the cache.
	budget := entrySize*3 + 16
	clock := withAntigravityReplayMemoryControls(t, base, budget)

	for i := 0; i < 5; i++ {
		*clock = base.Add(time.Duration(i) * time.Minute)
		item := antigravityReplayMemoryItem(fmt.Sprintf("sess-%d", i), 1024)
		if !CacheAntigravityReasoningReplayItems(model, fmt.Sprintf("session-%d", i), [][]byte{item}) {
			t.Fatalf("cache write %d failed", i)
		}
		total := assertAntigravityReplayTotalBytesAccurate(t)
		if total > budget {
			t.Fatalf("after write %d totalBytes=%d exceeds budget=%d", i, total, budget)
		}
	}

	// Oldest two sessions (0 and 1) must have been evicted; newest three (2, 3, 4) remain.
	for _, evicted := range []string{"session-0", "session-1"} {
		if _, found := GetAntigravityReasoningReplayItems(model, evicted); found {
			t.Fatalf("expected oldest session %q to be evicted under byte budget", evicted)
		}
	}
	for _, retained := range []string{"session-2", "session-3", "session-4"} {
		if _, found := GetAntigravityReasoningReplayItems(model, retained); !found {
			t.Fatalf("expected newer session %q to remain cached", retained)
		}
	}
}

func TestAntigravityReasoningReplayCacheTracksBytesAcrossLifecycle(t *testing.T) {
	const model = "gemini-3.6-flash-high"
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clock := withAntigravityReplayMemoryControls(t, base, 64<<10)

	small := antigravityReplayMemoryItem("small", 128)
	large := antigravityReplayMemoryItem("large", 2048)

	// Upsert initial entry.
	if !CacheAntigravityReasoningReplayItems(model, "s1", [][]byte{small}) {
		t.Fatal("initial write failed")
	}
	smallTotal := assertAntigravityReplayTotalBytesAccurate(t)
	if smallTotal <= 0 {
		t.Fatalf("expected positive totalBytes after write, got %d", smallTotal)
	}

	// Overwrite same key with larger payload.
	*clock = base.Add(time.Minute)
	if !CacheAntigravityReasoningReplayItems(model, "s1", [][]byte{large}) {
		t.Fatal("overwrite larger failed")
	}
	largeTotal := assertAntigravityReplayTotalBytesAccurate(t)
	if largeTotal <= smallTotal {
		t.Fatalf("expected totalBytes to grow on larger overwrite: small=%d large=%d", smallTotal, largeTotal)
	}

	// Conditional replace with smaller payload via snapshot.
	_, snap, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(context.Background(), model, "s1")
	if errGet != nil || !found {
		t.Fatalf("snapshot read failed: found=%v err=%v", found, errGet)
	}
	*clock = base.Add(2 * time.Minute)
	if swapped, errReplace := ReplaceAntigravityReasoningReplayItemsIfUnchanged(context.Background(), model, "s1", snap, [][]byte{small}); errReplace != nil || !swapped {
		t.Fatalf("conditional replace failed: swapped=%v err=%v", swapped, errReplace)
	}
	if got := assertAntigravityReplayTotalBytesAccurate(t); got != smallTotal {
		t.Fatalf("after shrinking replace totalBytes=%d, want %d", got, smallTotal)
	}

	// Add second entry, then delete s1 (writes 0-byte tombstone).
	if !CacheAntigravityReasoningReplayItems(model, "s2", [][]byte{large}) {
		t.Fatal("second session write failed")
	}
	assertAntigravityReplayTotalBytesAccurate(t)
	DeleteAntigravityReasoningReplayItem(model, "s1")
	if got := assertAntigravityReplayTotalBytesAccurate(t); got != largeTotal {
		t.Fatalf("after deleting s1 totalBytes=%d, want %d", got, largeTotal)
	}

	// Advance clock past TTL and verify expiry on read and background purge both drop totalBytes to 0.
	if !CacheAntigravityReasoningReplayItems(model, "s3", [][]byte{small}) {
		t.Fatal("third session write failed")
	}
	*clock = base.Add(AntigravityReasoningReplayCacheTTL + 5*time.Minute)
	if _, foundExpired := GetAntigravityReasoningReplayItems(model, "s2"); foundExpired {
		t.Fatal("expected s2 to expire after TTL")
	}
	assertAntigravityReplayTotalBytesAccurate(t)

	purgeExpiredAntigravityReasoningReplayCache(*clock)
	if got := assertAntigravityReplayTotalBytesAccurate(t); got != 0 {
		t.Fatalf("after purging expired entries totalBytes=%d, want 0", got)
	}

	// Re-insert and verify ClearAntigravityReasoningReplayCache resets totalBytes to 0.
	if !CacheAntigravityReasoningReplayItems(model, "s4", [][]byte{small}) {
		t.Fatal("fourth session write failed")
	}
	ClearAntigravityReasoningReplayCache()
	if got := assertAntigravityReplayTotalBytesAccurate(t); got != 0 {
		t.Fatalf("after clear totalBytes=%d, want 0", got)
	}
}

func TestAntigravityReasoningReplayCacheReclaimsExpiredBeforeEvictingLive(t *testing.T) {
	const model = "gemini-3.6-flash-high"
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	sample := antigravityReplayMemoryItem("sample", 1024)
	normalized, ok := normalizeAntigravityReasoningReplayItems([][]byte{sample})
	if !ok {
		t.Fatal("normalize failed")
	}
	entrySize := antigravityReasoningReplayItemsBytes(normalized)

	// Budget holds 2 entries.
	clock := withAntigravityReplayMemoryControls(t, base, entrySize*2+16)

	if !CacheAntigravityReasoningReplayItems(model, "expired-session", [][]byte{antigravityReplayMemoryItem("exp", 1024)}) {
		t.Fatal("expired-session write failed")
	}
	*clock = base.Add(30 * time.Minute)
	if !CacheAntigravityReasoningReplayItems(model, "live-session", [][]byte{antigravityReplayMemoryItem("live", 1024)}) {
		t.Fatal("live-session write failed")
	}

	// Advance so expired-session is past TTL while live-session is still valid.
	*clock = base.Add(AntigravityReasoningReplayCacheTTL + time.Minute)
	if !CacheAntigravityReasoningReplayItems(model, "fresh-session", [][]byte{antigravityReplayMemoryItem("fresh", 1024)}) {
		t.Fatal("fresh-session write failed")
	}
	assertAntigravityReplayTotalBytesAccurate(t)

	if _, found := GetAntigravityReasoningReplayItems(model, "live-session"); !found {
		t.Fatal("live-session was evicted instead of reclaiming expired-session")
	}
	if _, found := GetAntigravityReasoningReplayItems(model, "fresh-session"); !found {
		t.Fatal("fresh-session missing after write")
	}
}

func TestAntigravityReasoningReplayCacheSingleCloneIsolatesCallerMutation(t *testing.T) {
	const model, session = "gemini-3.6-flash-high", "single-clone-isolation"
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	withAntigravityReplayMemoryControls(t, base, 64<<10)

	orig := antigravityReplayMemoryItem("isolated", 64)
	if !CacheAntigravityReasoningReplayItems(model, session, [][]byte{orig}) {
		t.Fatal("initial write failed")
	}
	items, snap, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(context.Background(), model, session)
	if errGet != nil || !found || len(items) != 1 {
		t.Fatalf("read failed: found=%v len=%d err=%v", found, len(items), errGet)
	}
	expected := append([]byte(nil), items[0]...)

	// Mutate caller's returned slice in place; cached entry and snapshot must remain intact.
	for i := range items[0] {
		items[0][i] = 'X'
	}

	again, okAgain := GetAntigravityReasoningReplayItems(model, session)
	if !okAgain || len(again) != 1 || !bytes.Equal(again[0], expected) {
		t.Fatalf("caller mutation corrupted cached entry: got=%q want=%q", again, expected)
	}
	if len(snap.items) != 1 || !bytes.Equal(snap.items[0], expected) {
		t.Fatalf("caller mutation corrupted snapshot items: got=%q want=%q", snap.items, expected)
	}
}
