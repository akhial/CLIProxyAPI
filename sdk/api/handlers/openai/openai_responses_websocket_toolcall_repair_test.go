package openai

import (
	"bytes"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

func assertWebsocketToolCacheInvariants(t *testing.T, c *websocketToolOutputCache) {
	t.Helper()
	if c == nil {
		t.Fatal("cache is nil")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	sessionByteLimit := c.effectiveSessionByteLimit()
	walkedSessions := 0
	sumTotalBytes := 0
	var prevSession *websocketToolOutputSession
	for s := c.head; s != nil; s = s.next {
		if s.prev != prevSession {
			t.Fatalf("session %q prev pointer mismatch", s.key)
		}
		if got, ok := c.sessions[s.key]; !ok || got != s {
			t.Fatalf("session %q linked in list but missing or mismatched in map", s.key)
		}
		if len(s.outputs) == 0 {
			t.Fatalf("session %q is empty but still present in cache", s.key)
		}
		if c.maxPerSession > 0 && len(s.outputs) > c.maxPerSession {
			t.Fatalf("session %q entry count = %d, exceeds maxPerSession %d", s.key, len(s.outputs), c.maxPerSession)
		}

		walkedEntries := 0
		sumSessionBytes := 0
		var prevEntry *websocketToolCacheEntry
		for e := s.head; e != nil; e = e.next {
			if e.prev != prevEntry {
				t.Fatalf("session %q entry %q prev pointer mismatch", s.key, e.callID)
			}
			if got, ok := s.outputs[e.callID]; !ok || got != e {
				t.Fatalf("session %q entry %q linked in list but missing or mismatched in map", s.key, e.callID)
			}
			if e.size <= 0 || e.size != len(e.raw) {
				t.Fatalf("session %q entry %q size=%d len(raw)=%d", s.key, e.callID, e.size, len(e.raw))
			}
			sumSessionBytes += e.size
			walkedEntries++
			prevEntry = e
		}
		if prevEntry != s.tail {
			t.Fatalf("session %q tail pointer mismatch", s.key)
		}
		if walkedEntries != len(s.outputs) {
			t.Fatalf("session %q walked %d entries, map has %d", s.key, walkedEntries, len(s.outputs))
		}
		if s.totalBytes != sumSessionBytes {
			t.Fatalf("session %q totalBytes=%d, sum=%d", s.key, s.totalBytes, sumSessionBytes)
		}
		if sessionByteLimit > 0 && s.totalBytes > sessionByteLimit {
			t.Fatalf("session %q totalBytes=%d exceeds effectiveSessionByteLimit=%d", s.key, s.totalBytes, sessionByteLimit)
		}

		sumTotalBytes += s.totalBytes
		walkedSessions++
		prevSession = s
	}
	if prevSession != c.tail {
		t.Fatal("cache tail pointer mismatch")
	}
	if walkedSessions != len(c.sessions) {
		t.Fatalf("cache walked %d sessions, map has %d", walkedSessions, len(c.sessions))
	}
	if c.totalBytes != sumTotalBytes {
		t.Fatalf("cache totalBytes=%d, sum=%d", c.totalBytes, sumTotalBytes)
	}
	if c.maxTotalBytes > 0 && c.totalBytes > c.maxTotalBytes {
		t.Fatalf("cache totalBytes=%d exceeds maxTotalBytes=%d", c.totalBytes, c.maxTotalBytes)
	}
}

func makeSizedToolOutputItem(callID string, targetBytes int) json.RawMessage {
	prefix := fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":"`, callID)
	suffix := `"}`
	pad := targetBytes - len(prefix) - len(suffix)
	if pad < 0 {
		pad = 0
	}
	return json.RawMessage(prefix + strings.Repeat("o", pad) + suffix)
}

func makeSizedToolCallItem(callID string, targetBytes int) json.RawMessage {
	prefix := fmt.Sprintf(`{"type":"function_call","call_id":%q,"name":"exec","arguments":"`, callID)
	suffix := `"}`
	pad := targetBytes - len(prefix) - len(suffix)
	if pad < 0 {
		pad = 0
	}
	return json.RawMessage(prefix + strings.Repeat("a", pad) + suffix)
}

func TestDefaultWebsocketToolCachesHaveBoundedLimitsAndTTL(t *testing.T) {
	t.Parallel()

	for name, cache := range map[string]*websocketToolOutputCache{
		"output": defaultWebsocketToolOutputCache,
		"call":   defaultWebsocketToolCallCache,
	} {
		if cache == nil {
			t.Fatalf("%s cache is nil", name)
		}
		if cache.ttl != websocketToolOutputCacheTTL || cache.ttl <= 0 {
			t.Fatalf("%s cache ttl = %v, want %v", name, cache.ttl, websocketToolOutputCacheTTL)
		}
		if cache.maxPerSession != websocketToolOutputCacheMaxPerSession {
			t.Fatalf("%s cache maxPerSession = %d, want %d", name, cache.maxPerSession, websocketToolOutputCacheMaxPerSession)
		}
		if cache.maxBytesPerSession != websocketToolOutputCacheMaxBytesPerSession || cache.maxBytesPerSession <= 0 {
			t.Fatalf("%s cache maxBytesPerSession = %d, want %d", name, cache.maxBytesPerSession, websocketToolOutputCacheMaxBytesPerSession)
		}
		if cache.maxTotalBytes != websocketToolOutputCacheMaxTotalBytes || cache.maxTotalBytes <= 0 {
			t.Fatalf("%s cache maxTotalBytes = %d, want %d", name, cache.maxTotalBytes, websocketToolOutputCacheMaxTotalBytes)
		}
	}
}

func TestWebsocketToolCachePerSessionByteAndCountEviction(t *testing.T) {
	t.Parallel()

	cache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 4, 250, 1024)
	item1 := makeSizedToolOutputItem("call-1", 100)
	item2 := makeSizedToolOutputItem("call-2", 100)
	item3 := makeSizedToolOutputItem("call-3", 100)

	cache.record("sess-1", "call-1", item1)
	assertWebsocketToolCacheInvariants(t, cache)
	cache.record("sess-1", "call-2", item2)
	assertWebsocketToolCacheInvariants(t, cache)
	if cache.totalBytes != 200 {
		t.Fatalf("totalBytes = %d, want 200", cache.totalBytes)
	}

	// Recording item3 pushes session to 300 > 250, evicting oldest call-1.
	cache.record("sess-1", "call-3", item3)
	assertWebsocketToolCacheInvariants(t, cache)
	if _, ok := cache.get("sess-1", "call-1"); ok {
		t.Fatal("call-1 should have been evicted by per-session byte cap")
	}
	if _, ok := cache.get("sess-1", "call-2"); !ok {
		t.Fatal("call-2 should remain cached")
	}
	if _, ok := cache.get("sess-1", "call-3"); !ok {
		t.Fatal("call-3 should remain cached")
	}

	// Accessing call-2 above promoted it to MRU (behind call-3 after get(call-3)).
	// Promote call-2 explicitly by re-recording identical bytes, then overwrite
	// call-2 with a 180-byte payload: call-3 (oldest) must be evicted, call-2 kept.
	cache.record("sess-1", "call-2", item2)
	assertWebsocketToolCacheInvariants(t, cache)
	item2Large := makeSizedToolOutputItem("call-2", 180)
	cache.record("sess-1", "call-2", item2Large)
	assertWebsocketToolCacheInvariants(t, cache)
	if _, ok := cache.get("sess-1", "call-3"); ok {
		t.Fatal("call-3 should have been evicted when call-2 grew to 180 bytes")
	}
	got2, ok := cache.get("sess-1", "call-2")
	if !ok || !bytes.Equal(got2, item2Large) {
		t.Fatalf("call-2 = (%q, %t), want %q", got2, ok, item2Large)
	}

	// Shrinking an existing entry reduces totalBytes accurately.
	item2Small := makeSizedToolOutputItem("call-2", 70)
	cache.record("sess-1", "call-2", item2Small)
	assertWebsocketToolCacheInvariants(t, cache)
	if cache.totalBytes != len(item2Small) {
		t.Fatalf("totalBytes after shrink = %d, want %d", cache.totalBytes, len(item2Small))
	}

	// Count cap (maxPerSession = 4) still evicts oldest when byte cap is not exceeded.
	countCache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 2, 1024, 4096)
	countCache.record("sess-c", "c1", makeSizedToolOutputItem("c1", 60))
	countCache.record("sess-c", "c2", makeSizedToolOutputItem("c2", 60))
	countCache.record("sess-c", "c3", makeSizedToolOutputItem("c3", 60))
	assertWebsocketToolCacheInvariants(t, countCache)
	if _, ok := countCache.get("sess-c", "c1"); ok {
		t.Fatal("c1 should have been evicted by per-session count cap")
	}
	if _, ok := countCache.get("sess-c", "c2"); !ok {
		t.Fatal("c2 should remain cached")
	}
	if _, ok := countCache.get("sess-c", "c3"); !ok {
		t.Fatal("c3 should remain cached")
	}
}

func TestWebsocketToolCacheGlobalByteCapEvictsOldestSessions(t *testing.T) {
	t.Parallel()

	cache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 16, 200, 300)

	// Fill s1 (160B) and s2 (140B) -> total 300B (exact global cap).
	cache.record("s1", "a1", makeSizedToolOutputItem("a1", 80))
	cache.record("s1", "a2", makeSizedToolOutputItem("a2", 80))
	cache.record("s2", "b1", makeSizedToolOutputItem("b1", 70))
	cache.record("s2", "b2", makeSizedToolOutputItem("b2", 70))
	assertWebsocketToolCacheInvariants(t, cache)
	if cache.totalBytes != 300 {
		t.Fatalf("totalBytes = %d, want 300", cache.totalBytes)
	}

	// Inserting 100B into s3 pushes total to 400 > 300: evicts s1's oldest entries
	// (a1 and a2 -> 160B freed) and removes empty session s1, leaving s2 (140B) + s3 (100B) = 240B.
	cache.record("s3", "c1", makeSizedToolOutputItem("c1", 100))
	assertWebsocketToolCacheInvariants(t, cache)
	if _, ok := cache.get("s1", "a1"); ok {
		t.Fatal("s1/a1 should have been evicted by global byte cap")
	}
	if _, ok := cache.get("s1", "a2"); ok {
		t.Fatal("s1/a2 should have been evicted by global byte cap")
	}
	if _, ok := cache.get("s2", "b1"); !ok {
		t.Fatal("s2/b1 should remain cached")
	}
	if _, ok := cache.get("s3", "c1"); !ok {
		t.Fatal("s3/c1 should remain cached")
	}

	// Promote s2 to MRU via get(), so s3 becomes the LRU session.
	if _, ok := cache.get("s2", "b2"); !ok {
		t.Fatal("s2/b2 should remain cached")
	}

	// Inserting 120B into s4 pushes total to 360 > 300: evicts s3 (LRU), preserving s2!
	cache.record("s4", "d1", makeSizedToolOutputItem("d1", 120))
	assertWebsocketToolCacheInvariants(t, cache)
	if _, ok := cache.get("s3", "c1"); ok {
		t.Fatal("s3/c1 (LRU session) should have been evicted before recently-used s2")
	}
	if _, ok := cache.get("s2", "b1"); !ok {
		t.Fatal("s2/b1 should survive after s2 was promoted to MRU")
	}
	if _, ok := cache.get("s4", "d1"); !ok {
		t.Fatal("s4/d1 should be cached")
	}

	// deleteSession removes bytes cleanly.
	cache.deleteSession("s2")
	assertWebsocketToolCacheInvariants(t, cache)
	if cache.totalBytes != 120 {
		t.Fatalf("totalBytes after deleteSession(s2) = %d, want 120", cache.totalBytes)
	}
	cache.deleteSession("s4")
	assertWebsocketToolCacheInvariants(t, cache)
	if cache.totalBytes != 0 {
		t.Fatalf("totalBytes after deleting all sessions = %d, want 0", cache.totalBytes)
	}
}

func TestWebsocketToolCacheOversizedItemsSkippedWithoutEvictingHealthyEntries(t *testing.T) {
	t.Parallel()

	t.Run("skips oversized without evicting healthy entries or creating empty sessions", func(t *testing.T) {
		t.Parallel()

		cache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 16, 120, 240)
		healthy := makeSizedToolOutputItem("call-ok", 100)
		exactFit := makeSizedToolOutputItem("call-fit", 120)
		oversized := makeSizedToolOutputItem("call-huge", 121)

		// Exact limit fits.
		cache.record("s-exact", "call-fit", exactFit)
		assertWebsocketToolCacheInvariants(t, cache)
		if _, ok := cache.get("s-exact", "call-fit"); !ok {
			t.Fatal("item equal to per-session byte limit should be cached")
		}

		// Healthy entry in s1.
		cache.record("s1", "call-ok", healthy)
		assertWebsocketToolCacheInvariants(t, cache)

		// Oversized entry in new session s-new must not create an empty session or evict anything.
		cache.record("s-new", "call-huge", oversized)
		assertWebsocketToolCacheInvariants(t, cache)
		if _, ok := cache.get("s-new", "call-huge"); ok {
			t.Fatal("oversized item must not be cached")
		}
		if _, ok := cache.get("s1", "call-ok"); !ok {
			t.Fatal("oversized item in another session evicted healthy entry")
		}
		if _, ok := cache.get("s-exact", "call-fit"); !ok {
			t.Fatal("oversized item in another session evicted s-exact entry")
		}

		// Oversized entry in s1 with a new call_id must not evict s1's healthy entry.
		cache.record("s1", "call-huge", oversized)
		assertWebsocketToolCacheInvariants(t, cache)
		if _, ok := cache.get("s1", "call-ok"); !ok {
			t.Fatal("oversized item in same session evicted healthy entry")
		}

		// Overwriting an existing call_id with an oversized item invalidates only that call_id.
		cache.record("s1", "call-ok", makeSizedToolOutputItem("call-ok", 200))
		assertWebsocketToolCacheInvariants(t, cache)
		if _, ok := cache.get("s1", "call-ok"); ok {
			t.Fatal("overwriting existing call_id with oversized payload should remove stale cached value")
		}
		if _, ok := cache.get("s-exact", "call-fit"); !ok {
			t.Fatal("invalidating stale call_id in s1 must not affect s-exact")
		}
	})

	t.Run("clamps entry limit to global cap when global cap is smaller", func(t *testing.T) {
		t.Parallel()

		cache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 16, 300, 150)
		healthy := makeSizedToolOutputItem("call-ok", 100)
		cache.record("s1", "call-ok", healthy)
		assertWebsocketToolCacheInvariants(t, cache)

		// 180 bytes <= maxBytesPerSession(300) but > maxTotalBytes(150): must be skipped without evicting s1.
		cache.record("s2", "call-too-big", makeSizedToolOutputItem("call-too-big", 180))
		assertWebsocketToolCacheInvariants(t, cache)
		if _, ok := cache.get("s1", "call-ok"); !ok {
			t.Fatal("oversized item relative to maxTotalBytes evicted healthy entry")
		}
	})

	t.Run("preserves repair correctness when oversized item is uncached", func(t *testing.T) {
		t.Parallel()

		outCache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 16, 150, 512)
		callCache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 16, 220, 512)

		healthyCall := makeSizedToolCallItem("call-small", 90)
		healthyOut := makeSizedToolOutputItem("call-small", 90)
		bigCall := makeSizedToolCallItem("call-big", 90)
		bigOut := makeSizedToolOutputItem("call-big", 260)

		payload := []byte(fmt.Sprintf(`{"input":[%s,%s,%s,%s]}`, healthyCall, healthyOut, bigCall, bigOut))
		repaired, turn := prepareResponsesWebsocketFallbackTurnWithCaches(outCache, callCache, "sess-repair", payload)
		if got := ojson.GetBytesNoCopy(repaired, "input.#").Int(); got != 4 {
			t.Fatalf("paired oversized output should remain intact in repaired payload, got %d items: %s", got, repaired)
		}
		if _, stagedBig := turn.outputs["call-big"]; stagedBig {
			t.Fatal("oversized output should not be staged in turn")
		}
		if _, stagedSmall := turn.outputs["call-small"]; !stagedSmall {
			t.Fatal("healthy output should be staged in turn")
		}
		turn.commit()
		assertWebsocketToolCacheInvariants(t, outCache)
		assertWebsocketToolCacheInvariants(t, callCache)

		// Healthy item can still be repaired when orphaned; uncached oversized item drops orphan call cleanly.
		orphanPayload := []byte(fmt.Sprintf(`{"input":[%s,%s,{"type":"message","id":"m1","role":"user","content":"hi"}]}`, healthyCall, bigCall))
		repairedOrphan, turn2 := prepareResponsesWebsocketFallbackTurnWithCaches(outCache, callCache, "sess-repair", orphanPayload)
		turn2.commit()
		items := ojson.GetBytesNoCopy(repairedOrphan, "input").Array()
		if len(items) != 3 {
			t.Fatalf("expected [healthyCall, cachedHealthyOut, message] = 3 items, got %d: %s", len(items), repairedOrphan)
		}
		if items[0].Get("call_id").String() != "call-small" || items[1].Get("type").String() != "function_call_output" || items[2].Get("id").String() != "m1" {
			t.Fatalf("unexpected repaired items: %s", repairedOrphan)
		}

		// Oversized function_call from upstream recordResponse is skipped without staging or evicting healthy call.
		turn3 := newResponsesWebsocketToolCacheTurnWithCaches("sess-repair", outCache, callCache)
		hugeUpstreamCall := makeSizedToolCallItem("call-upstream-huge", 260)
		turn3.recordResponse([]byte(fmt.Sprintf(`{"type":"response.output_item.done","item":%s}`, hugeUpstreamCall)))
		if len(turn3.calls) != 0 {
			t.Fatalf("oversized upstream call should not be staged, got %d", len(turn3.calls))
		}
		turn3.commit()
		assertWebsocketToolCacheInvariants(t, callCache)
		if _, ok := callCache.get("sess-repair", "call-small"); !ok {
			t.Fatal("healthy cached call should survive oversized upstream response call")
		}
		if _, ok := callCache.get("sess-repair", "call-big"); !ok {
			t.Fatal("call-big should survive unrelated oversized upstream response call")
		}

		// Oversized upstream update to an existing call_id invalidates only that call_id on commit.
		turn4 := newResponsesWebsocketToolCacheTurnWithCaches("sess-repair", outCache, callCache)
		turn4.recordResponse([]byte(fmt.Sprintf(`{"type":"response.output_item.done","item":%s}`, makeSizedToolCallItem("call-big", 260))))
		turn4.commit()
		assertWebsocketToolCacheInvariants(t, callCache)
		if _, ok := callCache.get("sess-repair", "call-big"); ok {
			t.Fatal("stale call-big should be invalidated after oversized overwrite commits")
		}
		if _, ok := callCache.get("sess-repair", "call-small"); !ok {
			t.Fatal("healthy call-small should survive invalidation of call-big")
		}
	})
}

func TestWebsocketToolCacheIdleTTLExpirationWithMockClock(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	cache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 16, 1024, 4096)
	cache.nowFunc = func() time.Time { return now }

	itemA := makeSizedToolOutputItem("call-a", 100)
	itemB := makeSizedToolOutputItem("call-b", 120)
	cache.record("sess-a", "call-a", itemA)
	cache.record("sess-b", "call-b", itemB)
	assertWebsocketToolCacheInvariants(t, cache)

	// At exact TTL boundary (30m), sessions are still valid.
	now = now.Add(30 * time.Minute)
	if _, ok := cache.get("sess-b", "call-b"); !ok {
		t.Fatal("sess-b should still be valid at exact TTL boundary")
	}
	// sess-b was just refreshed to T+30m; sess-a is still at T+0.
	assertWebsocketToolCacheInvariants(t, cache)

	// Advance 1 second past TTL for sess-a (T+30m1s): sess-a expires, sess-b stays alive.
	now = now.Add(time.Second)
	if _, ok := cache.get("sess-a", "call-a"); ok {
		t.Fatal("idle sess-a should have expired after TTL")
	}
	assertWebsocketToolCacheInvariants(t, cache)
	if cache.totalBytes != len(itemB) {
		t.Fatalf("totalBytes after sess-a expiry = %d, want %d", cache.totalBytes, len(itemB))
	}
	if _, ok := cache.get("sess-b", "call-b"); !ok {
		t.Fatal("recently active sess-b should remain cached")
	}

	// Staging a turn over already-cached items also refreshes idle TTL.
	callCache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 16, 1024, 4096)
	callCache.nowFunc = func() time.Time { return now }
	now = now.Add(20 * time.Minute)
	payload := []byte(fmt.Sprintf(`{"input":[%s,%s]}`, makeSizedToolCallItem("call-b", 90), itemB))
	_, turn := prepareResponsesWebsocketFallbackTurnWithCaches(cache, callCache, "sess-b", payload)
	if len(turn.outputs) != 0 {
		t.Fatalf("already-cached call-b should not be re-staged, got %d outputs", len(turn.outputs))
	}
	turn.commit()
	assertWebsocketToolCacheInvariants(t, cache)

	// 20 minutes later (40m since last get, only 20m since prepare), sess-b must still be alive.
	now = now.Add(20 * time.Minute)
	if _, ok := cache.get("sess-b", "call-b"); !ok {
		t.Fatal("sess-b should stay alive after stageInputItems refreshed lastSeen")
	}

	// Advance past TTL with no activity: sess-b expires and totalBytes drops to 0.
	now = now.Add(30*time.Minute + time.Second)
	if _, ok := cache.get("sess-b", "call-b"); ok {
		t.Fatal("sess-b should have expired after 30m1s idle")
	}
	assertWebsocketToolCacheInvariants(t, cache)
	if cache.totalBytes != 0 {
		t.Fatalf("totalBytes after all sessions expired = %d, want 0", cache.totalBytes)
	}
}

func TestWebsocketToolCacheRepeatedTurnsSkipCloningCachedHistory(t *testing.T) {
	t.Parallel()

	outCache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 64, 600, 4096)
	callCache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 64, 600, 4096)
	const sessionKey = "sess-accumulated"

	buildTranscript := func(pairCount int, itemSize int, extraItems ...string) []byte {
		var b strings.Builder
		b.WriteString(`{"input":[`)
		wrote := false
		for i := 1; i <= pairCount; i++ {
			if wrote {
				b.WriteByte(',')
			}
			callID := fmt.Sprintf("call-%d", i)
			b.Write(makeSizedToolCallItem(callID, itemSize))
			b.WriteByte(',')
			b.Write(makeSizedToolOutputItem(callID, itemSize))
			wrote = true
		}
		for _, extra := range extraItems {
			if wrote {
				b.WriteByte(',')
			}
			b.WriteString(extra)
			wrote = true
		}
		b.WriteString(`]}`)
		return []byte(b.String())
	}

	// Turn 1: 3 pairs x 150B = 450B (fits in 600B cap).
	_, turn1 := prepareResponsesWebsocketFallbackTurnWithCaches(outCache, callCache, sessionKey, buildTranscript(3, 150))
	if len(turn1.calls) != 3 || len(turn1.outputs) != 3 {
		t.Fatalf("turn1 staged calls=%d outputs=%d, want 3 and 3", len(turn1.calls), len(turn1.outputs))
	}
	turn1.commit()
	// Second commit is a safe no-op.
	turn1.commit()
	assertWebsocketToolCacheInvariants(t, outCache)
	assertWebsocketToolCacheInvariants(t, callCache)

	// Turn 2: same 3 historical pairs + 1 new pair (call-4) -> ONLY call-4 is staged!
	_, turn2 := prepareResponsesWebsocketFallbackTurnWithCaches(outCache, callCache, sessionKey, buildTranscript(4, 150))
	if len(turn2.calls) != 1 || len(turn2.outputs) != 1 {
		t.Fatalf("turn2 staged calls=%d outputs=%d, want 1 and 1 (only call-4)", len(turn2.calls), len(turn2.outputs))
	}
	if _, ok := turn2.calls["call-4"]; !ok {
		t.Fatal("turn2 should have staged call-4")
	}
	if _, ok := turn2.outputs["call-4"]; !ok {
		t.Fatal("turn2 should have staged output call-4")
	}
	turn2.commit()
	assertWebsocketToolCacheInvariants(t, outCache)
	assertWebsocketToolCacheInvariants(t, callCache)

	// Turn 3: same 4 pairs + user message -> ZERO calls or outputs staged!
	_, turn3 := prepareResponsesWebsocketFallbackTurnWithCaches(outCache, callCache, sessionKey, buildTranscript(4, 150, `{"type":"message","role":"user","content":"next"}`))
	if len(turn3.calls) != 0 || len(turn3.outputs) != 0 {
		t.Fatalf("turn3 staged calls=%d outputs=%d, want 0 and 0", len(turn3.calls), len(turn3.outputs))
	}
	turn3.commit()

	// Turn 4: 8 pairs x 150B = 1200B (> 600B cap; only newest 4 pairs fit).
	// Historical evicted pairs (call-1..call-4) must NOT be staged or thrash the cache!
	_, turn4 := prepareResponsesWebsocketFallbackTurnWithCaches(outCache, callCache, sessionKey, buildTranscript(8, 150))
	if len(turn4.calls) != 4 || len(turn4.outputs) != 4 {
		t.Fatalf("turn4 staged calls=%d outputs=%d, want 4 and 4 (call-5..call-8 only)", len(turn4.calls), len(turn4.outputs))
	}
	turn4.commit()
	assertWebsocketToolCacheInvariants(t, outCache)
	assertWebsocketToolCacheInvariants(t, callCache)

	// Turn 5: 9 pairs x 150B (call-1..call-4 evicted, call-5..call-8 cached, call-9 new).
	// Only call-9 must be staged! After commit, cache must keep newest 4: call-6..call-9.
	_, turn5 := prepareResponsesWebsocketFallbackTurnWithCaches(outCache, callCache, sessionKey, buildTranscript(9, 150))
	if len(turn5.calls) != 1 || len(turn5.outputs) != 1 {
		t.Fatalf("turn5 staged calls=%d outputs=%d, want 1 and 1 (call-9 only)", len(turn5.calls), len(turn5.outputs))
	}
	if _, ok := turn5.outputs["call-9"]; !ok {
		t.Fatal("turn5 should have staged call-9")
	}
	turn5.commit()
	assertWebsocketToolCacheInvariants(t, outCache)
	assertWebsocketToolCacheInvariants(t, callCache)
	for _, wantKept := range []string{"call-6", "call-7", "call-8", "call-9"} {
		if _, ok := outCache.get(sessionKey, wantKept); !ok {
			t.Fatalf("expected newest item %s to remain cached", wantKept)
		}
	}
	if _, ok := outCache.get(sessionKey, "call-5"); ok {
		t.Fatal("call-5 should have been evicted when call-9 committed")
	}

	// Turn 6: oversized historical item in transcript does not get staged or prevent caching a small new item.
	hugeCall := string(makeSizedToolCallItem("call-huge", 900))
	hugeOut := string(makeSizedToolOutputItem("call-huge", 900))
	smallCall := string(makeSizedToolCallItem("call-10", 150))
	smallOut := string(makeSizedToolOutputItem("call-10", 150))
	payload6 := buildTranscript(9, 150, hugeCall, hugeOut, smallCall, smallOut)
	_, turn6 := prepareResponsesWebsocketFallbackTurnWithCaches(outCache, callCache, sessionKey, payload6)
	if len(turn6.calls) != 1 || len(turn6.outputs) != 1 {
		t.Fatalf("turn6 staged calls=%d outputs=%d, want 1 and 1 (call-10 only)", len(turn6.calls), len(turn6.outputs))
	}
	if _, ok := turn6.outputs["call-10"]; !ok {
		t.Fatal("turn6 should stage small call-10")
	}
	// Mutate payload6 in place before commit to verify zero slice aliasing.
	for i := range payload6 {
		payload6[i] = 'Z'
	}
	turn6.commit()
	assertWebsocketToolCacheInvariants(t, outCache)
	got10, ok := outCache.get(sessionKey, "call-10")
	if !ok || string(got10) != smallOut {
		t.Fatalf("call-10 aliased mutated request buffer: got=%q want=%q", got10, smallOut)
	}
	// Mutating returned get() slice must not corrupt cached entry.
	for i := range got10 {
		got10[i] = 'X'
	}
	got10Again, ok := outCache.get(sessionKey, "call-10")
	if !ok || string(got10Again) != smallOut {
		t.Fatalf("mutating get() slice corrupted cache: got=%q want=%q", got10Again, smallOut)
	}
}

func TestWebsocketToolCacheRepeatedTurnsBoundAllocations(t *testing.T) {
	if raceDetectorEnabled {
		t.Skip("allocation budgets are not meaningful with race detector instrumentation")
	}

	outCache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 256, 2<<20, 32<<20)
	callCache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 256, 2<<20, 32<<20)
	const sessionKey = "sess-alloc"

	// Build a large accumulated transcript:
	// - 4 evicted historical outputs (4 x 512 KiB = 2 MiB)
	// - 1 oversized output (3 MiB > 2 MiB cap)
	// - 4 cached recent outputs (4 x 400 KiB = 1.6 MiB < 2 MiB cap)
	// Total transcript > 6.6 MiB.
	var b strings.Builder
	b.WriteString(`{"input":[`)
	idx := 0
	appendPair := func(callID string, outBytes int) {
		if idx > 0 {
			b.WriteByte(',')
		}
		b.Write(makeSizedToolCallItem(callID, 128))
		b.WriteByte(',')
		b.Write(makeSizedToolOutputItem(callID, outBytes))
		idx++
	}
	for i := 1; i <= 4; i++ {
		appendPair(fmt.Sprintf("old-%d", i), 512<<10)
	}
	appendPair("huge-1", 3<<20)
	for i := 1; i <= 4; i++ {
		appendPair(fmt.Sprintf("recent-%d", i), 400<<10)
	}
	b.WriteString(`,{"type":"message","role":"user","content":"continue"}]}`)
	payload := []byte(b.String())

	// Warm the cache on turn 1.
	_, warmTurn := prepareResponsesWebsocketFallbackTurnWithCaches(outCache, callCache, sessionKey, payload)
	warmTurn.commit()
	assertWebsocketToolCacheInvariants(t, outCache)
	assertWebsocketToolCacheInvariants(t, callCache)

	// Repeated turns over the same >6.6 MiB transcript must not re-clone any historical items.
	result := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			repaired, turn := prepareResponsesWebsocketFallbackTurnWithCaches(outCache, callCache, sessionKey, payload)
			turn.commit()
			runtime.KeepAlive(repaired)
		}
	})

	const maxAllocatedBytes = 128 << 10
	t.Logf("repeated turn over %d-byte transcript allocated %d bytes/op", len(payload), result.AllocedBytesPerOp())
	if got := result.AllocedBytesPerOp(); got > maxAllocatedBytes {
		t.Fatalf("repeated turn allocated %d bytes/op for %d-byte transcript, want at most %d", got, len(payload), maxAllocatedBytes)
	}
}

func TestWebsocketToolCacheConcurrentAccessInvariants(t *testing.T) {
	t.Parallel()

	outCache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 8, 512, 2048)
	callCache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 8, 512, 2048)

	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		worker := worker
		wg.Add(1)
		go func() {
			defer wg.Done()
			sessionKey := fmt.Sprintf("concurrent-sess-%d", worker%4)
			for step := 0; step < 50; step++ {
				callID := fmt.Sprintf("w%d-c%d", worker, step)
				size := 80 + (step%5)*60
				if step%11 == 0 {
					size = 700 // oversized
				}
				callItem := makeSizedToolCallItem(callID, size)
				outItem := makeSizedToolOutputItem(callID, size)
				payload := []byte(fmt.Sprintf(`{"input":[%s,%s]}`, callItem, outItem))
				_, turn := prepareResponsesWebsocketFallbackTurnWithCaches(outCache, callCache, sessionKey, payload)
				turn.recordResponse([]byte(fmt.Sprintf(`{"type":"response.output_item.done","item":%s}`, callItem)))
				turn.recordResponse([]byte(fmt.Sprintf(`{"type":"response.completed","response":{"output":[%s]}}`, callItem)))
				if step%3 != 0 {
					turn.commit()
				}
				_, _ = outCache.get(sessionKey, callID)
				_, _ = callCache.get(sessionKey, callID)
				if step%17 == 0 {
					outCache.deleteSession(sessionKey)
					callCache.deleteSession(sessionKey)
				}
			}
		}()
	}
	wg.Wait()

	assertWebsocketToolCacheInvariants(t, outCache)
	assertWebsocketToolCacheInvariants(t, callCache)
}

func TestWebsocketToolCacheRepairSemanticsAndRollback(t *testing.T) {
	t.Parallel()

	outCache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 16, 2048, 8192)
	callCache := newWebsocketToolOutputCacheWithLimits(30*time.Minute, 16, 2048, 8192)
	const sessionKey = "sess-rollback"

	// Turn 1 fails before commit: nothing is recorded into either cache.
	call1 := makeSizedToolCallItem("call-1", 100)
	out1 := makeSizedToolOutputItem("call-1", 100)
	_, failedTurn := prepareResponsesWebsocketFallbackTurnWithCaches(
		outCache,
		callCache,
		sessionKey,
		[]byte(fmt.Sprintf(`{"input":[%s,%s]}`, call1, out1)),
	)
	if len(failedTurn.calls) != 1 || len(failedTurn.outputs) != 1 {
		t.Fatalf("failedTurn staged calls=%d outputs=%d, want 1 and 1", len(failedTurn.calls), len(failedTurn.outputs))
	}
	// Do not call failedTurn.commit().
	if _, ok := outCache.get(sessionKey, "call-1"); ok {
		t.Fatal("uncommitted turn polluted output cache")
	}
	if _, ok := callCache.get(sessionKey, "call-1"); ok {
		t.Fatal("uncommitted turn polluted call cache")
	}
	assertWebsocketToolCacheInvariants(t, outCache)
	assertWebsocketToolCacheInvariants(t, callCache)

	// Turn 2 succeeds and commits both input output and upstream response call.
	call2 := makeSizedToolCallItem("call-2", 100)
	_, okTurn := prepareResponsesWebsocketFallbackTurnWithCaches(
		outCache,
		callCache,
		sessionKey,
		[]byte(fmt.Sprintf(`{"input":[%s,%s]}`, call1, out1)),
	)
	okTurn.recordResponse([]byte(fmt.Sprintf(`{"type":"response.output_item.done","item":%s}`, call2)))
	okTurn.recordResponse([]byte(fmt.Sprintf(`{"type":"response.completed","response":{"output":[%s]}}`, call2)))
	okTurn.commit()
	assertWebsocketToolCacheInvariants(t, outCache)
	assertWebsocketToolCacheInvariants(t, callCache)

	// Recover missing function_call_output for call-1 AND missing function_call for call-2.
	out2 := makeSizedToolOutputItem("call-2", 100)
	repaired, repairTurn := prepareResponsesWebsocketFallbackTurnWithCaches(
		outCache,
		callCache,
		sessionKey,
		[]byte(fmt.Sprintf(`{"input":[%s,%s]}`, call1, out2)),
	)
	repairTurn.commit()

	items := ojson.GetBytesNoCopy(repaired, "input").Array()
	if len(items) != 4 {
		t.Fatalf("expected 4 repaired items (call-1, out-1, call-2, out-2), got %d: %s", len(items), repaired)
	}
	if items[0].Get("type").String() != "function_call" || items[0].Get("call_id").String() != "call-1" ||
		items[1].Get("type").String() != "function_call_output" || items[1].Get("call_id").String() != "call-1" ||
		items[2].Get("type").String() != "function_call" || items[2].Get("call_id").String() != "call-2" ||
		items[3].Get("type").String() != "function_call_output" || items[3].Get("call_id").String() != "call-2" {
		t.Fatalf("unexpected repaired sequence: %s", repaired)
	}

	// Session deletion clears both caches cleanly.
	outCache.deleteSession(sessionKey)
	callCache.deleteSession(sessionKey)
	assertWebsocketToolCacheInvariants(t, outCache)
	assertWebsocketToolCacheInvariants(t, callCache)
	if outCache.totalBytes != 0 || callCache.totalBytes != 0 {
		t.Fatalf("totalBytes after deleteSession: out=%d call=%d, want 0 and 0", outCache.totalBytes, callCache.totalBytes)
	}
}
