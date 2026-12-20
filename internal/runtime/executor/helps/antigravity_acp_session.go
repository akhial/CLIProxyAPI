package helps

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	acpTrajectorySource   = "CORTEX_TRAJECTORY_SOURCE_CLI"
	acpConversationHeader = "X-ACP-Conversation-ID"
	acpRootHeader         = "X-ACP-Root-Conversation-ID"
	acpStepHeader         = "X-ACP-Step"
	acpHostHeader         = "X-ACP-Host"

	acpTitleSystemPromptPrefix = "You are a conversation title generator."
	// acpDefaultTitleModel is the flash-lite tier native agy uses for checkpoint
	// (title) requests when the account catalog has no tieredModelIds.
	acpDefaultTitleModel = "gemini-3.5-flash-lite"

	acpSessionCacheMaxEntries    = 2048
	acpPendingPromptTTL          = 2 * time.Minute
	acpPendingPromptMaxPerPrompt = 16
)

var staticAntigravityACPModelEnums = map[string]string{
	"gemini-3.1-pro-low": "MODEL_PLACEHOLDER_M36",
}

// AntigravityACPRequestInfo holds the result of validating and classifying an
// inbound Antigravity ACP request so callers inspect the payload once.
type AntigravityACPRequestInfo struct {
	Validated bool
	IsImage   bool
	IsSearch  bool
}

// AntigravityACPRequestMeta carries envelope and header overrides for recognized
// Antigravity ACP requests. When Matched is false, upstream behavior is unchanged.
type AntigravityACPRequestMeta struct {
	Matched bool
	IsTitle bool
	// IsImage marks API-key agy's generate_image call, sent as native image_gen.
	IsImage   bool
	IsSearch  bool
	SessionID string
	UserAgent string
}

type acpPlatform struct {
	osType string
	arch   string
}

type acpPendingSession struct {
	sessionID string
	expiresAt time.Time
}

type acpSessionCorrelator struct {
	mu                   sync.Mutex
	nowFunc              func() time.Time
	convSessions         map[string]string
	convOrder            []string
	searches             map[string][]acpPendingSession
	pendingTitle         map[string][]acpPendingSession
	recentMain           map[string][]acpPendingSession
	callSeq              map[string]uint64
	callCount            map[string]int
	callSeqOrder         []string
	lastMillis           map[string]int64
	workerOS             map[string]acpPlatform
	workerOSOrd          []string
	imageTurns           map[string]acpImageTurn
	imageTurnOrd         []string
	imageTurnsNextExpiry time.Time
	roots                map[string]string
	rootOrd              []string
}

var defaultACPSessionCorrelator = newACPSessionCorrelator()

func newACPSessionCorrelator() *acpSessionCorrelator {
	return &acpSessionCorrelator{
		nowFunc:      time.Now,
		convSessions: make(map[string]string),
		searches:     make(map[string][]acpPendingSession),
		pendingTitle: make(map[string][]acpPendingSession),
		recentMain:   make(map[string][]acpPendingSession),
		callSeq:      make(map[string]uint64),
		callCount:    make(map[string]int),
		lastMillis:   make(map[string]int64),
		workerOS:     make(map[string]acpPlatform),
		imageTurns:   make(map[string]acpImageTurn),
		roots:        make(map[string]string),
	}
}

func (c *acpSessionCorrelator) now() time.Time {
	if c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}

func (c *acpSessionCorrelator) recordWorkerPlatform(caller string, p acpPlatform) {
	if caller == "" || p.osType == "" || p.arch == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.workerOS[caller]; !exists {
		caller = strings.Clone(caller)
		if len(c.workerOSOrd) >= acpSessionCacheMaxEntries {
			evict := c.workerOSOrd[0]
			c.workerOSOrd = c.workerOSOrd[1:]
			delete(c.workerOS, evict)
		}
		c.workerOSOrd = append(c.workerOSOrd, caller)
	}
	c.workerOS[caller] = p
}

func (c *acpSessionCorrelator) lookupWorkerPlatform(caller string) (acpPlatform, bool) {
	if caller == "" {
		return acpPlatform{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.workerOS[caller]
	return p, ok
}

func (c *acpSessionCorrelator) nextCall(identity string, minSeq uint64) (stamp int64, seq uint64) {
	stamp, seq, _ = c.nextIndexedCall(identity, minSeq)
	return stamp, seq
}

// nextIndexedCall also returns how many calls the conversation made before this
// one, which native agy uses as the request_id label suffix.
func (c *acpSessionCorrelator) nextIndexedCall(identity string, minSeq uint64) (stamp int64, seq uint64, index int) {
	nowMs := c.now().UnixMilli()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.callSeq[identity]; !exists {
		identity = strings.Clone(identity)
		if len(c.callSeqOrder) >= acpSessionCacheMaxEntries {
			evict := c.callSeqOrder[0]
			c.callSeqOrder = c.callSeqOrder[1:]
			delete(c.callSeq, evict)
			delete(c.callCount, evict)
			delete(c.lastMillis, evict)
		}
		c.callSeqOrder = append(c.callSeqOrder, identity)
	}
	seq = max(c.callSeq[identity]+1, minSeq)
	c.callSeq[identity] = seq
	stamp = max(nowMs, c.lastMillis[identity]+1)
	c.lastMillis[identity] = stamp
	index = c.callCount[identity]
	c.callCount[identity] = index + 1
	return stamp, seq, index
}

func (c *acpSessionCorrelator) sessionForTitle(scope, promptText string) string {
	now := c.now()
	promptKey := acpPromptKey(scope, promptText)

	c.mu.Lock()
	defer c.mu.Unlock()

	if promptKey != "" {
		if id, ok := popValidPendingLocked(c.recentMain, promptKey, now); ok {
			return id
		}
	}

	sessionID := randomACPSessionID()
	if promptKey != "" {
		pushPendingLocked(c.pendingTitle, promptKey, acpPendingSession{
			sessionID: sessionID,
			expiresAt: now.Add(acpPendingPromptTTL),
		}, now)
	}
	return sessionID
}

func (c *acpSessionCorrelator) sessionForConversation(scope, conversation, promptText string, defaultFn func() string) string {
	now := c.now()
	convKey := scope + "\x00" + conversation
	promptKey := acpPromptKey(scope, promptText)

	c.mu.Lock()
	defer c.mu.Unlock()

	if existing, ok := c.convSessions[convKey]; ok && existing != "" {
		return existing
	}

	var sessionID string
	adopted := false
	if promptKey != "" {
		if pendingID, ok := popValidPendingLocked(c.pendingTitle, promptKey, now); ok {
			sessionID = pendingID
			adopted = true
		}
	}
	if sessionID == "" {
		sessionID = defaultFn()
	}

	c.storeConvSessionLocked(convKey, sessionID)
	if !adopted && promptKey != "" {
		pushPendingLocked(c.recentMain, promptKey, acpPendingSession{
			sessionID: sessionID,
			expiresAt: now.Add(acpPendingPromptTTL),
		}, now)
	}
	return sessionID
}

func (c *acpSessionCorrelator) storeConvSessionLocked(convKey, sessionID string) {
	if _, exists := c.convSessions[convKey]; !exists {
		convKey = strings.Clone(convKey)
		if len(c.convOrder) >= acpSessionCacheMaxEntries {
			evict := c.convOrder[0]
			c.convOrder = c.convOrder[1:]
			delete(c.convSessions, evict)
		}
		c.convOrder = append(c.convOrder, convKey)
	}
	c.convSessions[convKey] = strings.Clone(sessionID)
}

func popValidPendingLocked(m map[string][]acpPendingSession, key string, now time.Time) (string, bool) {
	queue := m[key]
	for len(queue) > 0 {
		item := queue[0]
		queue[0] = acpPendingSession{}
		queue = queue[1:]
		if !item.expiresAt.Before(now) && item.sessionID != "" {
			if len(queue) == 0 {
				delete(m, key)
			} else {
				m[key] = queue
			}
			return item.sessionID, true
		}
	}
	delete(m, key)
	return "", false
}

func pushPendingLocked(m map[string][]acpPendingSession, key string, entry acpPendingSession, now time.Time) {
	if len(m) >= acpSessionCacheMaxEntries {
		for k, q := range m {
			pruned := prunePendingQueue(q, now)
			if len(pruned) == 0 {
				delete(m, k)
			} else {
				m[k] = pruned
			}
		}
		if len(m) >= acpSessionCacheMaxEntries {
			for k := range m {
				delete(m, k)
				break
			}
		}
	}
	entry.sessionID = strings.Clone(entry.sessionID)
	queue, exists := m[key]
	if !exists {
		key = strings.Clone(key)
	}
	queue = prunePendingQueue(queue, now)
	if len(queue) >= acpPendingPromptMaxPerPrompt {
		queue[0] = acpPendingSession{}
		queue = queue[1:]
	}
	m[key] = append(queue, entry)
}

func prunePendingQueue(queue []acpPendingSession, now time.Time) []acpPendingSession {
	if len(queue) == 0 {
		return nil
	}
	kept := queue[:0]
	for _, item := range queue {
		if !item.expiresAt.Before(now) && item.sessionID != "" {
			kept = append(kept, item)
		}
	}
	clear(queue[len(kept):])
	return kept
}

func acpPromptKey(scope, promptText string) string {
	trimmed := strings.TrimSpace(promptText)
	if scope == "" || trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(scope + "\x00" + trimmed))
	return hex.EncodeToString(sum[:16])
}

func randomACPSessionID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return strconv.FormatInt(int64(binary.BigEndian.Uint64(b[:])), 10)
	}
	return HashAntigravitySessionID([]byte("acp-fallback\x00" + uuid.NewString()))
}

func resolveACPUserAgent(doc *ojson.Doc, opts executor.Options, caller, authID string) string {
	if opts.Headers != nil {
		if incoming := strings.TrimSpace(opts.Headers.Get("User-Agent")); incoming != "" {
			lower := strings.ToLower(incoming)
			if strings.HasPrefix(lower, "antigravity/") && !strings.Contains(lower, "auth_method=gateway") {
				return incoming
			}
		}
	}

	platform, ok := agyPlatformFromDoc(doc)
	if ok {
		defaultACPSessionCorrelator.recordWorkerPlatform(caller, platform)
	} else if cached, hasCached := defaultACPSessionCorrelator.lookupWorkerPlatform(caller); hasCached {
		platform = cached
	} else {
		platform = acpPlatform{osType: runtime.GOOS, arch: misc.AntigravityDefaultArchForOS(runtime.GOOS)}
	}

	hostPath := ""
	if opts.Headers != nil {
		hostPath = strings.TrimSpace(opts.Headers.Get(acpHostHeader))
	}
	if hostPath == "" {
		hostPath = misc.AntigravityDefaultHostPath
	}
	return misc.AntigravityCLIUserAgentForAuth(authID, platform.osType, platform.arch, hostPath)
}

// AntigravityACPCountTokens detects whether a countTokens request comes from
// Antigravity ACP and returns the corresponding CLI User-Agent if so.
func AntigravityACPCountTokens(doc *ojson.Doc, opts executor.Options) (bool, string) {
	if doc == nil {
		return false, ""
	}
	if opts.SourceFormat != "" && opts.SourceFormat != sdktranslator.FormatGemini {
		return false, ""
	}
	caller := acpCallerKey(opts.Metadata)
	hasExplicit := opts.Headers != nil && strings.TrimSpace(opts.Headers.Get(acpConversationHeader)) != ""
	if !hasExplicit && agyConversationID(doc) == "" && !isAntigravityACPTitleRequest(doc) {
		return false, ""
	}
	return true, resolveACPUserAgent(doc, opts, caller, "")
}

// ValidateAntigravityACPRequest enforces that Antigravity serves only official
// Antigravity ACP native Gemini requests (main conversation turns, ACP title
// checkpoints, correlated tool calls, or explicit X-ACP-Conversation-ID headers).
func ValidateAntigravityACPRequest(baseModel string, req executor.Request, opts executor.Options) error {
	_, err := inspectAntigravityACPRequest(baseModel, req, opts, false)
	return err
}

// InspectAntigravityACPRequest validates an inbound Antigravity ACP request and
// classifies its image/search request kinds in a single zero-copy inspection pass.
func InspectAntigravityACPRequest(baseModel string, req executor.Request, opts executor.Options) (AntigravityACPRequestInfo, error) {
	return inspectAntigravityACPRequest(baseModel, req, opts, true)
}

func inspectAntigravityACPRequest(baseModel string, req executor.Request, opts executor.Options, checkImageOnExplicit bool) (AntigravityACPRequestInfo, error) {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(baseModel)), "gemini-") {
		return AntigravityACPRequestInfo{}, auth.NewRequestScopedError("antigravity accepts only official Antigravity ACP Gemini requests", http.StatusBadRequest)
	}
	if opts.SourceFormat != sdktranslator.FormatGemini || executor.ResponseFormatOrSource(opts) != sdktranslator.FormatGemini {
		return AntigravityACPRequestInfo{}, auth.NewRequestScopedError("antigravity accepts only official Antigravity ACP Gemini requests", http.StatusBadRequest)
	}

	headers := opts.Headers
	conversation, errConversation := acpUUIDHeader(headers, acpConversationHeader)
	if errConversation != nil {
		return AntigravityACPRequestInfo{}, errConversation
	}
	root, errRoot := acpUUIDHeader(headers, acpRootHeader)
	if errRoot != nil {
		return AntigravityACPRequestInfo{}, errRoot
	}
	steps := headers.Values(acpStepHeader)

	source := opts.OriginalRequest
	if len(source) == 0 {
		source = req.Payload
	}

	if conversation != "" {
		if len(steps) > 0 {
			if len(steps) != 1 {
				return AntigravityACPRequestInfo{}, invalidACPHeader(acpStepHeader, "must be a single nonnegative integer")
			}
			n, errStep := strconv.Atoi(strings.TrimSpace(steps[0]))
			if errStep != nil || n < 0 {
				return AntigravityACPRequestInfo{}, invalidACPHeader(acpStepHeader, "must be a single nonnegative integer")
			}
		}
		info := AntigravityACPRequestInfo{Validated: true}
		if checkImageOnExplicit && len(source) > 0 && ojson.ValidBytes(source) {
			info.IsImage = isAntigravityACPImageResult(util.ParseGJSONBytesNoCopy(source))
		}
		return info, nil
	}
	if root != "" || len(steps) != 0 {
		return AntigravityACPRequestInfo{}, invalidACPHeader(acpConversationHeader, "is required with a root or step")
	}

	if len(source) == 0 || !ojson.ValidBytes(source) {
		return AntigravityACPRequestInfo{}, auth.NewRequestScopedError("antigravity accepts only official Antigravity ACP Gemini requests", http.StatusBadRequest)
	}
	parsed := util.ParseGJSONBytesNoCopy(source)
	if agyConversationIDResult(parsed) != "" || isAntigravityACPTitleResult(parsed) {
		return AntigravityACPRequestInfo{Validated: true}, nil
	}
	caller := acpCallerKey(opts.Metadata)
	// Gateway mode can name a different Gemini model for this tool call.
	if key := acpSearchKey(parsed, caller); key != "" && defaultACPSessionCorrelator.hasSearch(key) {
		return AntigravityACPRequestInfo{Validated: true, IsSearch: true}, nil
	}
	// generate_image carries no conversation; accept it right after the
	// caller's image-generator subagent asked for it.
	if isAntigravityACPImageResult(parsed) && defaultACPSessionCorrelator.hasImageTurn(caller) {
		return AntigravityACPRequestInfo{Validated: true, IsImage: true}, nil
	}
	return AntigravityACPRequestInfo{}, auth.NewRequestScopedError("antigravity accepts only official Antigravity ACP Gemini requests", http.StatusBadRequest)
}

// ApplyAntigravityACPRequestDoc detects official Antigravity ACP Gemini requests
// (main conversation turns and title-generator calls) and aligns their envelope,
// labels, session correlation, and CLI User-Agent with direct OAuth agy ACP.
//
// Non-ACP requests are left completely untouched (Matched == false).
func ApplyAntigravityACPRequestDoc(doc *ojson.Doc, opts executor.Options, account *auth.Auth, projectID, modelName, modelEnum string) (AntigravityACPRequestMeta, error) {
	if doc == nil {
		return AntigravityACPRequestMeta{}, nil
	}
	if opts.SourceFormat != "" && opts.SourceFormat != sdktranslator.FormatGemini {
		return AntigravityACPRequestMeta{}, nil
	}
	headers := opts.Headers
	conversation, errConversation := acpUUIDHeader(headers, acpConversationHeader)
	if errConversation != nil {
		return AntigravityACPRequestMeta{}, errConversation
	}
	root, errRoot := acpUUIDHeader(headers, acpRootHeader)
	if errRoot != nil {
		return AntigravityACPRequestMeta{}, errRoot
	}
	steps := headers.Values(acpStepHeader)
	explicit := conversation != ""
	promptConversation := agyConversationID(doc)

	caller := acpCallerKey(opts.Metadata)
	if platform, ok := agyPlatformFromDoc(doc); ok {
		defaultACPSessionCorrelator.recordWorkerPlatform(caller, platform)
	}

	if !explicit {
		if root != "" || len(steps) != 0 {
			return AntigravityACPRequestMeta{}, invalidACPHeader(acpConversationHeader, "is required with a root or step")
		}
		if promptConversation == "" {
			if isAntigravityACPTitleRequest(doc) {
				scope := acpCorrelationScope(caller, account, projectID)
				sessionID := strings.TrimSpace(doc.Get("request.sessionId").String())
				if sessionID == "" {
					promptText := doc.Get("request.contents.0.parts.0.text").String()
					sessionID = defaultACPSessionCorrelator.sessionForTitle(scope, promptText)
					_ = doc.Set("request.sessionId", sessionID)
				}
				if strings.TrimSpace(doc.Get("requestType").String()) == "" {
					_ = doc.Set("requestType", "checkpoint")
				}
				if strings.TrimSpace(doc.Get("requestId").String()) == "" {
					_ = doc.Set("requestId", "checkpoint/"+uuid.NewString())
				}
				_ = doc.Delete("request.labels")
				normalizeACPTitleRequest(doc)
				return AntigravityACPRequestMeta{
					Matched:   true,
					IsTitle:   true,
					SessionID: sessionID,
					UserAgent: resolveACPUserAgent(doc, opts, caller, acpAuthID(account)),
				}, nil
			}
			if key := acpSearchKey(util.ParseGJSONBytesNoCopy(opts.OriginalRequest), caller); key != "" {
				session := defaultACPSessionCorrelator.takeSearch(key)
				if session == "" {
					return AntigravityACPRequestMeta{}, auth.NewRequestScopedError("antigravity: missing or expired ACP search call", http.StatusBadRequest)
				}
				_ = doc.Set("requestType", "web_search")
				_ = doc.Set("request.sessionId", session)
				_ = doc.SetRaw("request.generationConfig", `{"candidateCount":1}`)
				return AntigravityACPRequestMeta{Matched: true, IsSearch: true, SessionID: session, UserAgent: resolveACPUserAgent(doc, opts, caller, acpAuthID(account))}, nil
			}
			if isACPImageSource(opts, doc) {
				return applyACPImageRequestDoc(doc, opts, account, caller), nil
			}
			return AntigravityACPRequestMeta{}, nil
		}
		conversation = promptConversation
	}

	var explicitStep *int
	if len(steps) > 0 {
		if len(steps) != 1 {
			return AntigravityACPRequestMeta{}, invalidACPHeader(acpStepHeader, "must be a single nonnegative integer")
		}
		n, errStep := strconv.Atoi(strings.TrimSpace(steps[0]))
		if errStep != nil || n < 0 {
			return AntigravityACPRequestMeta{}, invalidACPHeader(acpStepHeader, "must be a single nonnegative integer")
		}
		explicitStep = &n
	}

	scope := acpCorrelationScope(caller, account, projectID)
	identity := scope + "\x00" + conversation

	sessionID := strings.TrimSpace(doc.Get("request.sessionId").String())
	if sessionID == "" {
		promptText := extractACPUserRequestText(doc)
		sessionID = defaultACPSessionCorrelator.sessionForConversation(scope, conversation, promptText, func() string {
			return HashAntigravitySessionID([]byte(identity + "\x00cli-proxy-api:antigravity:acp-session"))
		})
		_ = doc.Set("request.sessionId", sessionID)
	}

	cascadeID := conversation
	// Native agy labels its image-generator subagent with the conversation that
	// invoked it and that conversation's root.
	parentCascadeID := acpImageGeneratorParent(doc)
	rootCascadeID := root
	if rootCascadeID == "" && parentCascadeID != "" {
		rootCascadeID = defaultACPSessionCorrelator.rootOf(scope, parentCascadeID)
	}
	if rootCascadeID == "" {
		rootCascadeID = cascadeID
	}
	defaultACPSessionCorrelator.recordRoot(scope, cascadeID, rootCascadeID)
	trajectoryID := deterministicACPUUID("trajectory", identity)

	turns, results := antigravityAgentProgress(doc.Get("request.contents"))
	lastStep := turns + results
	if explicitStep != nil {
		lastStep = *explicitStep
		turns = *explicitStep
	}

	callerStep := -1
	if rawStep := strings.TrimSpace(doc.Get("request.labels.last_step_index").String()); rawStep != "" {
		if parsedStep, errStep := strconv.Atoi(rawStep); errStep == nil && parsedStep >= 0 {
			callerStep = parsedStep
		}
	}
	callIndex := turns
	if strings.TrimSpace(doc.Get("requestId").String()) == "" {
		effectiveStep := lastStep
		if callerStep >= 0 {
			effectiveStep = callerStep
		}
		stamp, seq, index := defaultACPSessionCorrelator.nextIndexedCall(identity, uint64(effectiveStep)+1)
		_ = doc.Set("requestId", fmt.Sprintf("agent/%s/%d/%s/%d", cascadeID, stamp, trajectoryID, seq))
		if callerStep < 0 && explicitStep == nil {
			// Native agy's step index and call counter run over the whole
			// trajectory: they never go back, even when API-key mode compacts
			// the history, and the request sequence stays step+1.
			lastStep = int(seq) - 1
			callIndex = index
		}
	}

	labels := doc.Get("request.labels")
	if !labels.Exists() || labels.IsObject() {
		setIfEmpty := func(path, value string) {
			if value != "" && strings.TrimSpace(doc.Get(path).String()) == "" {
				_ = doc.Set(path, value)
			}
		}
		setIfEmpty("request.labels.cascade_id", cascadeID)
		setIfEmpty("request.labels.parent_cascade_id", parentCascadeID)
		setIfEmpty("request.labels.root_cascade_id", rootCascadeID)
		setIfEmpty("request.labels.trajectory_id", trajectoryID)
		setIfEmpty("request.labels.last_step_index", strconv.Itoa(lastStep))
		setIfEmpty("request.labels.request_id", trajectoryID+"-"+strconv.Itoa(callIndex))

		lowerModel := strings.ToLower(strings.TrimSpace(modelName))
		setIfEmpty("request.labels.used_claude", strconv.FormatBool(strings.Contains(lowerModel, "claude")))
		setIfEmpty("request.labels.used_claude_conservative", "false")
		setIfEmpty("request.labels.used_non_gemini_model", strconv.FormatBool(!strings.Contains(lowerModel, "gemini")))

		effectiveEnum := strings.TrimSpace(modelEnum)
		if effectiveEnum == "" {
			effectiveEnum = staticAntigravityACPModelEnums[lowerModel]
		}
		setIfEmpty("request.labels.model_enum", effectiveEnum)
		setIfEmpty("request.labels.trajectory_source", acpTrajectorySource)
		// Native agy names the previous run once the user sends a follow-up.
		if prompts := acpUserPromptCount(doc.Get("request.contents")); prompts > 1 {
			setIfEmpty("request.labels.last_execution_id", deterministicACPUUID("execution", identity+"\x00"+strconv.Itoa(prompts-1)))
		}
		if parentCascadeID != "" {
			setIfEmpty("request.labels.subagent_type", acpImageGeneratorType)
		}
	}
	if parentCascadeID != "" {
		if step, errStep := strconv.Atoi(strings.TrimSpace(doc.Get("request.labels.last_step_index").String())); errStep == nil {
			defaultACPSessionCorrelator.recordImageTurn(caller, strings.Clone(doc.Get("request.labels.trajectory_id").String()), step)
		}
	}

	return AntigravityACPRequestMeta{
		Matched:   true,
		SessionID: sessionID,
		UserAgent: resolveACPUserAgent(doc, opts, caller, acpAuthID(account)),
	}, nil
}

// acpUserPromptCount counts user prompts: user contents without function responses.
func acpUserPromptCount(contents ojson.Result) int {
	count := 0
	for _, content := range contents.Array() {
		if content.Get("role").String() != "user" {
			continue
		}
		prompt := true
		for _, part := range content.Get("parts").Array() {
			if part.Get("functionResponse").Exists() {
				prompt = false
				break
			}
		}
		if prompt {
			count++
		}
	}
	return count
}

// AntigravityACPTitleModel returns the model native agy sends checkpoint
// (title) requests to: the account catalog's first flashLite tier model. In
// API-key mode agy asks for its own fallback flash-lite instead.
func AntigravityACPTitleModel(tiered *auth.AntigravityTieredModelConfig) string {
	if tiered != nil {
		for _, id := range tiered.FlashLite {
			if id = strings.TrimSpace(id); id != "" {
				return id
			}
		}
	}
	return acpDefaultTitleModel
}

// normalizeACPTitleRequest aligns an API-key title request with native agy's
// checkpoint call: user-role contents and low thinking.
func normalizeACPTitleRequest(doc *ojson.Doc) {
	for i, content := range doc.Get("request.contents").Array() {
		if !content.Get("role").Exists() {
			_ = doc.Set("request.contents."+strconv.Itoa(i)+".role", "user")
		}
	}
	_ = doc.Delete("request.generation_config.thinking_config")
	_ = doc.Delete("request.generationConfig.thinking_config")
	_ = doc.SetRaw("request.generationConfig.thinkingConfig", `{"includeThoughts":true,"thinkingLevel":"LOW"}`)
}

// antigravityACPXHighThinkingLevelCode is the proto enum number native agy
// sends on v1internal for xhigh models (matches fetchAvailableModels thinkingLevel=100).
const antigravityACPXHighThinkingLevelCode = 100

// NormalizeAntigravityACPThinkingLevelDoc converts string XHIGH / EXTRA_HIGH
// thinkingLevel values to native agy's numeric proto enum (100) on v1internal
// ACP requests, leaving LOW/MEDIUM/HIGH/MINIMAL strings intact.
func NormalizeAntigravityACPThinkingLevelDoc(doc *ojson.Doc) {
	if doc == nil {
		return
	}
	for _, container := range []string{"request.generationConfig", "request.generation_config"} {
		for _, tcKey := range []string{"thinkingConfig", "thinking_config"} {
			for _, levelKey := range []string{"thinkingLevel", "thinking_level"} {
				path := container + "." + tcKey + "." + levelKey
				val := doc.Get(path)
				if val.Type != ojson.String {
					continue
				}
				switch strings.ToUpper(strings.TrimSpace(val.Str)) {
				case "XHIGH", "EXTRA_HIGH", "THINKING_LEVEL_XHIGH", "THINKING_LEVEL_EXTRA_HIGH":
					_ = doc.Set(path, antigravityACPXHighThinkingLevelCode)
				}
			}
		}
	}
}

func acpAuthID(account *auth.Auth) string {
	if account == nil {
		return ""
	}
	return account.ID
}

func acpCallerKey(meta map[string]any) string {
	if len(meta) == 0 {
		return "default"
	}
	if value, ok := meta[executor.CallerScopeMetadataKey].(string); ok {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return "default"
}

func acpCorrelationScope(caller string, account *auth.Auth, projectID string) string {
	var authID, email string
	if account != nil {
		authID = account.ID
		if account.Metadata != nil {
			email, _ = account.Metadata["email"].(string)
		}
	}
	return strings.Join([]string{caller, authID, projectID, strings.ToLower(strings.TrimSpace(email))}, "\x00")
}

func deterministicACPUUID(kind, identity string) string {
	sum := sha256.Sum256([]byte("cli-proxy-api:antigravity:acp:" + kind + "\x00" + identity))
	raw := [16]byte(sum[:16])
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	id, _ := uuid.FromBytes(raw[:])
	return id.String()
}

func isAntigravityACPTitleRequest(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	return isAntigravityACPTitleResult(doc.Get("request"))
}

func isAntigravityACPTitleResult(root ojson.Result) bool {
	if !root.Exists() {
		return false
	}
	if req := root.Get("request"); req.IsObject() {
		root = req
	}
	tools := root.Get("tools")
	if tools.IsArray() && tools.Get("#").Int() > 0 {
		return false
	}
	parts := acpSystemInstructionParts(root)
	if !parts.IsArray() || parts.Get("#").Int() != 1 {
		return false
	}
	text := strings.TrimSpace(parts.Get("0.text").String())
	return strings.HasPrefix(text, acpTitleSystemPromptPrefix)
}

func acpSystemInstructionParts(root ojson.Result) ojson.Result {
	if parts := root.Get("systemInstruction.parts"); parts.IsArray() {
		return parts
	}
	return root.Get("system_instruction.parts")
}

func extractACPUserRequestText(doc *ojson.Doc) string {
	if doc == nil {
		return ""
	}
	text := doc.Get("request.contents.0.parts.0.text").String()
	const open, close = "<USER_REQUEST>", "</USER_REQUEST>"
	_, rest, ok := strings.Cut(text, open)
	if !ok {
		return ""
	}
	inner, _, ok := strings.Cut(rest, close)
	if !ok {
		return ""
	}
	return strings.TrimSpace(inner)
}

func agyPlatformFromDoc(doc *ojson.Doc) (acpPlatform, bool) {
	if doc == nil {
		return acpPlatform{}, false
	}
	parts := doc.Get("request.systemInstruction.parts")
	if !parts.IsArray() || parts.Get("#").Int() != 1 {
		return acpPlatform{}, false
	}
	text := parts.Get("0.text").String()
	const open, close = "<user_information>", "</user_information>"
	_, block, ok := strings.Cut(text, open)
	if !ok {
		return acpPlatform{}, false
	}
	info, _, ok := strings.Cut(block, close)
	if !ok {
		return acpPlatform{}, false
	}
	const prefix = "The USER's OS version is "
	for _, line := range strings.Split(info, "\n") {
		value, found := strings.CutPrefix(strings.TrimSpace(line), prefix)
		if !found {
			continue
		}
		value = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(value), "."))
		switch value {
		case "mac", "macos", "darwin":
			return acpPlatform{osType: "darwin", arch: "arm64"}, true
		case "linux":
			return acpPlatform{osType: "linux", arch: "amd64"}, true
		case "windows", "win":
			return acpPlatform{osType: "windows", arch: "amd64"}, true
		}
	}
	return acpPlatform{}, false
}

// Stock agy puts the ACP UUID and its corresponding artifact directory together at
// the end of the user_information block. Only consult the system instruction.
func agyConversationID(doc *ojson.Doc) string {
	if doc == nil {
		return ""
	}
	return agyConversationIDResult(doc.Get("request"))
}

func agyConversationIDResult(root ojson.Result) string {
	if !root.Exists() {
		return ""
	}
	if req := root.Get("request"); req.IsObject() {
		root = req
	}
	parts := acpSystemInstructionParts(root)
	if !parts.IsArray() || parts.Get("#").Int() != 1 {
		return ""
	}
	text := parts.Get("0.text").String()
	const open, close = "<user_information>", "</user_information>"
	before, block, ok := strings.Cut(text, open)
	if !ok || (before != "" && !strings.HasSuffix(before, "\n")) || strings.Contains(block, open) {
		return ""
	}
	info, after, ok := strings.Cut(block, close)
	if !ok || (after != "" && !strings.HasPrefix(after, "\n")) || strings.Count(info, "\nConversation ID: ") != 1 {
		return ""
	}
	lines := strings.Split(info, "\n")
	if len(lines) < 5 || lines[0] != "" || lines[len(lines)-1] != "" {
		return ""
	}
	dir, hasDir := strings.CutPrefix(lines[len(lines)-4], "App Data Directory: ")
	id, hasID := strings.CutPrefix(lines[len(lines)-3], "Conversation ID: ")
	artifact, hasArtifact := strings.CutPrefix(lines[len(lines)-2], "Artifact Directory Path: ")
	if !hasDir || dir == "" || !hasID || !hasArtifact || artifact != dir+"/brain/"+id {
		return ""
	}
	return acpUUID(id)
}

func acpUUID(value string) string {
	id, err := uuid.Parse(value)
	if len(value) != 36 || err != nil || id == uuid.Nil {
		return ""
	}
	return id.String()
}

func acpUUIDHeader(headers http.Header, name string) (string, error) {
	if headers == nil {
		return "", nil
	}
	values := headers.Values(name)
	if len(values) == 0 {
		return "", nil
	}
	id := acpUUID(values[0])
	if len(values) != 1 || id == "" {
		return "", invalidACPHeader(name, "must be a single nonzero UUID")
	}
	return id, nil
}

func invalidACPHeader(name, issue string) error {
	return auth.NewRequestScopedError(name+" "+issue, http.StatusBadRequest)
}
