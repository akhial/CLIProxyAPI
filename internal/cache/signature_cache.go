package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	log "github.com/sirupsen/logrus"
)

// SignatureEntry holds a cached thinking signature with timestamp
type SignatureEntry struct {
	Signature string
	Timestamp time.Time
}

const (
	// SignatureCacheTTL is the default lifetime for cached thought signatures
	// and Antigravity thought-signature ownership leases.
	SignatureCacheTTL = 7 * 24 * time.Hour

	// SignatureTextHashLen is the length of the hash key (16 hex chars = 64-bit key space)
	SignatureTextHashLen = 16

	// MinValidSignatureLen is the minimum length for a signature to be considered valid
	MinValidSignatureLen = 50

	// CacheCleanupInterval controls how often stale entries are purged
	CacheCleanupInterval = 10 * time.Minute

	// SignatureCacheMaxEntries bounds the total number of entries retained in
	// the in-memory signature cache across all scopes and model groups.
	SignatureCacheMaxEntries = 50000

	// SignatureCacheMaxBytes bounds the approximate total memory (bytes)
	// retained in the in-memory signature cache across all scopes and groups.
	SignatureCacheMaxBytes = 64 << 20

	// signatureCacheCompactMinPeak is the minimum historical map size before a
	// group's backing map is rebuilt after shrinking so Go GC can reclaim buckets.
	signatureCacheCompactMinPeak = 64

	// signatureEntryOverheadBytes estimates per-entry Go map and struct overhead.
	signatureEntryOverheadBytes = 64
)

// signatureCache stores signatures by credential scope and model group -> textHash -> SignatureEntry
var signatureCache sync.Map

var (
	signatureCacheNow          = time.Now
	signatureCacheMaxEntries   = SignatureCacheMaxEntries
	signatureCacheMaxBytes     = SignatureCacheMaxBytes
	signatureCacheTotalEntries atomic.Int64
	signatureCacheTotalBytes   atomic.Int64
	signatureCacheEvictMu      sync.Mutex
)

type signatureCacheScopeContextKey struct{}

type signatureCacheScopeValue struct {
	scope string
	bound bool
}

// WithSignatureCacheScope isolates signature recovery to one upstream credential.
func WithSignatureCacheScope(ctx context.Context, scope string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, signatureCacheScopeContextKey{}, signatureCacheScopeValue{
		scope: strings.TrimSpace(scope),
		bound: true,
	})
}

// SignatureCacheScope returns the bound upstream credential signature scope on ctx.
func SignatureCacheScope(ctx context.Context) (string, bool) {
	return signatureCacheScope(ctx)
}

func signatureCacheScope(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	value, ok := ctx.Value(signatureCacheScopeContextKey{}).(signatureCacheScopeValue)
	return value.scope, ok && value.bound
}

// RequireSignatureCacheScope prevents unscoped legacy fallback on security-sensitive paths.
func RequireSignatureCacheScope(ctx context.Context) context.Context {
	if _, bound := signatureCacheScope(ctx); bound {
		return ctx
	}
	return WithSignatureCacheScope(ctx, "")
}

func signatureCacheGroupKey(modelName, scope string) string {
	groupKey := GetModelGroup(modelName)
	if scope == "" {
		return groupKey
	}
	return homekv.HashKeyPart(scope) + "\x00" + groupKey
}

// cacheCleanupOnce ensures the background cleanup goroutine starts only once
var cacheCleanupOnce sync.Once

type signatureKVClient interface {
	KVGet(ctx context.Context, key string) ([]byte, bool, error)
	KVSet(ctx context.Context, key string, value []byte, opts homekv.KVSetOptions) (bool, error)
	KVDel(ctx context.Context, keys ...string) (int64, error)
	KVExpire(ctx context.Context, key string, ttl time.Duration) (bool, error)
}

var currentSignatureKVClient = func() (signatureKVClient, bool, error) {
	return homekv.CurrentKVClient()
}

// groupCache is the inner map type
type groupCache struct {
	mu         sync.RWMutex
	entries    map[string]SignatureEntry
	peakLen    int
	totalBytes int64
	deleted    bool
}

func signatureEntryBytes(textHash, signature string) int64 {
	return int64(len(textHash) + len(signature) + signatureEntryOverheadBytes)
}

func addClampedAtomicInt64(counter *atomic.Int64, delta int64) {
	if delta == 0 {
		return
	}
	if delta > 0 {
		counter.Add(delta)
		return
	}
	for {
		cur := counter.Load()
		next := cur + delta
		if next < 0 {
			next = 0
		}
		if counter.CompareAndSwap(cur, next) {
			return
		}
	}
}

// compactLocked rebuilds the backing map when live entries drop to <=25% of
// peakLen so Go's GC can reclaim dead map buckets that delete() never frees.
func (sc *groupCache) compactLocked() {
	curLen := len(sc.entries)
	if curLen == 0 {
		sc.entries = make(map[string]SignatureEntry)
		sc.peakLen = 0
		sc.totalBytes = 0
		return
	}
	if sc.peakLen >= signatureCacheCompactMinPeak && curLen*4 <= sc.peakLen {
		compacted := make(map[string]SignatureEntry, curLen)
		for k, v := range sc.entries {
			compacted[k] = v
		}
		sc.entries = compacted
		sc.peakLen = curLen
	}
}

// hashText creates a stable, Unicode-safe key from text content
func hashText(text string) string {
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])[:SignatureTextHashLen]
}

// getOrCreateGroupCache gets or creates a cache bucket for a model group
func getOrCreateGroupCache(groupKey string) *groupCache {
	// Start background cleanup on first access
	cacheCleanupOnce.Do(startCacheCleanup)

	if val, ok := signatureCache.Load(groupKey); ok {
		return val.(*groupCache)
	}
	sc := &groupCache{entries: make(map[string]SignatureEntry)}
	actual, _ := signatureCache.LoadOrStore(strings.Clone(groupKey), sc)
	return actual.(*groupCache)
}

// startCacheCleanup launches a background goroutine that periodically
// removes caches where all entries have expired.
func startCacheCleanup() {
	go func() {
		ticker := time.NewTicker(CacheCleanupInterval)
		defer ticker.Stop()
		for range ticker.C {
			purgeExpiredCaches()
		}
	}()
}

// purgeExpiredCaches removes caches with no valid (non-expired) entries.
func purgeExpiredCaches() {
	now := signatureCacheNow()
	ttl := ThoughtSignatureTTL()
	signatureCache.Range(func(key, value any) bool {
		sc := value.(*groupCache)
		sc.mu.Lock()
		if sc.deleted {
			sc.mu.Unlock()
			return true
		}
		var removedEntries int64
		var removedBytes int64
		// Remove expired entries
		for k, entry := range sc.entries {
			if now.Sub(entry.Timestamp) > ttl {
				size := signatureEntryBytes(k, entry.Signature)
				delete(sc.entries, k)
				removedEntries++
				removedBytes += size
			}
		}
		if removedEntries > 0 {
			sc.totalBytes -= removedBytes
			if sc.totalBytes < 0 {
				sc.totalBytes = 0
			}
			addClampedAtomicInt64(&signatureCacheTotalEntries, -removedEntries)
			addClampedAtomicInt64(&signatureCacheTotalBytes, -removedBytes)
		}
		// Remove cache bucket while holding the lock to prevent TOCTOU eviction.
		if len(sc.entries) == 0 && !sc.deleted {
			sc.deleted = true
			sc.entries = nil
			sc.peakLen = 0
			sc.totalBytes = 0
			signatureCache.CompareAndDelete(key, sc)
		} else if removedEntries > 0 {
			sc.compactLocked()
		}
		sc.mu.Unlock()
		return true
	})
	purgeExpiredCodexReasoningReplayCache(now)
	purgeExpiredXAIReasoningReplayCache(now)
	purgeExpiredAntigravityReasoningReplayCache(now)
	purgeExpiredKimiThinkingReplayCache(now)
	purgeExpiredClaudeThinkingReplayCache(now)
	purgeExpiredClaudeWebSearchResultCache(now)
}

func evictSignatureCacheIfNeeded() {
	signatureCacheEvictMu.Lock()
	defer signatureCacheEvictMu.Unlock()

	maxEntries := int64(signatureCacheMaxEntries)
	maxBytes := int64(signatureCacheMaxBytes)
	overEntries := maxEntries > 0 && signatureCacheTotalEntries.Load() > maxEntries
	overBytes := maxBytes > 0 && signatureCacheTotalBytes.Load() > maxBytes
	if !overEntries && !overBytes {
		return
	}

	now := signatureCacheNow()
	ttl := ThoughtSignatureTTL()

	type evictCandidate struct {
		groupKey  any
		sc        *groupCache
		textHash  string
		timestamp time.Time
		size      int64
	}
	var candidates []evictCandidate
	var observedEntries int64
	var observedBytes int64

	signatureCache.Range(func(key, value any) bool {
		sc := value.(*groupCache)
		sc.mu.Lock()
		if sc.deleted {
			sc.mu.Unlock()
			return true
		}
		var expiredEntries int64
		var expiredBytes int64
		var liveBytes int64
		for k, entry := range sc.entries {
			size := signatureEntryBytes(k, entry.Signature)
			if now.Sub(entry.Timestamp) > ttl {
				delete(sc.entries, k)
				expiredEntries++
				expiredBytes += size
				continue
			}
			liveBytes += size
			candidates = append(candidates, evictCandidate{
				groupKey:  key,
				sc:        sc,
				textHash:  k,
				timestamp: entry.Timestamp,
				size:      size,
			})
		}
		if expiredEntries > 0 {
			addClampedAtomicInt64(&signatureCacheTotalEntries, -expiredEntries)
			addClampedAtomicInt64(&signatureCacheTotalBytes, -expiredBytes)
		}
		if len(sc.entries) == 0 {
			sc.deleted = true
			sc.entries = nil
			sc.peakLen = 0
			sc.totalBytes = 0
			signatureCache.CompareAndDelete(key, sc)
			sc.mu.Unlock()
			return true
		}
		sc.totalBytes = liveBytes
		if expiredEntries > 0 {
			sc.compactLocked()
		}
		observedEntries += int64(len(sc.entries))
		observedBytes += liveBytes
		sc.mu.Unlock()
		return true
	})

	overEntries = maxEntries > 0 && observedEntries > maxEntries
	overBytes = maxBytes > 0 && observedBytes > maxBytes
	if !overEntries && !overBytes {
		return
	}

	targetEntries := maxEntries
	if overEntries {
		targetEntries = maxEntries - maxEntries/10
		if targetEntries < 1 {
			targetEntries = 1
		}
	}
	targetBytes := maxBytes
	if overBytes {
		targetBytes = maxBytes - maxBytes/10
		if targetBytes < 1 {
			targetBytes = 1
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].timestamp.Before(candidates[j].timestamp)
	})

	type groupVictims struct {
		groupKey any
		hashes   []string
	}
	byGroup := make(map[*groupCache]*groupVictims)
	remainingEntries := observedEntries
	remainingBytes := observedBytes
	for _, cand := range candidates {
		needMoreEntries := maxEntries > 0 && remainingEntries > targetEntries
		needMoreBytes := maxBytes > 0 && remainingBytes > targetBytes
		if !needMoreEntries && !needMoreBytes {
			break
		}
		// Keep the newest entry when it alone fits within the configured caps.
		if remainingEntries <= 1 && (maxEntries <= 0 || 1 <= maxEntries) && (maxBytes <= 0 || remainingBytes <= maxBytes) {
			break
		}
		gv, ok := byGroup[cand.sc]
		if !ok {
			gv = &groupVictims{groupKey: cand.groupKey}
			byGroup[cand.sc] = gv
		}
		gv.hashes = append(gv.hashes, cand.textHash)
		remainingEntries--
		remainingBytes -= cand.size
	}

	for sc, gv := range byGroup {
		sc.mu.Lock()
		if sc.deleted {
			sc.mu.Unlock()
			continue
		}
		var removedEntries int64
		var removedBytes int64
		for _, textHash := range gv.hashes {
			if entry, exists := sc.entries[textHash]; exists {
				size := signatureEntryBytes(textHash, entry.Signature)
				delete(sc.entries, textHash)
				removedEntries++
				removedBytes += size
			}
		}
		if removedEntries > 0 {
			sc.totalBytes -= removedBytes
			if sc.totalBytes < 0 {
				sc.totalBytes = 0
			}
			addClampedAtomicInt64(&signatureCacheTotalEntries, -removedEntries)
			addClampedAtomicInt64(&signatureCacheTotalBytes, -removedBytes)
		}
		if len(sc.entries) == 0 && !sc.deleted {
			sc.deleted = true
			sc.entries = nil
			sc.peakLen = 0
			sc.totalBytes = 0
			signatureCache.CompareAndDelete(gv.groupKey, sc)
		} else if removedEntries > 0 {
			sc.compactLocked()
		}
		sc.mu.Unlock()
	}
}

// CacheSignature stores a thinking signature for a given model group and text.
// Used for Claude models that require signed thinking blocks in multi-turn conversations.
func CacheSignature(modelName, text, signature string) {
	CacheSignatureBestEffort(context.Background(), modelName, text, signature)
}

// CacheSignatureBestEffort stores a thinking signature for completed response paths.
func CacheSignatureBestEffort(ctx context.Context, modelName, text, signature string) bool {
	if text == "" || signature == "" {
		return false
	}
	if len(signature) < MinValidSignatureLen {
		return false
	}
	scope, scopeBound := signatureCacheScope(ctx)
	if scopeBound && scope == "" {
		return false
	}

	if client, homeMode, errClient := currentSignatureKVClient(); homeMode {
		if errClient != nil {
			log.Errorf("home kv best-effort signature set failed prefix=cpa:signature:*: %v", errClient)
			return false
		}
		written, errSet := client.KVSet(ctx, signatureKVKeyScoped(modelName, scope, text), []byte(signature), homekv.KVSetOptions{EX: ThoughtSignatureTTL()})
		if errSet != nil {
			log.Errorf("home kv best-effort signature set failed prefix=cpa:signature:*: %v", errSet)
			return false
		}
		return written
	}

	groupKey := signatureCacheGroupKey(modelName, scope)
	textHash := hashText(text)
	clonedSignature := strings.Clone(signature)
	newSize := signatureEntryBytes(textHash, clonedSignature)
	if maxBytes := int64(signatureCacheMaxBytes); maxBytes > 0 && newSize > maxBytes {
		return false
	}
	now := signatureCacheNow()
	for {
		sc := getOrCreateGroupCache(groupKey)
		sc.mu.Lock()
		if sc.deleted {
			sc.mu.Unlock()
			continue
		}
		if old, exists := sc.entries[textHash]; exists {
			deltaBytes := newSize - signatureEntryBytes(textHash, old.Signature)
			sc.entries[textHash] = SignatureEntry{
				Signature: clonedSignature,
				Timestamp: now,
			}
			sc.totalBytes += deltaBytes
			if sc.totalBytes < 0 {
				sc.totalBytes = 0
			}
			addClampedAtomicInt64(&signatureCacheTotalBytes, deltaBytes)
		} else {
			sc.entries[textHash] = SignatureEntry{
				Signature: clonedSignature,
				Timestamp: now,
			}
			sc.totalBytes += newSize
			if len(sc.entries) > sc.peakLen {
				sc.peakLen = len(sc.entries)
			}
			signatureCacheTotalEntries.Add(1)
			signatureCacheTotalBytes.Add(newSize)
		}
		sc.mu.Unlock()
		if (signatureCacheMaxEntries > 0 && signatureCacheTotalEntries.Load() > int64(signatureCacheMaxEntries)) ||
			(signatureCacheMaxBytes > 0 && signatureCacheTotalBytes.Load() > int64(signatureCacheMaxBytes)) {
			evictSignatureCacheIfNeeded()
		}
		return true
	}
}

// GetCachedSignature retrieves a legacy, unscoped signature for compatibility callers.
func GetCachedSignature(modelName, text string) string {
	signature, errSignature := getCachedSignatureRequired(context.Background(), modelName, text, true)
	if errSignature != nil {
		return ""
	}
	return signature
}

// GetCachedSignatureRequired retrieves a scoped signature for request-time paths.
func GetCachedSignatureRequired(ctx context.Context, modelName, text string) (string, error) {
	return getCachedSignatureRequired(ctx, modelName, text, false)
}

func getCachedSignatureRequired(ctx context.Context, modelName, text string, allowLegacyScope bool) (string, error) {
	scope, scopeBound := signatureCacheScope(ctx)
	modelGroup := GetModelGroup(modelName)
	if scopeBound && scope == "" && !allowLegacyScope {
		if modelGroup == "gemini" {
			return "skip_thought_signature_validator", nil
		}
		return "", nil
	}
	groupKey := signatureCacheGroupKey(modelName, scope)

	if text == "" {
		if modelGroup == "gemini" {
			return "skip_thought_signature_validator", nil
		}
		return "", nil
	}

	if client, homeMode, errClient := currentSignatureKVClient(); homeMode {
		if errClient != nil {
			return "", errClient
		}
		key := signatureKVKeyScoped(modelName, scope, text)
		raw, found, errGet := client.KVGet(ctx, key)
		if errGet != nil {
			return "", errGet
		}
		if !found {
			if modelGroup == "gemini" {
				return "skip_thought_signature_validator", nil
			}
			return "", nil
		}
		if _, errExpire := client.KVExpire(ctx, key, ThoughtSignatureTTL()); errExpire != nil {
			return "", errExpire
		}
		return string(raw), nil
	}

	val, ok := signatureCache.Load(groupKey)
	if !ok {
		if modelGroup == "gemini" {
			return "skip_thought_signature_validator", nil
		}
		return "", nil
	}
	sc := val.(*groupCache)

	textHash := hashText(text)

	now := signatureCacheNow()

	sc.mu.Lock()
	entry, exists := sc.entries[textHash]
	if !exists {
		sc.mu.Unlock()
		if modelGroup == "gemini" {
			return "skip_thought_signature_validator", nil
		}
		return "", nil
	}
	if now.Sub(entry.Timestamp) > ThoughtSignatureTTL() {
		removedSize := signatureEntryBytes(textHash, entry.Signature)
		delete(sc.entries, textHash)
		sc.totalBytes -= removedSize
		if sc.totalBytes < 0 {
			sc.totalBytes = 0
		}
		addClampedAtomicInt64(&signatureCacheTotalEntries, -1)
		addClampedAtomicInt64(&signatureCacheTotalBytes, -removedSize)
		if len(sc.entries) == 0 && !sc.deleted {
			sc.deleted = true
			sc.entries = nil
			sc.peakLen = 0
			sc.totalBytes = 0
			signatureCache.CompareAndDelete(groupKey, sc)
		} else {
			sc.compactLocked()
		}
		sc.mu.Unlock()
		if modelGroup == "gemini" {
			return "skip_thought_signature_validator", nil
		}
		return "", nil
	}

	// Refresh TTL on access (sliding expiration).
	entry.Timestamp = now
	sc.entries[textHash] = entry
	sc.mu.Unlock()

	return entry.Signature, nil
}

// ClearSignatureCache clears signature cache for a specific model group or all groups.
func ClearSignatureCache(modelName string) {
	deleteGroup := func(key, value any) {
		sc, ok := value.(*groupCache)
		if !ok {
			signatureCache.Delete(key)
			return
		}
		sc.mu.Lock()
		if !sc.deleted {
			removedEntries := int64(len(sc.entries))
			removedBytes := sc.totalBytes
			sc.deleted = true
			sc.entries = nil
			sc.peakLen = 0
			sc.totalBytes = 0
			signatureCache.CompareAndDelete(key, sc)
			addClampedAtomicInt64(&signatureCacheTotalEntries, -removedEntries)
			addClampedAtomicInt64(&signatureCacheTotalBytes, -removedBytes)
		}
		sc.mu.Unlock()
	}
	if modelName == "" {
		signatureCache.Range(func(key, value any) bool {
			deleteGroup(key, value)
			return true
		})
		return
	}
	groupKey := GetModelGroup(modelName)
	signatureCache.Range(func(key, value any) bool {
		cacheKey, ok := key.(string)
		if ok && (cacheKey == groupKey || strings.HasSuffix(cacheKey, "\x00"+groupKey)) {
			deleteGroup(key, value)
		}
		return true
	})
}

// DeleteCachedSignatureRequired removes one exact cached signature.
func DeleteCachedSignatureRequired(ctx context.Context, modelName, text string) error {
	if text == "" {
		return nil
	}
	scope, scopeBound := signatureCacheScope(ctx)
	if scopeBound && scope == "" {
		return nil
	}
	if client, homeMode, errClient := currentSignatureKVClient(); homeMode {
		if errClient != nil {
			return errClient
		}
		_, errDel := client.KVDel(ctx, signatureKVKeyScoped(modelName, scope, text))
		return errDel
	}
	groupKey := signatureCacheGroupKey(modelName, scope)
	textHash := hashText(text)
	val, ok := signatureCache.Load(groupKey)
	if !ok {
		return nil
	}
	sc := val.(*groupCache)
	sc.mu.Lock()
	if entry, exists := sc.entries[textHash]; exists {
		removedSize := signatureEntryBytes(textHash, entry.Signature)
		delete(sc.entries, textHash)
		sc.totalBytes -= removedSize
		if sc.totalBytes < 0 {
			sc.totalBytes = 0
		}
		addClampedAtomicInt64(&signatureCacheTotalEntries, -1)
		addClampedAtomicInt64(&signatureCacheTotalBytes, -removedSize)
		if len(sc.entries) == 0 && !sc.deleted {
			sc.deleted = true
			sc.entries = nil
			sc.peakLen = 0
			sc.totalBytes = 0
			signatureCache.CompareAndDelete(groupKey, sc)
		} else {
			sc.compactLocked()
		}
	} else if len(sc.entries) == 0 && !sc.deleted {
		sc.deleted = true
		sc.entries = nil
		sc.peakLen = 0
		sc.totalBytes = 0
		signatureCache.CompareAndDelete(groupKey, sc)
	}
	sc.mu.Unlock()
	return nil
}

// HasValidSignature checks if a signature is valid (non-empty and long enough)
func HasValidSignature(modelName, signature string) bool {
	return (signature != "" && len(signature) >= MinValidSignatureLen) || (signature == "skip_thought_signature_validator" && GetModelGroup(modelName) == "gemini")
}

// GetModelGroup resolves the signature cache family for modelName via
// signature.SignatureProviderFromModelName so cache bucketing stays strictly
// aligned with provider compatibility classification.
func GetModelGroup(modelName string) string {
	switch internalsignature.SignatureProviderFromModelName(modelName) {
	case internalsignature.SignatureProviderClaude:
		return "claude"
	case internalsignature.SignatureProviderGemini:
		return "gemini"
	case internalsignature.SignatureProviderGPT:
		return "gpt"
	default:
		return modelName
	}
}

func signatureKVKey(modelName, text string) string {
	return signatureKVKeyScoped(modelName, "", text)
}

func signatureKVKeyScoped(modelName, scope, text string) string {
	parts := []string{"cpa:signature"}
	if scope = strings.TrimSpace(scope); scope != "" {
		parts = append(parts, homekv.HashKeyPart(scope))
	}
	parts = append(parts, GetModelGroup(modelName), homekv.HashKeyPart(text))
	return strings.Join(parts, ":")
}

var signatureCacheEnabled atomic.Bool
var signatureBypassStrictMode atomic.Bool
var thoughtSignatureTTL atomic.Int64

func init() {
	signatureCacheEnabled.Store(true)
	signatureBypassStrictMode.Store(false)
	thoughtSignatureTTL.Store(int64(SignatureCacheTTL))
}

// SetThoughtSignatureTTL configures the global TTL for cached thought signatures
// and Antigravity thought-signature ownership leases. Non-positive values reset
// the TTL to SignatureCacheTTL, and sub-second durations are rounded up to whole
// seconds so in-memory, bbolt EX, and Home KV backends enforce identical lifetimes.
func SetThoughtSignatureTTL(ttl time.Duration) {
	if ttl <= 0 {
		ttl = SignatureCacheTTL
	} else if rem := ttl % time.Second; rem != 0 {
		ttl += time.Second - rem
	}
	previous := time.Duration(thoughtSignatureTTL.Swap(int64(ttl)))
	if previous == ttl {
		return
	}
	log.Debugf("thought signature cache TTL updated: %s -> %s", previous, ttl)
}

// ThoughtSignatureTTL returns the active global TTL for cached thought signatures
// and Antigravity thought-signature ownership leases.
func ThoughtSignatureTTL() time.Duration {
	if ttl := time.Duration(thoughtSignatureTTL.Load()); ttl > 0 {
		return ttl
	}
	return SignatureCacheTTL
}

// SetSignatureCacheEnabled switches Antigravity signature handling between cache mode and bypass mode.
func SetSignatureCacheEnabled(enabled bool) {
	previous := signatureCacheEnabled.Swap(enabled)
	if previous == enabled {
		return
	}
	if !enabled {
		log.Info("antigravity signature cache DISABLED - bypass mode active, cached signatures will not be used for request translation")
	}
}

// SignatureCacheEnabled returns whether signature cache validation is enabled.
func SignatureCacheEnabled() bool {
	return signatureCacheEnabled.Load()
}

// SetSignatureBypassStrictMode controls whether bypass mode uses strict protobuf-tree validation.
func SetSignatureBypassStrictMode(strict bool) {
	previous := signatureBypassStrictMode.Swap(strict)
	if previous == strict {
		return
	}
	if strict {
		log.Debug("antigravity bypass signature validation: strict mode (protobuf tree)")
	} else {
		log.Debug("antigravity bypass signature validation: basic mode (R/E + 0x12)")
	}
}

// SignatureBypassStrictMode returns whether bypass mode uses strict protobuf-tree validation.
func SignatureBypassStrictMode() bool {
	return signatureBypassStrictMode.Load()
}
