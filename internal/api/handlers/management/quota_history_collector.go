package management

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/antigravityhttp"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// Environment variables controlling the quota history collector.
const (
	quotaHistoryDisableEnv      = "QUOTA_HISTORY_DISABLE"
	quotaHistoryDirEnv          = "QUOTA_HISTORY_DIR"
	quotaHistoryPollIntervalEnv = "QUOTA_HISTORY_POLL_INTERVAL"
)

const (
	quotaHistoryDirName             = "quota-history"
	quotaHistoryStartDelay          = 30 * time.Second
	quotaHistoryTickInterval        = time.Minute
	quotaHistoryDefaultPollInterval = 10 * time.Minute
	// quotaHistoryMinHeaderSpacing is the minimum gap between a sample and a
	// following one taken from passive response headers.
	quotaHistoryMinHeaderSpacing = 5 * time.Minute
	quotaHistoryPlanRefresh      = 24 * time.Hour
	quotaHistoryPruneInterval    = 24 * time.Hour
	quotaHistoryMaxBackoff       = 3 * time.Hour
	// quotaHistoryAntigravityTokenMargin stays strictly above api_tools.go's 30s
	// refresh skew so idle quota ticks never trigger an OAuth refresh just before
	// token expiry.
	quotaHistoryAntigravityTokenMargin = time.Minute
	// quotaHistoryStateLookback bounds the history read on startup to restore
	// per-credential schedules and active weekly/5h routing hints. Matches the
	// 7-day weekly window so idle accounts across any provider keep their reset
	// deadlines across restarts.
	quotaHistoryStateLookback    = quotaHistoryStatsLookback
	quotaHistoryMaxResponseBytes = 1 << 20
	// quotaHistoryResetDrop is the least fall in used percent that counts as an early
	// reset; header and poll values of one window differ by up to a point.
	quotaHistoryResetDrop = 2

	quotaHistorySourcePoll   = "poll"
	quotaHistorySourceHeader = "header"

	quotaHistoryClaudeUsageURL   = "https://api.anthropic.com/api/oauth/usage"
	quotaHistoryClaudeProfileURL = "https://api.anthropic.com/api/oauth/profile"
	quotaHistoryCodexUsageURL    = "https://chatgpt.com/backend-api/wham/usage"
	quotaHistoryClaudeUserAgent  = "claude-cli/2.1.280 (external, cli)"
	quotaHistoryCodexUserAgent   = "codex-tui/0.149.1 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.149.1)"
)

// quotaHistoryAntigravityQuotaURLs holds the Antigravity Hub quota summary host.
// Only daily-cloudcode-pa serves the active Antigravity Gemini pool; cloudcode-pa
// tracks a separate legacy pool that reports remainingFraction=1 (0% used) with a
// rolling now+7d reset, so falling back to it on a transient daily-host failure
// records a bogus 100%-available reset spike.
var quotaHistoryAntigravityQuotaURLs = []string{
	"https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
}

// quotaHistoryAntigravityUserInfoURL returns the account's settings; agy calls it
// with the quota summary.
const quotaHistoryAntigravityUserInfoURL = "https://daily-cloudcode-pa.googleapis.com/v1internal:fetchUserInfo"

// quotaHistoryTelemetryRefresh is how often an account's telemetry setting is reread.
const quotaHistoryTelemetryRefresh = 6 * time.Hour

// quotaHistoryDoFunc performs one upstream request for a credential and
// returns its status code and body.
type quotaHistoryDoFunc func(auth *coreauth.Auth, req *http.Request) (int, []byte, error)

// quotaHistoryAuthState is the in-memory schedule of one credential.
type quotaHistoryAuthState struct {
	lastSample    time.Time
	failures      int
	nextPollAt    time.Time
	plan          string
	planCheckedAt time.Time
	// resetGrantsRetryAt delays the next banked-reset read after a failed one.
	resetGrantsRetryAt time.Time
	// lastPoll is the last usage poll. Claude headers carry no Fable window, so Claude
	// is polled every interval even while header samples keep arriving.
	lastPoll time.Time
	// windows are the last recorded sample's windows, to spot a usage drop before its reset.
	windows []quotaHistoryWindow
	// lastActivityCount and lastInferenceAt record the Antigravity inference activity
	// observed when the last quota sample was taken so idle credentials do not poll.
	lastActivityCount int64
	lastInferenceAt   time.Time
	// scheduledPollAt holds Antigravity's jittered next-poll deadline after a
	// successful poll, kept separate from failure backoff (nextPollAt) so explicit
	// manual refreshes are never dropped.
	scheduledPollAt time.Time
	// baselineAttempted ensures an idle Antigravity credential with no retained
	// history gets at most one baseline poll attempt, even if that attempt fails.
	baselineAttempted bool
	// telemetryCheckedAt is the last Antigravity fetchUserInfo attempt.
	telemetryCheckedAt time.Time
	// Antigravity weekly-reset warmup tracking.
	warmupHistoryChecked bool
	warmupResetAt        int64
	warmupRetryAt        time.Time
	warmupFailures       int
	warmupPollPending    bool
	warmupPollAt         time.Time
}

type quotaHistoryManualSample struct {
	at      time.Time
	windows []quotaHistoryWindow
}

// quotaHistoryCollector records Claude and Codex OAuth quota samples from passive
// response headers and, when those are stale, from active usage polls, and the
// Antigravity Gemini pool from usage polls alone.
type quotaHistoryCollector struct {
	store        *quotaHistoryStore
	resets       *quotaHistoryResetStore
	pollInterval time.Duration
	tickInterval time.Duration
	nowFunc      func() time.Time
	jitterFunc   func(time.Duration) time.Duration
	listAuths    func() []*coreauth.Auth
	resolveToken func(ctx context.Context, auth *coreauth.Auth) (string, error)
	do           quotaHistoryDoFunc
	// resetCooldown lifts the cooldown of a credential whose quota came back early.
	resetCooldown func(ctx context.Context, auth *coreauth.Auth)
	// authManager returns the live auth manager for Antigravity single-account hooks.
	authManager func() *coreauth.Manager
	// cfgSnapshot returns a runtime snapshot of config for Antigravity warmup settings.
	cfgSnapshot func() *config.Config
	// warmupFunc overrides Antigravity warmup execution in tests.
	warmupFunc func(ctx context.Context, auth *coreauth.Auth, model, message string) (string, error)

	// pollRequests and manualSamples are written from request handlers and drained on tick.
	pollRequestsMu sync.Mutex
	pollRequests   map[string]bool
	manualSamples  map[string]quotaHistoryManualSample

	// The fields below are owned by the goroutine running tick.
	states      map[string]*quotaHistoryAuthState
	stateLoaded bool
	lastPrune   time.Time
	lastStats   time.Time

	cancel context.CancelFunc
	done   chan struct{}
}

func newQuotaHistoryCollector(h *Handler, store *quotaHistoryStore, pollInterval time.Duration) *quotaHistoryCollector {
	return &quotaHistoryCollector{
		store:        store,
		resets:       newQuotaHistoryResetStore(store.dir),
		pollInterval: pollInterval,
		tickInterval: quotaHistoryTickInterval,
		nowFunc:      time.Now,
		jitterFunc:   quotaHistoryDefaultJitter,
		listAuths:    h.quotaHistoryAuths,
		resolveToken: func(ctx context.Context, auth *coreauth.Auth) (string, error) {
			// An Antigravity refresh reads the config for its proxy; use a snapshot, as
			// this runs outside any request. The collector serves /v8/management, so it
			// refreshes Unified OAuth Antigravity credentials like the v8 api-call does.
			return h.quotaHistorySnapshot().resolveTokenForAuthWithOptions(ctx, auth, "", true)
		},
		do:            h.quotaHistoryDo,
		resetCooldown: h.quotaHistoryResetCooldown,
		authManager:   h.quotaHistoryAuthManager,
		cfgSnapshot:   h.configSnapshot,
		states:        make(map[string]*quotaHistoryAuthState),
	}
}

// quotaHistoryCollectors maps running collectors to their handler, so the
// Handler struct stays untouched.
var quotaHistoryCollectors = struct {
	sync.Mutex
	byHandler map[*Handler]*quotaHistoryCollector
}{byHandler: make(map[*Handler]*quotaHistoryCollector)}

func quotaHistoryCollectorFor(h *Handler) *quotaHistoryCollector {
	quotaHistoryCollectors.Lock()
	defer quotaHistoryCollectors.Unlock()
	return quotaHistoryCollectors.byHandler[h]
}

// StartQuotaHistory starts recording Claude, Codex and Antigravity OAuth quota samples in the
// background. It returns immediately and is a no-op when the collector already
// runs or QUOTA_HISTORY_DISABLE is set.
func (h *Handler) StartQuotaHistory() {
	if h == nil {
		return
	}
	quotaHistoryCollectors.Lock()
	defer quotaHistoryCollectors.Unlock()
	if _, running := quotaHistoryCollectors.byHandler[h]; running {
		return
	}
	if quotaHistoryEnvFlag(os.Getenv(quotaHistoryDisableEnv)) {
		log.Infof("quota history: disabled by %s", quotaHistoryDisableEnv)
		return
	}
	dir, errDir := h.quotaHistoryDir()
	if errDir != nil {
		log.WithError(errDir).Warn("quota history: disabled")
		return
	}
	pollInterval := quotaHistoryPollIntervalFromEnv()
	collector := newQuotaHistoryCollector(h, newQuotaHistoryStore(dir), pollInterval)
	// Restore before returning: the weekly-reset router reads the routing hints from the
	// first request on, and live headers only arrive once a credential has served one.
	restored := collector.restoreState(collector.nowFunc())
	ctx, cancel := context.WithCancel(context.Background())
	collector.cancel = cancel
	collector.done = make(chan struct{})
	quotaHistoryCollectors.byHandler[h] = collector
	go collector.run(ctx)
	log.Infof("quota history: recording Claude/Codex/Antigravity quota samples in %s (poll interval %s, %d credentials restored)", dir, pollInterval, restored)
}

// StopQuotaHistory stops the collector started by StartQuotaHistory and waits
// for its goroutine to exit.
func (h *Handler) StopQuotaHistory() {
	if h == nil {
		return
	}
	quotaHistoryCollectors.Lock()
	collector := quotaHistoryCollectors.byHandler[h]
	delete(quotaHistoryCollectors.byHandler, h)
	quotaHistoryCollectors.Unlock()
	if collector == nil || collector.cancel == nil {
		return
	}
	collector.cancel()
	<-collector.done
}

func (h *Handler) quotaHistoryDir() (string, error) {
	authDir := ""
	if cfg := h.configSnapshot(); cfg != nil {
		authDir = cfg.AuthDir
	}
	return resolveQuotaHistoryDir(os.Getenv(quotaHistoryDirEnv), h.configFilePath, authDir)
}

// resolveQuotaHistoryDir returns QUOTA_HISTORY_DIR or <config dir>/quota-history,
// refusing any location inside the auth directory.
func resolveQuotaHistoryDir(override, configFilePath, authDir string) (string, error) {
	dir := strings.TrimSpace(override)
	if dir == "" {
		configFilePath = strings.TrimSpace(configFilePath)
		if configFilePath == "" {
			return "", fmt.Errorf("config file path unknown; set %s", quotaHistoryDirEnv)
		}
		dir = filepath.Join(filepath.Dir(configFilePath), quotaHistoryDirName)
	}
	absDir, errAbs := filepath.Abs(dir)
	if errAbs != nil {
		return "", fmt.Errorf("resolve quota history directory: %w", errAbs)
	}
	resolvedAuthDir, errAuthDir := util.ResolveAuthDir(authDir)
	if errAuthDir != nil {
		return "", fmt.Errorf("resolve auth directory: %w", errAuthDir)
	}
	absAuthDir, errAbsAuth := filepath.Abs(resolvedAuthDir)
	if errAbsAuth != nil {
		return "", fmt.Errorf("resolve auth directory: %w", errAbsAuth)
	}
	if quotaHistoryPathWithin(absDir, absAuthDir) {
		return "", fmt.Errorf("%s is inside the auth directory; set %s to another location", absDir, quotaHistoryDirEnv)
	}
	return absDir, nil
}

func quotaHistoryPathWithin(path, parent string) bool {
	rel, errRel := filepath.Rel(parent, path)
	if errRel != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func quotaHistoryPollIntervalFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv(quotaHistoryPollIntervalEnv))
	if raw == "" {
		return quotaHistoryDefaultPollInterval
	}
	interval, errParse := time.ParseDuration(raw)
	if errParse != nil || interval < 0 {
		log.Warnf("quota history: invalid %s=%q, using %s", quotaHistoryPollIntervalEnv, raw, quotaHistoryDefaultPollInterval)
		return quotaHistoryDefaultPollInterval
	}
	return interval
}

func quotaHistoryEnvFlag(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func (h *Handler) quotaHistoryAuths() []*coreauth.Auth {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	manager := h.authManager
	h.mu.Unlock()
	if manager == nil {
		return nil
	}
	return manager.List()
}

func (h *Handler) quotaHistoryAuthManager() *coreauth.Manager {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	manager := h.authManager
	h.mu.Unlock()
	return manager
}

func (c *quotaHistoryCollector) antigravityManager() *coreauth.Manager {
	if c == nil || c.authManager == nil {
		return nil
	}
	return c.authManager()
}

// quotaHistorySnapshot returns a Handler holding a clone of the config and the auth
// manager, both taken under the lock. apiCallTransport reads h.cfg without h.mu, and
// the collector runs outside any request, so it must not see the live config.
func (h *Handler) quotaHistorySnapshot() *Handler {
	snapshot := &Handler{}
	if h != nil {
		h.mu.Lock()
		snapshot.cfg = h.cfg.CloneForRuntime()
		snapshot.authManager = h.authManager
		h.mu.Unlock()
	}
	return snapshot
}

// quotaHistoryDo sends a request through the same transport and timeout as the
// management APICall handler. Antigravity requests use HTTP/1.1 and offer only
// http/1.1 via TLS ALPN to match native Antigravity clients.
func (h *Handler) quotaHistoryDo(auth *coreauth.Auth, req *http.Request) (int, []byte, error) {
	transport := h.quotaHistorySnapshot().apiCallTransport(auth, "")
	if quotaHistoryProvider(auth) == "antigravity" {
		transport = antigravityQuotaHistoryTransport(transport)
	}
	client := &http.Client{
		Timeout:   defaultAPICallTimeout,
		Transport: transport,
	}
	applyQuotaHistoryAccountTrack(auth, req, client)
	defer client.CloseIdleConnections()
	resp, errDo := client.Do(req)
	if errDo != nil {
		return 0, nil, errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("quota history: response body close error: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, quotaHistoryMaxResponseBytes))
	if errRead != nil {
		return resp.StatusCode, nil, errRead
	}
	return resp.StatusCode, body, nil
}

// applyQuotaHistoryAccountTrack adds the X-Aicode-Account-Track header that Cloud
// Code requires from Unified OAuth Antigravity credentials, as the v8 api-call
// does, and keeps it off redirects to other hosts. Legacy credentials get none.
func applyQuotaHistoryAccountTrack(auth *coreauth.Auth, req *http.Request, client *http.Client) {
	if auth == nil || client == nil || quotaHistoryProvider(auth) != "antigravity" {
		return
	}
	if antigravityhttp.ApplyAccountTrack(req, antigravity.AccountTrackForMetadata(auth.Metadata)) {
		client.CheckRedirect = antigravityhttp.AccountTrackRedirectPolicy(client.CheckRedirect)
	}
}

func antigravityQuotaHistoryTransport(base http.RoundTripper) http.RoundTripper {
	tr, ok := base.(*http.Transport)
	if !ok || tr == nil {
		return base
	}
	clone := tr.Clone()
	clone.ForceAttemptHTTP2 = false
	clone.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	if clone.TLSClientConfig == nil {
		clone.TLSClientConfig = &tls.Config{}
	} else {
		clone.TLSClientConfig = clone.TLSClientConfig.Clone()
	}
	clone.TLSClientConfig.NextProtos = misc.AntigravityNextProtos()
	return clone
}

func (c *quotaHistoryCollector) run(ctx context.Context) {
	defer close(c.done)
	timer := time.NewTimer(quotaHistoryStartDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			c.safeTick(ctx)
			timer.Reset(c.tickInterval)
		}
	}
}

func (c *quotaHistoryCollector) safeTick(ctx context.Context) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.WithField("panic", recovered).Error("quota history: collector tick panicked")
		}
	}()
	c.tick(ctx)
}

// tick records at most one sample per eligible credential.
func (c *quotaHistoryCollector) tick(ctx context.Context) {
	now := c.nowFunc()
	c.restoreState(now)
	if now.Sub(c.lastStats) >= quotaHistoryStatsInterval {
		c.refreshRoutingStats(now)
	}
	if c.lastPrune.IsZero() || now.Sub(c.lastPrune) >= quotaHistoryPruneInterval {
		c.lastPrune = now
		if errPrune := c.store.Prune(now); errPrune != nil {
			log.WithError(errPrune).Warn("quota history: failed to prune expired samples")
		}
	}
	for _, auth := range c.listAuths() {
		if ctx.Err() != nil {
			return
		}
		// An ended subscription has no quota left to record.
		if !quotaHistoryEligible(auth) || coreauth.SubscriptionStateAt(auth, now) == coreauth.SubscriptionEnded {
			continue
		}
		c.collect(ctx, auth)
	}
}

// restoreState runs loadState and refreshRoutingStats once and returns the number of
// credentials restored.
func (c *quotaHistoryCollector) restoreState(now time.Time) int {
	if c.stateLoaded {
		return 0
	}
	c.stateLoaded = true
	restored := c.loadState(now)
	c.refreshRoutingStats(now)
	return restored
}

// loadState restores the last sample time and plan of each credential so a
// restart does not poll every credential at once, and republishes the routing
// hints of the stored samples. It returns the number of credentials restored.
func (c *quotaHistoryCollector) loadState(now time.Time) int {
	samples, errRead := c.store.Read(now.Add(-quotaHistoryStateLookback), now)
	if errRead != nil {
		log.WithError(errRead).Warn("quota history: failed to read recent samples")
		return 0
	}
	for _, sample := range samples {
		state := c.state(sample.AuthID)
		sampledAt := time.UnixMilli(sample.T)
		publishQuotaHistoryRoutingHints(sample.AuthID, sampledAt, sample.Windows)
		if !sampledAt.After(state.lastSample) {
			continue
		}
		state.lastSample = sampledAt
		state.windows = sample.Windows
		if sample.Plan != "" {
			state.plan = sample.Plan
		}
	}
	return len(c.states)
}

func (c *quotaHistoryCollector) state(authID string) *quotaHistoryAuthState {
	state := c.states[authID]
	if state == nil {
		state = &quotaHistoryAuthState{}
		c.states[authID] = state
	}
	return state
}

func quotaHistoryEligible(auth *coreauth.Auth) bool {
	if auth == nil || auth.ID == "" || auth.Disabled || auth.Status == coreauth.StatusDisabled {
		return false
	}
	switch quotaHistoryProvider(auth) {
	case "claude", "codex", "antigravity":
		return auth.AuthKind() == coreauth.AuthKindOAuth
	default:
		return false
	}
}

func quotaHistoryCachedAntigravityToken(auth *coreauth.Auth, now time.Time) (string, bool) {
	if auth == nil {
		return "", false
	}
	token := strings.TrimSpace(tokenValueFromMetadata(auth.Metadata))
	if token == "" {
		return "", false
	}
	exp, hasExp := auth.AccessTokenExpirationTime()
	if !hasExp || !exp.After(now.Add(quotaHistoryAntigravityTokenMargin)) {
		return "", false
	}
	return token, true
}

func quotaHistoryAntigravityHasActivity(auth *coreauth.Auth, state *quotaHistoryAuthState) bool {
	if auth == nil || state == nil {
		return false
	}
	if auth.Success > state.lastActivityCount {
		return true
	}
	if auth.Success < state.lastActivityCount && auth.Success > 0 {
		return true
	}
	return !auth.LastInferenceVerifiedAt.IsZero() && auth.LastInferenceVerifiedAt.After(state.lastInferenceAt)
}

// quotaHistoryDefaultJitter returns a uniform offset in [-base/5, +base/5]
// so active-session Antigravity quota polls do not fire on an exact metronome.
func quotaHistoryDefaultJitter(base time.Duration) time.Duration {
	maxJitter := base / 5
	if maxJitter <= 0 {
		return 0
	}
	span := int64(maxJitter)*2 + 1
	return time.Duration(rand.Int64N(span)) - maxJitter
}

func (c *quotaHistoryCollector) antigravityPollInterval() time.Duration {
	base := c.pollInterval
	if base <= 0 || c.jitterFunc == nil {
		return base
	}
	jitter := c.jitterFunc(base)
	maxJitter := base / 5
	if jitter < -maxJitter {
		jitter = -maxJitter
	} else if jitter > maxJitter {
		jitter = maxJitter
	}
	interval := base + jitter
	if interval < time.Minute && base >= time.Minute {
		interval = time.Minute
	}
	return interval
}

func quotaHistoryProvider(auth *coreauth.Auth) string {
	return strings.ToLower(strings.TrimSpace(auth.Provider))
}

func (c *quotaHistoryCollector) collect(ctx context.Context, auth *coreauth.Auth) {
	now := c.nowFunc()
	auth.EnsureIndex()
	provider := quotaHistoryProvider(auth)
	state := c.state(auth.ID)
	pollNow := c.takePollRequest(auth.ID)
	if manual, ok := c.takeManualSample(auth.ID); ok {
		c.applyManualSample(ctx, auth, provider, state, manual)
	}

	if provider == "claude" && c.pollInterval > 0 &&
		(state.planCheckedAt.IsZero() || now.Sub(state.planCheckedAt) >= quotaHistoryPlanRefresh) {
		state.planCheckedAt = now
		c.refreshClaudePlan(ctx, auth, state)
	}
	if provider == "claude" && c.pollInterval > 0 && c.resets != nil &&
		!now.Before(state.resetGrantsRetryAt) && c.resets.NeedsRead(auth.ID, now) {
		c.readResetGrants(ctx, auth, state, now)
	}
	if provider == "claude" && c.resets != nil {
		if record, ok, stale := c.resets.Get(auth.ID); ok && !stale {
			coreauth.SetFableResetHint(auth.ID, hasUsableFableReset(record, now), now)
			coreauth.SetGeneralResetHint(auth.ID, generalResetExpiry(record, now), now)
		}
	}

	if c.recordHeaderSample(ctx, auth, provider, state) && !pollNow {
		return
	}
	if c.pollInterval <= 0 || now.Before(state.nextPollAt) {
		return
	}
	cachedToken := ""
	if provider == "antigravity" {
		if c.maybeWarmupAntigravity(ctx, auth, state, now) {
			return
		}
		token, done, ok := c.prepareAntigravityPoll(ctx, auth, state, now, pollNow)
		if !ok {
			return
		}
		if done != nil {
			defer done()
		}
		cachedToken = token
	} else if !pollNow {
		lastSample := state.lastSample
		if provider == "claude" {
			lastSample = state.lastPoll
		}
		if !lastSample.IsZero() && now.Sub(lastSample) < c.pollInterval {
			return
		}
	}
	if errPoll := c.poll(ctx, auth, provider, state, now, cachedToken); errPoll != nil {
		if ctx.Err() != nil {
			return
		}
		c.recordPollFailure(auth, provider, state, now, errPoll)
	}
}

// prepareAntigravityPoll gates an Antigravity poll so idle accounts are not
// woken: background polls need an unexpired cached token plus new inference
// activity (or one baseline), except a single-account cooldown recheck on the
// active account and the recovery checks of exhausted inactive ones, which may
// refresh via the manager. Returns the token to use
// (empty on manual pollNow), an optional completion callback, and whether to poll.
func (c *quotaHistoryCollector) prepareAntigravityPoll(ctx context.Context, auth *coreauth.Auth, state *quotaHistoryAuthState, now time.Time, pollNow bool) (string, func(), bool) {
	mgr := c.antigravityManager()
	if pollNow {
		state.baselineAttempted = true
		var done func()
		if mgr != nil {
			done = func() { mgr.NoteAntigravityQuotaPollDone(auth.ID) }
		}
		return "", done, true
	}
	if mgr != nil && now.Sub(state.lastSample) >= antigravityRecoveryCheckInterval && mgr.AntigravityRecoveryCheckDue(auth.ID) {
		return c.prepareAntigravityRecoveryCheck(ctx, mgr, auth, state, now)
	}
	// Check the poll schedule before touching guard state or refreshing tokens.
	if !state.scheduledPollAt.IsZero() {
		if now.Before(state.scheduledPollAt) {
			return "", nil, false
		}
	} else if !state.lastSample.IsZero() && now.Sub(state.lastSample) < c.pollInterval {
		return "", nil, false
	}

	cached, hasCached := quotaHistoryCachedAntigravityToken(auth, now)
	hasActivity := quotaHistoryAntigravityHasActivity(auth, state)
	recheck := mgr != nil && mgr.AntigravityQuotaRecheckDue(auth.ID)
	if !recheck {
		if !hasCached {
			return "", nil, false
		}
		if !hasActivity {
			if !state.lastSample.IsZero() || state.baselineAttempted {
				return "", nil, false
			}
			state.baselineAttempted = true
			if c.store != nil {
				hasHistory, errHas := c.store.HasSample(auth.ID, now.Add(-quotaHistoryRetention), now)
				if errHas != nil {
					c.logEntry(auth, "antigravity").WithError(errHas).Warn("quota history: failed to check retained history for baseline poll")
					return "", nil, false
				}
				if hasHistory {
					return "", nil, false
				}
			}
		}
	}
	var done func()
	if mgr != nil {
		if !mgr.AntigravityQuotaPollAllowed(auth.ID, !recheck && !hasActivity) {
			return "", nil, false
		}
		done = func() { mgr.NoteAntigravityQuotaPollDone(auth.ID) }
	}
	if !hasCached {
		refreshed, errRefresh := mgr.RefreshAntigravityForQuotaRecheck(ctx, auth)
		if errRefresh != nil {
			if done != nil {
				done()
			}
			if ctx.Err() == nil {
				c.recordPollFailure(auth, "antigravity", state, now, errRefresh)
			}
			return "", nil, false
		}
		cached = refreshed
	}
	state.baselineAttempted = true
	return cached, done, true
}

// recordHeaderSample records the passive header snapshot when it is newer than
// the last sample and at least quotaHistoryMinHeaderSpacing after it.
func (c *quotaHistoryCollector) recordHeaderSample(ctx context.Context, auth *coreauth.Auth, provider string, state *quotaHistoryAuthState) bool {
	observedAt := auth.Quota.ObservedAt
	if observedAt.IsZero() || len(auth.Quota.Signals) == 0 {
		return false
	}
	if !state.lastSample.IsZero() &&
		(!observedAt.After(state.lastSample) || observedAt.Sub(state.lastSample) < quotaHistoryMinHeaderSpacing) {
		return false
	}
	windows, plan := quotaHistoryWindowsFromSignals(provider, auth.Quota.Signals, observedAt)
	if len(windows) == 0 {
		return false
	}
	if plan != "" {
		state.plan = plan
	}
	c.record(ctx, auth, provider, state, observedAt, quotaHistorySourceHeader, windows)
	return true
}

func (c *quotaHistoryCollector) poll(ctx context.Context, auth *coreauth.Auth, provider string, state *quotaHistoryAuthState, now time.Time, cachedToken string) error {
	token := cachedToken
	if token == "" {
		var errToken error
		token, errToken = c.token(ctx, auth)
		if errToken != nil {
			return errToken
		}
	}
	var windows []quotaHistoryWindow
	switch provider {
	case "claude":
		headers := quotaHistoryClaudeHeaders(token)
		headers["Accept"] = "application/json"
		body, errFetch := c.fetch(ctx, auth, quotaHistoryClaudeUsageURL, headers)
		if errFetch != nil {
			return errFetch
		}
		windows = parseClaudeUsageHistoryWindows(body)
	case "codex":
		body, errFetch := c.fetch(ctx, auth, quotaHistoryCodexUsageURL, quotaHistoryCodexHeaders(token, quotaHistoryCodexAccountID(auth)))
		if errFetch != nil {
			return errFetch
		}
		var plan string
		windows, plan = parseCodexUsageHistory(body, now)
		if plan != "" {
			state.plan = plan
		}
	case "antigravity":
		var errFetch error
		windows, errFetch = c.fetchAntigravityQuota(ctx, auth, token)
		if errFetch != nil {
			return errFetch
		}
	default:
		return fmt.Errorf("unsupported provider %q", provider)
	}
	if len(windows) == 0 {
		return errors.New("usage response contained no quota windows")
	}
	c.record(ctx, auth, provider, state, now, quotaHistorySourcePoll, windows)
	state.lastPoll = now
	state.failures = 0
	state.nextPollAt = time.Time{}
	if provider == "antigravity" {
		state.lastActivityCount = auth.Success
		state.lastInferenceAt = auth.LastInferenceVerifiedAt
		state.baselineAttempted = true
		state.scheduledPollAt = now.Add(c.antigravityPollInterval())
	}
	return nil
}

// refreshClaudePlan fetches the Claude profile; callers limit it to once per
// quotaHistoryPlanRefresh per credential, whatever the outcome.
func (c *quotaHistoryCollector) refreshClaudePlan(ctx context.Context, auth *coreauth.Auth, state *quotaHistoryAuthState) {
	token, errToken := c.token(ctx, auth)
	if errToken != nil {
		return
	}
	body, errFetch := c.fetch(ctx, auth, quotaHistoryClaudeProfileURL, quotaHistoryClaudeHeaders(token))
	if errFetch != nil {
		if ctx.Err() == nil {
			c.logEntry(auth, "claude").WithError(errFetch).Debug("quota history: claude profile fetch failed")
		}
		return
	}
	if plan := parseClaudeProfilePlan(body); plan != "" {
		state.plan = plan
	}
}

// readResetGrants reads and saves the banked resets of a Claude credential. Callers
// decide when through NeedsRead; a failed read is retried after quotaHistoryResetGrantsRetry.
func (c *quotaHistoryCollector) readResetGrants(ctx context.Context, auth *coreauth.Auth, state *quotaHistoryAuthState, now time.Time) {
	claims := c.resets.Claims(auth.ID)
	errRead := func() error {
		token, errToken := c.token(ctx, auth)
		if errToken != nil {
			return errToken
		}
		headers := quotaHistoryClaudeHeaders(token)
		headers["Accept"] = "application/json"
		body, errFetch := c.fetch(ctx, auth, quotaHistoryClaudeResetGrantsURL, headers)
		if errFetch != nil {
			return errFetch
		}
		grants, errParse := parseClaudeResetGrants(body, now)
		if errParse != nil {
			return errParse
		}
		if errPut := c.resets.Put(auth.ID, grants, claims); errPut != nil {
			// The record is kept in memory, so the next tick does not read it again.
			c.logEntry(auth, "claude").WithError(errPut).Warn("quota history: failed to save reset grants")
		}
		return nil
	}()
	if errRead == nil {
		state.resetGrantsRetryAt = time.Time{}
		return
	}
	if ctx.Err() != nil {
		return
	}
	firstFailure := state.resetGrantsRetryAt.IsZero()
	state.resetGrantsRetryAt = now.Add(quotaHistoryResetGrantsRetry)
	entry := c.logEntry(auth, "claude").WithError(errRead).WithField("retry_in", quotaHistoryResetGrantsRetry.String())
	if firstFailure {
		entry.Warn("quota history: reset grant read failed")
		return
	}
	entry.Debug("quota history: reset grant read failed")
}

// InvalidateClaudeResetGrants marks the saved banked resets of authID out of date, so
// the collector reads them again on its next tick.
func (h *Handler) InvalidateClaudeResetGrants(authID string) {
	if collector := quotaHistoryCollectorFor(h); collector != nil && collector.resets != nil && authID != "" {
		collector.resets.Invalidate(authID)
		// Until the grants are read again, routing must not wait on a reset that was
		// probably just spent.
		now := collector.nowFunc()
		coreauth.SetFableResetHint(authID, false, now)
		coreauth.SetGeneralResetHint(authID, time.Time{}, now)
	}
}

func (c *quotaHistoryCollector) token(ctx context.Context, auth *coreauth.Auth) (string, error) {
	token, errToken := c.resolveToken(ctx, auth)
	if errToken != nil {
		return "", fmt.Errorf("resolve auth token: %w", errToken)
	}
	if token == "" {
		return "", errors.New("auth token not found")
	}
	return token, nil
}

func (c *quotaHistoryCollector) fetch(ctx context.Context, auth *coreauth.Auth, url string, headers map[string]string) ([]byte, error) {
	return c.send(ctx, auth, http.MethodGet, url, headers, nil)
}

func (c *quotaHistoryCollector) send(ctx context.Context, auth *coreauth.Auth, method, url string, headers map[string]string, payload []byte) ([]byte, error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, errRequest := http.NewRequestWithContext(ctx, method, url, reader)
	if errRequest != nil {
		return nil, fmt.Errorf("build request: %w", errRequest)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	status, body, errDo := c.do(auth, req)
	if errDo != nil {
		return nil, fmt.Errorf("request failed: %w", errDo)
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("upstream returned status %d", status)
	}
	return body, nil
}

// fetchAntigravityQuota reads the Gemini pool's windows from the Antigravity quota
// summary, trying each host in turn until one reports a Gemini bucket, like the
// management UI.
func (c *quotaHistoryCollector) fetchAntigravityQuota(ctx context.Context, auth *coreauth.Auth, token string) ([]quotaHistoryWindow, error) {
	projectID := quotaHistoryAntigravityProjectID(auth)
	if projectID == "" {
		return nil, errors.New("antigravity auth missing project_id")
	}
	payload, errMarshal := json.Marshal(map[string]string{"project": projectID})
	if errMarshal != nil {
		return nil, fmt.Errorf("build request: %w", errMarshal)
	}
	c.refreshAntigravityTelemetry(ctx, auth, token, payload)
	headers := map[string]string{
		"Authorization": "Bearer " + token,
		"Content-Type":  "application/json",
		"User-Agent":    misc.AntigravityUserAgentForAuth(auth.ID),
	}
	var lastErr error
	for _, url := range quotaHistoryAntigravityQuotaURLs {
		body, errFetch := c.send(ctx, auth, http.MethodPost, url, headers, payload)
		if errFetch != nil {
			if ctx.Err() != nil {
				return nil, errFetch
			}
			lastErr = errFetch
			continue
		}
		windows, hasGemini := parseAntigravityQuotaHistory(body)
		if hasGemini && len(windows) > 0 {
			return windows, nil
		}
		lastErr = errors.New("quota summary contained no Gemini quota windows")
	}
	return nil, lastErr
}

// refreshAntigravityTelemetry reads the account's telemetry setting with
// fetchUserInfo, which agy calls next to retrieveUserQuotaSummary, at most once
// per quotaHistoryTelemetryRefresh. The setting decides whether the account's
// User-Agent carries datacollection_opt_in=false. Failures keep the last value.
func (c *quotaHistoryCollector) refreshAntigravityTelemetry(ctx context.Context, auth *coreauth.Auth, token string, payload []byte) {
	state := c.state(auth.ID)
	now := c.nowFunc()
	if !state.telemetryCheckedAt.IsZero() && now.Sub(state.telemetryCheckedAt) < quotaHistoryTelemetryRefresh {
		return
	}
	state.telemetryCheckedAt = now
	body, errFetch := c.send(ctx, auth, http.MethodPost, quotaHistoryAntigravityUserInfoURL, map[string]string{
		"Authorization": "Bearer " + token,
		"Content-Type":  "application/json",
		"User-Agent":    misc.AntigravityUserAgentForAuth(auth.ID),
	}, payload)
	if errFetch != nil {
		log.WithError(errFetch).Debug("quota history: antigravity fetchUserInfo failed")
		return
	}
	misc.SetAntigravityTelemetryEnabled(auth.ID, ojson.GetBytes(body, "userSettings.telemetryEnabled").Bool())
}

// quotaHistoryAntigravityProjectID returns the project the Antigravity executor sends
// (metadata project_id), then the attribute fallbacks the management UI reads.
func quotaHistoryAntigravityProjectID(auth *coreauth.Auth) string {
	if projectID := stringValue(auth.Metadata, "project_id"); projectID != "" {
		return projectID
	}
	for _, key := range []string{"project_id", "gemini_virtual_project"} {
		if projectID := strings.TrimSpace(authAttribute(auth, key)); projectID != "" {
			return projectID
		}
	}
	return ""
}

// recordPollFailure backs the credential off exponentially from the poll
// interval, up to quotaHistoryMaxBackoff.
func (c *quotaHistoryCollector) recordPollFailure(auth *coreauth.Auth, provider string, state *quotaHistoryAuthState, now time.Time, errPoll error) {
	state.failures++
	backoff := c.pollInterval
	for i := 1; i < state.failures && backoff < quotaHistoryMaxBackoff; i++ {
		backoff *= 2
	}
	if backoff > quotaHistoryMaxBackoff && c.pollInterval < quotaHistoryMaxBackoff {
		backoff = quotaHistoryMaxBackoff
	}
	state.nextPollAt = now.Add(backoff)
	entry := c.logEntry(auth, provider).WithError(errPoll).WithFields(log.Fields{
		"failures": state.failures,
		"retry_in": backoff.String(),
	})
	if state.failures == 1 {
		entry.Warn("quota history: quota poll failed")
		return
	}
	entry.Debug("quota history: quota poll failed")
}

func (c *quotaHistoryCollector) record(ctx context.Context, auth *coreauth.Auth, provider string, state *quotaHistoryAuthState, at time.Time, source string, windows []quotaHistoryWindow) {
	if quotaHistoryResetEarly(state.windows, windows, at) {
		// A plan change or a claimed reset: the sample should carry the new plan, and a
		// cooldown waiting for the old reset no longer applies.
		if provider == "claude" {
			state.planCheckedAt = c.nowFunc()
			c.refreshClaudePlan(ctx, auth, state)
		}
		if c.resetCooldown != nil {
			c.resetCooldown(ctx, auth)
		}
		if provider == "antigravity" {
			if mgr := c.antigravityManager(); mgr != nil {
				// Antigravity early resets apply to all accounts at once; clear cached
				// windows on inactive accounts so their next poll won't re-trigger it.
				for _, id := range mgr.ResetAntigravityQuotaPool(ctx) {
					if id != auth.ID {
						if other := c.states[id]; other != nil {
							other.windows = nil
						}
					}
				}
			}
		}
	}
	// Advance the schedule even if the write fails, so a broken disk does not
	// turn into an upstream poll on every tick.
	state.lastSample = at
	state.windows = windows
	publishQuotaHistoryRoutingHints(auth.ID, at, windows)
	sample := quotaHistorySample{
		T:         at.UnixMilli(),
		AuthID:    auth.ID,
		AuthIndex: auth.Index,
		FileName:  quotaHistoryFileName(auth),
		Provider:  provider,
		Label:     strings.TrimSpace(auth.Label),
		Email:     authEmail(auth),
		Plan:      quotaHistoryPlan(auth, provider, state),
		Src:       source,
		Windows:   windows,
	}
	if errAppend := c.store.Append(sample); errAppend != nil {
		c.logEntry(auth, provider).WithError(errAppend).Warn("quota history: failed to record sample")
	}
}

// quotaHistoryResetEarly reports whether the 5-hour or weekly usage fell before the
// reset the previous sample reported, as on a plan upgrade or a claimed reset.
func quotaHistoryResetEarly(previous, current []quotaHistoryWindow, at time.Time) bool {
	for _, before := range previous {
		if before.ID != quotaHistoryWindowFiveHour && before.ID != quotaHistoryWindowSevenDay {
			continue
		}
		if before.ResetAt <= at.UnixMilli() {
			continue
		}
		for _, after := range current {
			if after.ID == before.ID && before.Used-after.Used >= quotaHistoryResetDrop {
				return true
			}
		}
	}
	return false
}

// RequestQuotaHistoryPoll asks the collector to poll authID's usage on its next tick,
// so a live read in the management UI is soon recorded with the current plan.
func (h *Handler) RequestQuotaHistoryPoll(authID string) {
	collector := quotaHistoryCollectorFor(h)
	if collector == nil || authID == "" {
		return
	}
	collector.pollRequestsMu.Lock()
	defer collector.pollRequestsMu.Unlock()
	if collector.pollRequests == nil {
		collector.pollRequests = make(map[string]bool)
	}
	collector.pollRequests[authID] = true
}

func (c *quotaHistoryCollector) takePollRequest(authID string) bool {
	c.pollRequestsMu.Lock()
	defer c.pollRequestsMu.Unlock()
	requested := c.pollRequests[authID]
	delete(c.pollRequests, authID)
	return requested
}

// isAntigravityQuotaSummaryRead reports whether an api-call request reads the
// active Antigravity Gemini quota summary from daily-cloudcode-pa. Fallback
// calls to legacy cloudcode-pa are ignored because that host reports a separate
// legacy pool.
func isAntigravityQuotaSummaryRead(method string, target *url.URL) bool {
	if !strings.EqualFold(strings.TrimSpace(method), http.MethodPost) || target == nil {
		return false
	}
	return strings.EqualFold(target.Hostname(), "daily-cloudcode-pa.googleapis.com") &&
		strings.TrimSuffix(target.Path, "/") == "/v1internal:retrieveUserQuotaSummary"
}

// RecordAntigravityAPICallQuota persists the Gemini quota windows returned by a
// manual APICall refresh straight into quota-history without issuing a second
// upstream request or disturbing single-account isolation.
func (h *Handler) RecordAntigravityAPICallQuota(auth *coreauth.Auth, body []byte) {
	collector := quotaHistoryCollectorFor(h)
	if collector == nil || !quotaHistoryEligible(auth) || quotaHistoryProvider(auth) != "antigravity" {
		return
	}
	windows, hasGemini := parseAntigravityQuotaHistory(body)
	if !hasGemini || len(windows) == 0 {
		return
	}
	auth.EnsureIndex()
	now := collector.nowFunc()
	if mgr := collector.antigravityManager(); mgr != nil {
		mgr.NoteAntigravityQuotaPollDone(auth.ID)
	}
	publishQuotaHistoryRoutingHints(auth.ID, now, windows)
	sample := quotaHistorySample{
		T:         now.UnixMilli(),
		AuthID:    auth.ID,
		AuthIndex: auth.Index,
		FileName:  quotaHistoryFileName(auth),
		Provider:  "antigravity",
		Label:     strings.TrimSpace(auth.Label),
		Email:     authEmail(auth),
		Src:       quotaHistorySourcePoll,
		Windows:   windows,
	}
	if errAppend := collector.store.Append(sample); errAppend != nil {
		collector.logEntry(auth, "antigravity").WithError(errAppend).Warn("quota history: failed to record manual antigravity sample")
	}
	collector.pollRequestsMu.Lock()
	if collector.manualSamples == nil {
		collector.manualSamples = make(map[string]quotaHistoryManualSample)
	}
	collector.manualSamples[auth.ID] = quotaHistoryManualSample{at: now, windows: windows}
	collector.pollRequestsMu.Unlock()
}

func (c *quotaHistoryCollector) takeManualSample(authID string) (quotaHistoryManualSample, bool) {
	c.pollRequestsMu.Lock()
	defer c.pollRequestsMu.Unlock()
	sample, ok := c.manualSamples[authID]
	delete(c.manualSamples, authID)
	return sample, ok
}

func (c *quotaHistoryCollector) applyManualSample(ctx context.Context, auth *coreauth.Auth, provider string, state *quotaHistoryAuthState, manual quotaHistoryManualSample) {
	if !state.lastSample.IsZero() && !manual.at.After(state.lastSample) {
		return
	}
	if quotaHistoryResetEarly(state.windows, manual.windows, manual.at) {
		if c.resetCooldown != nil {
			c.resetCooldown(ctx, auth)
		}
		if provider == "antigravity" {
			if mgr := c.antigravityManager(); mgr != nil {
				for _, id := range mgr.ResetAntigravityQuotaPool(ctx) {
					if id != auth.ID {
						if other := c.states[id]; other != nil {
							other.windows = nil
						}
					}
				}
			}
			// ResetAntigravityQuotaPool clears every Antigravity routing hint; restore this account's fresh sample.
			publishQuotaHistoryRoutingHints(auth.ID, manual.at, manual.windows)
		}
	}
	state.lastSample = manual.at
	state.windows = manual.windows
	state.lastPoll = manual.at
	state.failures = 0
	state.nextPollAt = time.Time{}
	if provider == "antigravity" {
		state.lastActivityCount = auth.Success
		state.lastInferenceAt = auth.LastInferenceVerifiedAt
		state.baselineAttempted = true
		state.scheduledPollAt = manual.at.Add(c.antigravityPollInterval())
	}
}

// quotaHistoryResetCooldown lifts the cooldowns of a credential whose quota was reset early.
func (h *Handler) quotaHistoryResetCooldown(ctx context.Context, auth *coreauth.Auth) {
	if h == nil || len(coreauth.CooldownSnapshotForAuth(auth, time.Now())) == 0 {
		return
	}
	h.mu.Lock()
	manager := h.authManager
	h.mu.Unlock()
	if manager == nil {
		return
	}
	entry := log.WithFields(log.Fields{"auth_index": auth.Index, "file_name": quotaHistoryFileName(auth)})
	if _, _, errReset := manager.ResetQuota(ctx, auth.ID); errReset != nil {
		entry.WithError(errReset).Warn("quota history: failed to lift cooldown after an early reset")
		return
	}
	entry.Info("quota history: quota reset early, cooldown lifted")
}

// publishQuotaHistoryRoutingHints shares the weekly window and the 5-hour window
// with the weekly-reset routing strategy, which cannot read quota history itself.
// Only samples with a weekly window speak for the plan's windows.
func publishQuotaHistoryRoutingHints(authID string, at time.Time, windows []quotaHistoryWindow) {
	var weekly, session, fable *quotaHistoryWindow
	for index := range windows {
		switch windows[index].ID {
		case quotaHistoryWindowSevenDay:
			weekly = &windows[index]
		case quotaHistoryWindowFiveHour:
			session = &windows[index]
		case quotaHistoryWindowFable:
			fable = &windows[index]
		}
	}
	if weekly == nil {
		return
	}
	if fable != nil {
		usage := coreauth.FableUsage{UsedPercent: fable.Used}
		if fable.ResetAt > 0 {
			usage.ResetAt = time.UnixMilli(fable.ResetAt)
		}
		coreauth.SetFableUsageHint(authID, usage, at)
	}
	if weekly.ResetAt > 0 {
		coreauth.SetWeeklyQuotaHint(authID, coreauth.WeeklyQuota{
			ResetAt:     time.UnixMilli(weekly.ResetAt),
			UsedPercent: weekly.Used,
		}, at)
	}
	quota := coreauth.SessionQuota{UsedPercent: -1}
	if session != nil {
		quota = coreauth.SessionQuota{Limited: true, UsedPercent: session.Used}
		if session.ResetAt > 0 {
			quota.ResetAt = time.UnixMilli(session.ResetAt)
		}
	}
	coreauth.SetSessionQuotaHint(authID, quota, at)
}

func (c *quotaHistoryCollector) logEntry(auth *coreauth.Auth, provider string) *log.Entry {
	return log.WithFields(log.Fields{
		"provider":   provider,
		"auth_index": auth.Index,
		"file_name":  quotaHistoryFileName(auth),
	})
}

func quotaHistoryPlan(auth *coreauth.Auth, provider string, state *quotaHistoryAuthState) string {
	if state.plan != "" || provider != "codex" {
		return state.plan
	}
	if claims := extractCodexIDTokenClaims(auth); claims != nil {
		if plan, ok := claims["plan_type"].(string); ok {
			return strings.ToLower(strings.TrimSpace(plan))
		}
	}
	return ""
}

func quotaHistoryFileName(auth *coreauth.Auth) string {
	if name := strings.TrimSpace(auth.FileName); name != "" {
		return filepath.Base(name)
	}
	if path := strings.TrimSpace(authAttribute(auth, "path")); path != "" {
		return filepath.Base(path)
	}
	return auth.ID
}

func quotaHistoryClaudeHeaders(token string) map[string]string {
	return map[string]string{
		"User-Agent":     quotaHistoryClaudeUserAgent,
		"Authorization":  "Bearer " + token,
		"Content-Type":   "application/json",
		"anthropic-beta": "oauth-2025-04-20",
	}
}

func quotaHistoryCodexHeaders(token, accountID string) map[string]string {
	headers := map[string]string{
		"Authorization": "Bearer " + token,
		"Content-Type":  "application/json",
		"User-Agent":    quotaHistoryCodexUserAgent,
	}
	if accountID != "" {
		headers["Chatgpt-Account-Id"] = accountID
	}
	return headers
}

// quotaHistoryCodexAccountID resolves the ChatGPT account id like the
// management UI, then falls back to the account_id the Codex executor sends.
func quotaHistoryCodexAccountID(auth *coreauth.Auth) string {
	for _, key := range []string{"chatgpt_account_id", "chatgptAccountId"} {
		if accountID := stringValue(auth.Metadata, key); accountID != "" {
			return accountID
		}
		if accountID := strings.TrimSpace(authAttribute(auth, key)); accountID != "" {
			return accountID
		}
	}
	if claims := extractCodexIDTokenClaims(auth); claims != nil {
		if accountID, ok := claims["chatgpt_account_id"].(string); ok && strings.TrimSpace(accountID) != "" {
			return strings.TrimSpace(accountID)
		}
	}
	return stringValue(auth.Metadata, "account_id")
}
