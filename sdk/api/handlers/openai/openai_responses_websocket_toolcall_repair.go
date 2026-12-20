package openai

import (
	"bytes"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

const (
	websocketToolOutputCacheMaxPerSession      = 256
	websocketToolOutputCacheMaxBytesPerSession = 2 << 20
	websocketToolOutputCacheMaxTotalBytes      = 32 << 20
	websocketToolOutputCacheTTL                = 30 * time.Minute
)

var defaultWebsocketToolOutputCache = newWebsocketToolOutputCache(websocketToolOutputCacheTTL, websocketToolOutputCacheMaxPerSession)
var defaultWebsocketToolCallCache = newWebsocketToolOutputCache(websocketToolOutputCacheTTL, websocketToolOutputCacheMaxPerSession)
var defaultWebsocketToolSessionRefs = newWebsocketToolSessionRefCounter()
var defaultWebsocketToolCacheTransactionMu sync.RWMutex

type websocketToolOutputCache struct {
	mu                 sync.Mutex
	ttl                time.Duration
	maxPerSession      int
	maxBytesPerSession int
	maxTotalBytes      int
	totalBytes         int
	nowFunc            func() time.Time
	sessions           map[string]*websocketToolOutputSession
	head               *websocketToolOutputSession
	tail               *websocketToolOutputSession
}

type websocketToolOutputSession struct {
	key        string
	lastSeen   time.Time
	outputs    map[string]*websocketToolCacheEntry
	head       *websocketToolCacheEntry
	tail       *websocketToolCacheEntry
	totalBytes int
	prev       *websocketToolOutputSession
	next       *websocketToolOutputSession
}

type websocketToolCacheEntry struct {
	callID string
	raw    json.RawMessage
	size   int
	prev   *websocketToolCacheEntry
	next   *websocketToolCacheEntry
}

type responsesWebsocketToolCacheTurn struct {
	sessionKey    string
	outputCache   *websocketToolOutputCache
	callCache     *websocketToolOutputCache
	outputs       map[string]json.RawMessage
	outputOrder   []string
	outputDeletes map[string]struct{}
	calls         map[string]json.RawMessage
	callOrder     []string
	callDeletes   map[string]struct{}
}

func newWebsocketToolOutputCache(ttl time.Duration, maxPerSession int) *websocketToolOutputCache {
	return newWebsocketToolOutputCacheWithLimits(
		ttl,
		maxPerSession,
		websocketToolOutputCacheMaxBytesPerSession,
		websocketToolOutputCacheMaxTotalBytes,
	)
}

func newWebsocketToolOutputCacheWithLimits(
	ttl time.Duration,
	maxPerSession int,
	maxBytesPerSession int,
	maxTotalBytes int,
) *websocketToolOutputCache {
	if ttl < 0 {
		ttl = websocketToolOutputCacheTTL
	}
	if maxPerSession <= 0 {
		maxPerSession = websocketToolOutputCacheMaxPerSession
	}
	if maxBytesPerSession <= 0 {
		maxBytesPerSession = websocketToolOutputCacheMaxBytesPerSession
	}
	if maxTotalBytes <= 0 {
		maxTotalBytes = websocketToolOutputCacheMaxTotalBytes
	}
	return &websocketToolOutputCache{
		ttl:                ttl,
		maxPerSession:      maxPerSession,
		maxBytesPerSession: maxBytesPerSession,
		maxTotalBytes:      maxTotalBytes,
		sessions:           make(map[string]*websocketToolOutputSession),
	}
}

func (c *websocketToolOutputCache) now() time.Time {
	if c != nil && c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}

func (c *websocketToolOutputCache) effectiveSessionByteLimit() int {
	if c == nil {
		return 0
	}
	limit := c.maxBytesPerSession
	if c.maxTotalBytes > 0 && (limit <= 0 || c.maxTotalBytes < limit) {
		limit = c.maxTotalBytes
	}
	return limit
}

func (c *websocketToolOutputCache) linkSessionTailLocked(session *websocketToolOutputSession) {
	session.prev = c.tail
	session.next = nil
	if c.tail != nil {
		c.tail.next = session
	} else {
		c.head = session
	}
	c.tail = session
}

func (c *websocketToolOutputCache) unlinkSessionLocked(session *websocketToolOutputSession) {
	if session.prev != nil {
		session.prev.next = session.next
	} else if c.head == session {
		c.head = session.next
	}
	if session.next != nil {
		session.next.prev = session.prev
	} else if c.tail == session {
		c.tail = session.prev
	}
	session.prev = nil
	session.next = nil
}

func (c *websocketToolOutputCache) moveSessionToTailLocked(session *websocketToolOutputSession) {
	if c.tail == session {
		return
	}
	c.unlinkSessionLocked(session)
	c.linkSessionTailLocked(session)
}

func (c *websocketToolOutputCache) removeSessionLocked(session *websocketToolOutputSession) {
	if session == nil {
		return
	}
	c.unlinkSessionLocked(session)
	delete(c.sessions, session.key)
	c.totalBytes -= session.totalBytes
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
	session.outputs = nil
	session.head = nil
	session.tail = nil
	session.totalBytes = 0
}

func (s *websocketToolOutputSession) linkEntryTail(entry *websocketToolCacheEntry) {
	entry.prev = s.tail
	entry.next = nil
	if s.tail != nil {
		s.tail.next = entry
	} else {
		s.head = entry
	}
	s.tail = entry
}

func (s *websocketToolOutputSession) unlinkEntry(entry *websocketToolCacheEntry) {
	if entry.prev != nil {
		entry.prev.next = entry.next
	} else if s.head == entry {
		s.head = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	} else if s.tail == entry {
		s.tail = entry.prev
	}
	entry.prev = nil
	entry.next = nil
}

func (s *websocketToolOutputSession) moveEntryToTail(entry *websocketToolCacheEntry) {
	if s.tail == entry {
		return
	}
	s.unlinkEntry(entry)
	s.linkEntryTail(entry)
}

func (c *websocketToolOutputCache) removeEntryLocked(session *websocketToolOutputSession, entry *websocketToolCacheEntry) {
	if session == nil || entry == nil {
		return
	}
	session.unlinkEntry(entry)
	delete(session.outputs, entry.callID)
	session.totalBytes -= entry.size
	if session.totalBytes < 0 {
		session.totalBytes = 0
	}
	c.totalBytes -= entry.size
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
	entry.raw = nil
	entry.size = 0
}

func (c *websocketToolOutputCache) deleteEntryLocked(session *websocketToolOutputSession, callID string) {
	if session == nil || callID == "" {
		return
	}
	entry, ok := session.outputs[callID]
	if !ok || entry == nil {
		return
	}
	c.removeEntryLocked(session, entry)
	if len(session.outputs) == 0 {
		c.removeSessionLocked(session)
	}
}

func (c *websocketToolOutputCache) record(sessionKey string, callID string, item json.RawMessage) {
	sessionKey = strings.TrimSpace(sessionKey)
	callID = strings.TrimSpace(callID)
	if sessionKey == "" || callID == "" || c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	c.cleanupLocked(now)
	c.recordLocked(sessionKey, callID, item, now, false)
}

func (c *websocketToolOutputCache) recordLocked(sessionKey string, callID string, item json.RawMessage, now time.Time, owned bool) {
	if c == nil || sessionKey == "" || callID == "" {
		return
	}

	itemSize := len(item)
	sessionByteLimit := c.effectiveSessionByteLimit()
	if itemSize == 0 || (sessionByteLimit > 0 && itemSize > sessionByteLimit) {
		// Skip oversized or empty payloads without evicting healthy entries,
		// while removing any stale cached entry for the same call_id.
		if session := c.sessions[sessionKey]; session != nil {
			c.deleteEntryLocked(session, callID)
			if c.sessions[sessionKey] == session {
				session.lastSeen = now
				c.moveSessionToTailLocked(session)
			}
		}
		return
	}

	if c.sessions == nil {
		c.sessions = make(map[string]*websocketToolOutputSession)
	}
	session, ok := c.sessions[sessionKey]
	if !ok || session == nil {
		clonedSessionKey := strings.Clone(sessionKey)
		session = &websocketToolOutputSession{
			key:      clonedSessionKey,
			lastSeen: now,
			outputs:  make(map[string]*websocketToolCacheEntry),
		}
		c.sessions[clonedSessionKey] = session
		c.linkSessionTailLocked(session)
	} else {
		session.lastSeen = now
		c.moveSessionToTailLocked(session)
	}

	// Do not sanitize here: client-originated items also reach this method
	// (repair first pass, turn commit) and must round-trip unchanged.
	// Upstream items are sanitized at their recording entry points.
	if existing, exists := session.outputs[callID]; exists && existing != nil {
		if !bytes.Equal(existing.raw, item) {
			delta := itemSize - existing.size
			if owned {
				existing.raw = item
			} else {
				existing.raw = append(json.RawMessage(nil), item...)
			}
			existing.size = itemSize
			session.totalBytes += delta
			c.totalBytes += delta
		}
		session.moveEntryToTail(existing)
	} else {
		clonedCallID := strings.Clone(callID)
		stored := item
		if !owned {
			stored = append(json.RawMessage(nil), item...)
		}
		entry := &websocketToolCacheEntry{
			callID: clonedCallID,
			raw:    stored,
			size:   itemSize,
		}
		session.outputs[clonedCallID] = entry
		session.linkEntryTail(entry)
		session.totalBytes += itemSize
		c.totalBytes += itemSize
	}

	for (c.maxPerSession > 0 && len(session.outputs) > c.maxPerSession) || (sessionByteLimit > 0 && session.totalBytes > sessionByteLimit) {
		if session.head == nil {
			break
		}
		c.removeEntryLocked(session, session.head)
	}
	if len(session.outputs) == 0 {
		c.removeSessionLocked(session)
		return
	}

	for c.maxTotalBytes > 0 && c.totalBytes > c.maxTotalBytes {
		victim := c.head
		if victim == nil || victim == session {
			break
		}
		if victim.head == nil {
			c.removeSessionLocked(victim)
			continue
		}
		c.removeEntryLocked(victim, victim.head)
		if len(victim.outputs) == 0 {
			c.removeSessionLocked(victim)
		}
	}
}

func (c *websocketToolOutputCache) get(sessionKey string, callID string) (json.RawMessage, bool) {
	sessionKey = strings.TrimSpace(sessionKey)
	callID = strings.TrimSpace(callID)
	if sessionKey == "" || callID == "" || c == nil {
		return nil, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	c.cleanupLocked(now)

	session, ok := c.sessions[sessionKey]
	if !ok || session == nil {
		return nil, false
	}
	session.lastSeen = now
	c.moveSessionToTailLocked(session)
	entry, ok := session.outputs[callID]
	if !ok || entry == nil || len(entry.raw) == 0 {
		return nil, false
	}
	session.moveEntryToTail(entry)
	return append(json.RawMessage(nil), entry.raw...), true
}

func (c *websocketToolOutputCache) cleanupLocked(now time.Time) {
	if c == nil || c.ttl <= 0 {
		return
	}

	for c.head != nil {
		session := c.head
		if now.Sub(session.lastSeen) <= c.ttl {
			break
		}
		c.removeSessionLocked(session)
	}
}

func (c *websocketToolOutputCache) deleteSession(sessionKey string) {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" || c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if session := c.sessions[sessionKey]; session != nil {
		c.removeSessionLocked(session)
	}
}

// collectRecentInputIndices selects the chronological suffix of unique call_ids
// that fits within the cache's per-session count and byte limits, plus any
// indices whose latest occurrence exceeds the single-entry byte cap.
func (c *websocketToolOutputCache) collectRecentInputIndices(
	items []responsesWebsocketInputItem,
	matchType func(string) bool,
) (keep []int, oversized []int) {
	if c == nil || len(items) == 0 {
		return nil, nil
	}
	maxCount := c.maxPerSession
	byteLimit := c.effectiveSessionByteLimit()

	var seen map[string]struct{}
	selectedCount := 0
	selectedBytes := 0
	var reversedKeep []int

	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		if !matchType(item.itemType) {
			continue
		}
		callID := strings.TrimSpace(item.callID)
		if callID == "" || len(bytes.TrimSpace(item.raw)) == 0 {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{})
		}
		if _, dup := seen[callID]; dup {
			continue
		}
		seen[callID] = struct{}{}

		itemSize := len(item.raw)
		if byteLimit > 0 && itemSize > byteLimit {
			oversized = append(oversized, i)
			continue
		}
		if maxCount > 0 && selectedCount >= maxCount {
			break
		}
		if byteLimit > 0 && selectedBytes+itemSize > byteLimit {
			break
		}
		selectedCount++
		selectedBytes += itemSize
		reversedKeep = append(reversedKeep, i)
	}

	for left, right := 0, len(reversedKeep)-1; left < right; left, right = left+1, right-1 {
		reversedKeep[left], reversedKeep[right] = reversedKeep[right], reversedKeep[left]
	}
	return reversedKeep, oversized
}

func (c *websocketToolOutputCache) stageInputItems(
	sessionKey string,
	items []responsesWebsocketInputItem,
	matchType func(string) bool,
	turn *responsesWebsocketToolCacheTurn,
	isOutput bool,
) {
	sessionKey = strings.TrimSpace(sessionKey)
	if c == nil || turn == nil || sessionKey == "" || len(items) == 0 {
		return
	}
	keep, oversized := c.collectRecentInputIndices(items, matchType)
	if len(keep) == 0 && len(oversized) == 0 {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	c.cleanupLocked(now)

	session := c.sessions[sessionKey]
	if session != nil {
		session.lastSeen = now
		c.moveSessionToTailLocked(session)
	}

	for _, idx := range oversized {
		callID := strings.TrimSpace(items[idx].callID)
		if session != nil {
			if _, exists := session.outputs[callID]; exists {
				turn.stageDelete(callID, isOutput)
			}
		}
	}

	for _, idx := range keep {
		item := items[idx]
		callID := strings.TrimSpace(item.callID)
		if session != nil {
			if existing, exists := session.outputs[callID]; exists && existing != nil && bytes.Equal(existing.raw, item.raw) {
				continue
			}
		}
		turn.stageRawItem(callID, item.raw, isOutput)
	}
}

func (c *websocketToolOutputCache) recordInputItems(
	sessionKey string,
	items []responsesWebsocketInputItem,
	matchType func(string) bool,
) {
	sessionKey = strings.TrimSpace(sessionKey)
	if c == nil || sessionKey == "" || len(items) == 0 {
		return
	}
	keep, oversized := c.collectRecentInputIndices(items, matchType)
	if len(keep) == 0 && len(oversized) == 0 {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	c.cleanupLocked(now)

	for _, idx := range oversized {
		callID := strings.TrimSpace(items[idx].callID)
		if session := c.sessions[sessionKey]; session != nil {
			c.deleteEntryLocked(session, callID)
			if c.sessions[sessionKey] == session {
				session.lastSeen = now
				c.moveSessionToTailLocked(session)
			}
		}
	}

	for _, idx := range keep {
		item := items[idx]
		callID := strings.TrimSpace(item.callID)
		c.recordLocked(sessionKey, callID, item.raw, now, false)
	}
}

func (c *websocketToolOutputCache) commitTurnBatch(
	sessionKey string,
	order []string,
	items map[string]json.RawMessage,
	deletes map[string]struct{},
) {
	sessionKey = strings.TrimSpace(sessionKey)
	if c == nil || sessionKey == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	c.cleanupLocked(now)

	for callID := range deletes {
		if session := c.sessions[sessionKey]; session != nil {
			c.deleteEntryLocked(session, callID)
			if c.sessions[sessionKey] == session {
				session.lastSeen = now
				c.moveSessionToTailLocked(session)
			}
		}
	}

	for _, callID := range order {
		raw, ok := items[callID]
		if !ok {
			continue
		}
		delete(items, callID)
		c.recordLocked(sessionKey, callID, raw, now, true)
	}
}

func websocketDownstreamSessionKey(req *http.Request) string {
	if req == nil {
		return ""
	}
	if requestID := strings.TrimSpace(req.Header.Get("X-Client-Request-Id")); requestID != "" {
		return requestID
	}
	if raw := strings.TrimSpace(req.Header.Get("X-Codex-Turn-Metadata")); raw != "" {
		if sessionID := strings.TrimSpace(ojson.Get(raw, "session_id").String()); sessionID != "" {
			return sessionID
		}
	}
	if sessionID := strings.TrimSpace(req.Header.Get("Session-Id")); sessionID != "" {
		return sessionID
	}
	if sessionID := strings.TrimSpace(req.Header.Get("Session_id")); sessionID != "" {
		return sessionID
	}
	return ""
}

type websocketToolSessionRefCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func newWebsocketToolSessionRefCounter() *websocketToolSessionRefCounter {
	return &websocketToolSessionRefCounter{counts: make(map[string]int)}
}

func (c *websocketToolSessionRefCounter) acquire(sessionKey string) {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" || c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.counts[sessionKey]++
}

func (c *websocketToolSessionRefCounter) release(sessionKey string) bool {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" || c == nil {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	count := c.counts[sessionKey]
	if count <= 1 {
		delete(c.counts, sessionKey)
		return true
	}
	c.counts[sessionKey] = count - 1
	return false
}

func retainResponsesWebsocketToolCaches(sessionKey string) {
	defaultWebsocketToolCacheTransactionMu.Lock()
	defer defaultWebsocketToolCacheTransactionMu.Unlock()
	if defaultWebsocketToolSessionRefs == nil {
		return
	}
	defaultWebsocketToolSessionRefs.acquire(sessionKey)
}

func releaseResponsesWebsocketToolCaches(sessionKey string) {
	defaultWebsocketToolCacheTransactionMu.Lock()
	defer defaultWebsocketToolCacheTransactionMu.Unlock()
	if defaultWebsocketToolSessionRefs == nil {
		return
	}
	if !defaultWebsocketToolSessionRefs.release(sessionKey) {
		return
	}
	if defaultWebsocketToolOutputCache != nil {
		defaultWebsocketToolOutputCache.deleteSession(sessionKey)
	}
	if defaultWebsocketToolCallCache != nil {
		defaultWebsocketToolCallCache.deleteSession(sessionKey)
	}
}

func newResponsesWebsocketToolCacheTurn(sessionKey string) *responsesWebsocketToolCacheTurn {
	return newResponsesWebsocketToolCacheTurnWithCaches(sessionKey, nil, nil)
}

func newResponsesWebsocketToolCacheTurnWithCaches(
	sessionKey string,
	outputCache, callCache *websocketToolOutputCache,
) *responsesWebsocketToolCacheTurn {
	sessionKey = strings.Clone(strings.TrimSpace(sessionKey))
	if sessionKey == "" {
		return nil
	}
	return &responsesWebsocketToolCacheTurn{
		sessionKey:  sessionKey,
		outputCache: outputCache,
		callCache:   callCache,
	}
}

func (t *responsesWebsocketToolCacheTurn) targetCaches() (*websocketToolOutputCache, *websocketToolOutputCache) {
	if t == nil {
		return nil, nil
	}
	outputCache := t.outputCache
	if outputCache == nil {
		outputCache = defaultWebsocketToolOutputCache
	}
	callCache := t.callCache
	if callCache == nil {
		callCache = defaultWebsocketToolCallCache
	}
	return outputCache, callCache
}

func (t *responsesWebsocketToolCacheTurn) recordResponse(payload []byte) {
	if t == nil || len(payload) == 0 {
		return
	}
	switch strings.TrimSpace(util.GetGJSONBytesNoCopy(payload, "type").String()) {
	case "response.completed":
		output := util.GetGJSONBytesNoCopy(payload, "response.output")
		if !output.Exists() || !output.IsArray() {
			return
		}
		output.ForEach(func(_, item ojson.Result) bool {
			if isCompleteResponsesWebsocketToolCall(item) {
				t.recordItem(payload, item)
			}
			return true
		})
	case "response.output_item.added", "response.output_item.done":
		item := util.GetGJSONBytesNoCopy(payload, "item")
		if isCompleteResponsesWebsocketToolCall(item) {
			t.recordItem(payload, item)
		}
	}
}

func (t *responsesWebsocketToolCacheTurn) recordItem(payload []byte, item ojson.Result) {
	if t == nil || !item.Exists() {
		return
	}
	rawItem, ok := responsesWebsocketRawMessageForResult(payload, item)
	if !ok {
		return
	}
	if rawItem != nil {
		// Upstream response items are sanitized once here; recordRawItem
		// still owns the single detached copy for turn storage.
		rawItem = responsesWebsocketReplaySanitizedBytes(rawItem)
	}
	t.recordRawItem(item.Get("type").String(), item.Get("call_id").String(), rawItem)
}

func (t *responsesWebsocketToolCacheTurn) recordInputItem(item responsesWebsocketInputItem) {
	if t == nil {
		return
	}
	t.recordRawItem(item.itemType, item.callID, item.raw)
}

func (t *responsesWebsocketToolCacheTurn) stageRawItem(callID string, rawItem []byte, isOutput bool) {
	if t == nil {
		return
	}
	callID = strings.Clone(strings.TrimSpace(callID))
	if callID == "" || len(bytes.TrimSpace(rawItem)) == 0 {
		return
	}
	if isOutput {
		if existing, exists := t.outputs[callID]; exists && bytes.Equal(existing, rawItem) {
			return
		}
		if t.outputs == nil {
			t.outputs = make(map[string]json.RawMessage)
		}
		if _, exists := t.outputs[callID]; !exists {
			t.outputOrder = append(t.outputOrder, callID)
		}
		t.outputs[callID] = append(json.RawMessage(nil), rawItem...)
		delete(t.outputDeletes, callID)
		return
	}
	if existing, exists := t.calls[callID]; exists && bytes.Equal(existing, rawItem) {
		return
	}
	if t.calls == nil {
		t.calls = make(map[string]json.RawMessage)
	}
	if _, exists := t.calls[callID]; !exists {
		t.callOrder = append(t.callOrder, callID)
	}
	t.calls[callID] = append(json.RawMessage(nil), rawItem...)
	delete(t.callDeletes, callID)
}

func (t *responsesWebsocketToolCacheTurn) stageDelete(callID string, isOutput bool) {
	if t == nil {
		return
	}
	callID = strings.Clone(strings.TrimSpace(callID))
	if callID == "" {
		return
	}
	if isOutput {
		delete(t.outputs, callID)
		if t.outputDeletes == nil {
			t.outputDeletes = make(map[string]struct{})
		}
		t.outputDeletes[callID] = struct{}{}
		return
	}
	delete(t.calls, callID)
	if t.callDeletes == nil {
		t.callDeletes = make(map[string]struct{})
	}
	t.callDeletes[callID] = struct{}{}
}

func (t *responsesWebsocketToolCacheTurn) recordRawItem(itemType string, callID string, rawItem []byte) {
	if t == nil || (!isResponsesToolCallOutputType(itemType) && !isResponsesToolCallType(itemType)) {
		return
	}
	callID = strings.TrimSpace(callID)
	if callID == "" || len(bytes.TrimSpace(rawItem)) == 0 {
		return
	}
	isOutput := isResponsesToolCallOutputType(itemType)
	outputCache, callCache := t.targetCaches()
	targetCache := callCache
	if isOutput {
		targetCache = outputCache
	}
	if limit := targetCache.effectiveSessionByteLimit(); limit > 0 && len(rawItem) > limit {
		t.stageDelete(callID, isOutput)
		return
	}
	t.stageRawItem(callID, rawItem, isOutput)
}

func (t *responsesWebsocketToolCacheTurn) commit() {
	if t == nil || t.sessionKey == "" {
		return
	}
	if len(t.outputs) == 0 && len(t.outputDeletes) == 0 && len(t.calls) == 0 && len(t.callDeletes) == 0 {
		t.outputOrder = nil
		t.callOrder = nil
		return
	}
	outputCache, callCache := t.targetCaches()
	usesGlobal := outputCache == defaultWebsocketToolOutputCache || callCache == defaultWebsocketToolCallCache
	if usesGlobal {
		defaultWebsocketToolCacheTransactionMu.Lock()
		defer defaultWebsocketToolCacheTransactionMu.Unlock()
	}
	if outputCache != nil && (len(t.outputs) > 0 || len(t.outputDeletes) > 0) {
		outputCache.commitTurnBatch(t.sessionKey, t.outputOrder, t.outputs, t.outputDeletes)
	}
	if callCache != nil && (len(t.calls) > 0 || len(t.callDeletes) > 0) {
		callCache.commitTurnBatch(t.sessionKey, t.callOrder, t.calls, t.callDeletes)
	}
	t.outputs = nil
	t.outputOrder = nil
	t.outputDeletes = nil
	t.calls = nil
	t.callOrder = nil
	t.callDeletes = nil
}

func repairResponsesWebsocketToolCalls(sessionKey string, payload []byte) []byte {
	return repairResponsesWebsocketToolCallsWithCaches(defaultWebsocketToolOutputCache, defaultWebsocketToolCallCache, sessionKey, payload)
}

func repairResponsesWebsocketToolCallsWithoutRecording(sessionKey string, payload []byte) []byte {
	defaultWebsocketToolCacheTransactionMu.RLock()
	defer defaultWebsocketToolCacheTransactionMu.RUnlock()
	return repairResponsesWebsocketToolCallsWithCachesMode(defaultWebsocketToolOutputCache, defaultWebsocketToolCallCache, sessionKey, payload, false, nil)
}

func prepareResponsesWebsocketFallbackTurn(sessionKey string, payload []byte) ([]byte, *responsesWebsocketToolCacheTurn) {
	return prepareResponsesWebsocketFallbackTurnWithCaches(
		defaultWebsocketToolOutputCache,
		defaultWebsocketToolCallCache,
		sessionKey,
		payload,
	)
}

func prepareResponsesWebsocketFallbackTurnWithCaches(
	outputCache, callCache *websocketToolOutputCache,
	sessionKey string,
	payload []byte,
) ([]byte, *responsesWebsocketToolCacheTurn) {
	turn := newResponsesWebsocketToolCacheTurnWithCaches(sessionKey, outputCache, callCache)
	usesGlobal := outputCache == defaultWebsocketToolOutputCache || callCache == defaultWebsocketToolCallCache
	if usesGlobal {
		defaultWebsocketToolCacheTransactionMu.RLock()
		defer defaultWebsocketToolCacheTransactionMu.RUnlock()
	}
	payload = repairResponsesWebsocketToolCallsWithCachesMode(
		outputCache,
		callCache,
		sessionKey,
		payload,
		false,
		turn,
	)
	return payload, turn
}

func repairResponsesWebsocketToolCallsWithCache(cache *websocketToolOutputCache, sessionKey string, payload []byte) []byte {
	return repairResponsesWebsocketToolCallsWithCaches(cache, nil, sessionKey, payload)
}

func repairResponsesWebsocketToolCallsWithCaches(outputCache, callCache *websocketToolOutputCache, sessionKey string, payload []byte) []byte {
	return repairResponsesWebsocketToolCallsWithCachesMode(outputCache, callCache, sessionKey, payload, true, nil)
}

func repairResponsesWebsocketToolCallsWithCachesMode(
	outputCache, callCache *websocketToolOutputCache,
	sessionKey string,
	payload []byte,
	record bool,
	turn *responsesWebsocketToolCacheTurn,
) []byte {
	if len(payload) == 0 {
		return payload
	}

	input, previousResponseID, ok := parseResponsesWebsocketRepairRequest(payload)
	if !ok {
		return payload
	}
	items, rawItems, ok := parseResponsesWebsocketInputItemsNoCopy(payload, input)
	if !ok {
		return payload
	}

	sessionKey = strings.TrimSpace(sessionKey)
	repairEnabled := sessionKey != "" && outputCache != nil
	updatedItems, errRepair := repairResponsesToolCallItems(
		outputCache,
		callCache,
		sessionKey,
		items,
		repairEnabled && responsesWebsocketMetadataString(previousResponseID) != "",
		record && repairEnabled,
		turn,
		repairEnabled,
	)
	if errRepair != nil || responsesWebsocketInputItemsEqualRaw(updatedItems, rawItems) {
		return payload
	}

	updatedRaw, errMarshal := marshalResponsesWebsocketInputItems(updatedItems)
	if errMarshal != nil {
		return payload
	}
	updated, ok := replaceResponsesWebsocketRawResult(payload, input, []byte(updatedRaw))
	if !ok {
		return payload
	}
	return updated
}

func parseResponsesWebsocketRepairRequest(payload []byte) (ojson.Result, json.RawMessage, bool) {
	if !json.Valid(payload) {
		return ojson.Result{}, nil, false
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	if !root.IsObject() {
		return ojson.Result{}, nil, false
	}

	var input ojson.Result
	var previousResponseID json.RawMessage
	inputFound := false
	valid := true
	root.ForEach(func(key, value ojson.Result) bool {
		switch {
		case strings.EqualFold(key.String(), "input"):
			if !value.IsArray() && strings.TrimSpace(value.Raw) != "null" {
				valid = false
				return false
			}
			input = value
			inputFound = true
		case strings.EqualFold(key.String(), "previous_response_id"):
			var ok bool
			previousResponseID, ok = responsesWebsocketRawMessageForResult(payload, value)
			if !ok {
				valid = false
				return false
			}
		}
		return true
	})
	if !valid || !inputFound || !input.IsArray() {
		return ojson.Result{}, nil, false
	}
	return input, previousResponseID, true
}

func replaceResponsesWebsocketRawResult(payload []byte, result ojson.Result, replacement []byte) ([]byte, bool) {
	if result.Index < 0 || result.Index > len(payload) || len(result.Raw) > len(payload)-result.Index {
		return nil, false
	}
	updated := make([]byte, 0, len(payload)-len(result.Raw)+len(replacement))
	updated = append(updated, payload[:result.Index]...)
	updated = append(updated, replacement...)
	updated = append(updated, payload[result.Index+len(result.Raw):]...)
	return updated, true
}

func parseResponsesWebsocketInputItemsNoCopy(payload []byte, input ojson.Result) ([]responsesWebsocketInputItem, []json.RawMessage, bool) {
	var items []responsesWebsocketInputItem
	var rawItems []json.RawMessage
	valid := true
	input.ForEach(func(_, itemResult ojson.Result) bool {
		rawItem, ok := responsesWebsocketRawMessageForResult(payload, itemResult)
		if !ok {
			valid = false
			return false
		}
		item, errItem := parseResponsesWebsocketInputItem(rawItem)
		if errItem != nil {
			valid = false
			return false
		}
		items = append(items, item)
		rawItems = append(rawItems, rawItem)
		return true
	})
	if !valid {
		return nil, nil, false
	}
	return items, rawItems, true
}

func responsesWebsocketRawMessageForResult(payload []byte, result ojson.Result) (json.RawMessage, bool) {
	if result.Index < 0 || result.Index > len(payload) || len(result.Raw) > len(payload)-result.Index {
		return nil, false
	}
	return payload[result.Index : result.Index+len(result.Raw)], true
}

func repairResponsesToolCallItems(
	outputCache, callCache *websocketToolOutputCache,
	sessionKey string,
	items []responsesWebsocketInputItem,
	allowOrphanOutputs bool,
	record bool,
	turn *responsesWebsocketToolCacheTurn,
	repairEnabled bool,
) ([]responsesWebsocketInputItem, error) {
	if !repairEnabled {
		return dedupeResponsesWebsocketInputItems(items), nil
	}

	// First pass: remember which call_ids have calls and outputs in this payload.
	outputPresent := make(map[string]struct{}, len(items))
	callPresent := make(map[string]struct{}, len(items))
	for _, item := range items {
		switch {
		case isResponsesToolCallOutputType(item.itemType):
			if item.callID != "" {
				outputPresent[item.callID] = struct{}{}
			}
		case isResponsesToolCallType(item.itemType):
			if item.callID != "" {
				callPresent[item.callID] = struct{}{}
			}
		}
	}

	if turn != nil {
		outputCache.stageInputItems(sessionKey, items, isResponsesToolCallOutputType, turn, true)
		if callCache != nil {
			callCache.stageInputItems(sessionKey, items, isResponsesToolCallType, turn, false)
		} else {
			for _, item := range items {
				if isResponsesToolCallType(item.itemType) {
					turn.recordInputItem(item)
				}
			}
		}
	} else if record {
		outputCache.recordInputItems(sessionKey, items, isResponsesToolCallOutputType)
		if callCache != nil {
			callCache.recordInputItems(sessionKey, items, isResponsesToolCallType)
		}
	}

	filtered := make([]responsesWebsocketInputItem, 0, len(items))
	insertedCalls := make(map[string]struct{}, len(items))
	for _, item := range items {
		if isResponsesToolCallOutputType(item.itemType) {
			if item.callID == "" {
				// Codex sends standalone named results for heartbeat and delegation
				// input. These intentionally have no preceding call or call_id.
				name := ojson.GetBytesNoCopy(item.raw, "name")
				if item.itemType == "function_call_output" && name.Type == ojson.String && strings.TrimSpace(name.String()) != "" {
					filtered = append(filtered, item)
				}
				continue
			}

			if _, ok := callPresent[item.callID]; ok {
				filtered = append(filtered, item)
				continue
			}

			if allowOrphanOutputs {
				filtered = append(filtered, item)
				continue
			}

			if callCache != nil {
				if cached, ok := callCache.get(sessionKey, item.callID); ok {
					if _, already := insertedCalls[item.callID]; !already {
						cachedItem, errCached := parseResponsesWebsocketInputItem(cached)
						if errCached != nil {
							return nil, errCached
						}
						filtered = append(filtered, cachedItem)
						insertedCalls[item.callID] = struct{}{}
						callPresent[item.callID] = struct{}{}
					}
					filtered = append(filtered, item)
					continue
				}
			}

			// Drop orphaned function_call_output items; upstream rejects transcripts with missing calls.
			continue
		}
		if !isResponsesToolCallType(item.itemType) {
			filtered = append(filtered, item)
			continue
		}

		if item.callID == "" {
			// Upstream rejects tool calls without a call_id; drop it.
			continue
		}

		if _, ok := outputPresent[item.callID]; ok {
			filtered = append(filtered, item)
			continue
		}

		if allowOrphanOutputs {
			filtered = append(filtered, item)
			continue
		}

		if cached, ok := outputCache.get(sessionKey, item.callID); ok {
			cachedItem, errCached := parseResponsesWebsocketInputItem(cached)
			if errCached != nil {
				return nil, errCached
			}
			filtered = append(filtered, item, cachedItem)
			outputPresent[item.callID] = struct{}{}
			continue
		}

		// Drop orphaned function_call items; upstream rejects transcripts with missing outputs.
	}

	return dedupeResponsesWebsocketInputItems(filtered), nil
}

func responsesWebsocketInputItemsEqualRaw(items []responsesWebsocketInputItem, rawItems []json.RawMessage) bool {
	if len(items) != len(rawItems) {
		return false
	}
	for index := range items {
		if !bytes.Equal(items[index].raw, rawItems[index]) {
			return false
		}
	}
	return true
}

func recordResponsesWebsocketToolCallsFromPayload(sessionKey string, payload []byte) {
	recordResponsesWebsocketToolCallsFromPayloadWithCache(defaultWebsocketToolCallCache, sessionKey, payload)
}

func recordResponsesWebsocketToolCallsFromPayloadWithCache(cache *websocketToolOutputCache, sessionKey string, payload []byte) {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" || cache == nil || len(payload) == 0 {
		return
	}

	eventType := strings.TrimSpace(util.GetGJSONBytesNoCopy(payload, "type").String())
	switch eventType {
	case "response.completed":
		output := util.GetGJSONBytesNoCopy(payload, "response.output")
		if !output.Exists() || !output.IsArray() {
			return
		}
		output.ForEach(func(_, item ojson.Result) bool {
			if !isCompleteResponsesWebsocketToolCall(item) {
				return true
			}
			rawItem, ok := responsesWebsocketRawMessageForResult(payload, item)
			if !ok {
				return false
			}
			rawItem = responsesWebsocketReplaySanitizedBytes(rawItem)
			callID := strings.TrimSpace(item.Get("call_id").String())
			cache.record(sessionKey, callID, rawItem)
			return true
		})
	case "response.output_item.added", "response.output_item.done":
		item := util.GetGJSONBytesNoCopy(payload, "item")
		if !isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		rawItem, ok := responsesWebsocketRawMessageForResult(payload, item)
		if !ok {
			return
		}
		rawItem = responsesWebsocketReplaySanitizedBytes(rawItem)
		callID := strings.TrimSpace(item.Get("call_id").String())
		cache.record(sessionKey, callID, rawItem)
	}
}

func isResponsesToolCallType(itemType string) bool {
	switch strings.TrimSpace(itemType) {
	case "function_call", "custom_tool_call":
		return true
	default:
		return false
	}
}

func isResponsesToolCallOutputType(itemType string) bool {
	switch strings.TrimSpace(itemType) {
	case "function_call_output", "custom_tool_call_output":
		return true
	default:
		return false
	}
}
