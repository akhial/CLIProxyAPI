package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const (
	// antigravitySingleAccountIdle is the quiet period required before switching accounts.
	antigravitySingleAccountIdle = 10 * time.Minute
	// antigravitySingleAccountWaitForReset is the longest quota cooldown waited out on
	// the active account instead of switching away.
	antigravitySingleAccountWaitForReset = 30 * time.Minute
	// antigravitySingleAccountRecheckWindow bounds how long after a recent request
	// (including locally refused ones) the collector may recheck a rate-limited account.
	antigravitySingleAccountRecheckWindow = 15 * time.Minute
	// antigravitySingleAccountDrainDemand is how recently a model the active account does
	// not offer must have been requested to drain that account for one that offers it.
	antigravitySingleAccountDrainDemand = 15 * time.Minute
	// antigravitySingleAccountKeepDemand is how long a requested model keeps optional
	// switches away from accounts that do not offer it.
	antigravitySingleAccountKeepDemand = 24 * time.Hour
)

// antigravitySingleAccountGuard keeps Antigravity on one account at a time.
// State is in memory only: a restart forgets the active account.
type antigravitySingleAccountGuard struct {
	mu          sync.Mutex
	active      string
	lastUsed    time.Time
	lastRequest time.Time // tracks request attempts (even local cooldown refusals) for rechecks
	lastModel   string
	probes      int    // lazy catalog probes in flight; keep active account busy like requests
	halted      string // credential whose TOS violation or revoked grant halted Antigravity
	// demand holds when each model offered by some account was last requested.
	demand map[string]time.Time
}

func (g *antigravitySingleAccountGuard) noteDemandLocked(model string, now time.Time) {
	if g.demand == nil {
		g.demand = make(map[string]time.Time)
	}
	for known, at := range g.demand {
		if now.Sub(at) > antigravitySingleAccountKeepDemand {
			delete(g.demand, known)
		}
	}
	g.demand[model] = now
}

// demandedLocked returns the models requested within window, sorted.
func (g *antigravitySingleAccountGuard) demandedLocked(now time.Time, window time.Duration) []string {
	models := make([]string, 0, len(g.demand))
	for model, at := range g.demand {
		if now.Sub(at) <= window {
			models = append(models, model)
		}
	}
	slices.Sort(models)
	return models
}

func (g *antigravitySingleAccountGuard) activateLocked(authID string, now time.Time) {
	if authID == "" || authID == g.active {
		return
	}
	if g.active != "" {
		log.Infof("antigravity single-account: switching from %s to %s", g.active, authID)
	}
	g.active, g.lastUsed = authID, now
}

func (g *antigravitySingleAccountGuard) touchLocked(authID string, now time.Time) {
	if g.active != "" && g.active == authID && now.After(g.lastUsed) {
		g.lastUsed = now
	}
}

func (g *antigravitySingleAccountGuard) haltLocked(authID, reason string) {
	if g.halted != "" {
		return
	}
	g.halted = authID
	log.Errorf("antigravity single-account: stopping all Antigravity traffic after %s on credential %s; restart the proxy to resume", reason, authID)
}

func (g *antigravitySingleAccountGuard) haltedErrorLocked() error {
	return wrapRequestStopError(&Error{
		Code:       "antigravity_halted",
		Message:    fmt.Sprintf("Antigravity is stopped after a TOS violation or revoked grant on credential %s; restart the proxy to resume", g.halted),
		HTTPStatus: http.StatusServiceUnavailable,
	})
}

func (m *Manager) antigravitySingleAccountEnabled() bool {
	if m == nil {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return cfg != nil && !cfg.Home.Enabled && cfg.Antigravity.SingleAccount
}

// pickNextMixedGuarded narrows Antigravity selection to the single active account
// and rejects picks invalidated by a concurrent switch or halt before dispatch.
func (m *Manager) pickNextMixedGuarded(ctx context.Context, providers []string, routeModel string, pickOpts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, error) {
	if !hasAntigravityProvider(providers) || !m.antigravitySingleAccountEnabled() {
		return m.pickNextMixed(ctx, providers, routeModel, pickOpts, tried)
	}
	now := time.Now()
	excluded, _, errGuard := m.resolveAntigravityAccount(ctx, routeModel, now, func(g *antigravitySingleAccountGuard, allowed string) {
		g.activateLocked(allowed, now)
		if now.After(g.lastRequest) {
			g.lastRequest = now
		}
		if trimmed := strings.TrimSpace(routeModel); trimmed != "" {
			g.lastModel = trimmed
		}
	})
	if errGuard != nil && len(providers) == 1 {
		return nil, nil, "", m.antigravityCooldownError(ctx, errGuard, providers, routeModel, pickOpts, now)
	}
	auth, executor, provider, errPick := m.pickNextMixed(ctx, providers, routeModel, pickOpts, mergeAuthIDs(tried, excluded))
	if errPick != nil {
		errPick = m.antigravityCooldownError(ctx, errPick, providers, routeModel, pickOpts, now)
	}
	if errPick == nil && auth != nil && canonicalSchedulingProvider(provider) == "antigravity" {
		if errUse := m.confirmAntigravityPick(auth.ID, time.Now()); errUse != nil {
			return nil, nil, "", errUse
		}
	}
	return auth, executor, provider, errPick
}

// antigravityQueryExclusions returns excluded Antigravity credentials without
// changing guard state, for read-only queries like HasAlternativeTargetForModel.
func (m *Manager) antigravityQueryExclusions(ctx context.Context, providers []string, model string) (map[string]struct{}, bool) {
	if !hasAntigravityProvider(providers) || !m.antigravitySingleAccountEnabled() {
		return nil, false
	}
	excluded, _, errGuard := m.resolveAntigravityAccount(ctx, model, time.Now(), nil)
	if errGuard != nil && len(providers) == 1 {
		return nil, true
	}
	return excluded, false
}

// runAntigravityDiscovery keeps lazy catalog probes off excluded accounts and
// counts the probe as busy under the guard lock. On return, it renews lastUsed
// if the allowed account was unblocked at the start or end (when discovery may
// have contacted it) and is still active.
func (m *Manager) runAntigravityDiscovery(ctx context.Context, model string, discover func(context.Context, string)) {
	if !m.antigravitySingleAccountEnabled() {
		discover(ctx, model)
		return
	}
	now := time.Now()
	excluded, allowed, _ := m.resolveAntigravityAccount(ctx, model, now, func(g *antigravitySingleAccountGuard, id string) {
		g.activateLocked(id, now)
		g.probes++
	})
	existing, _ := ctx.Value(lazyCatalogExcludedAuthsKey{}).(map[string]struct{})
	discoveryCtx := withLazyAntigravityCatalogExcludedAuths(ctx, mergeAuthIDs(existing, excluded))
	if allowed == "" {
		discover(discoveryCtx, model)
		return
	}
	unblocked := func(at time.Time) bool {
		auth, ok := m.GetByID(allowed)
		if !ok {
			return false
		}
		blocked, _, _ := isAuthBlockedForModelWithOptions(nil, auth, m.antigravitySingleAccountModel(auth, model), at, false)
		return !blocked
	}
	usableAtStart := unblocked(time.Now())
	defer func() {
		end := time.Now()
		usable := usableAtStart || unblocked(end)
		g := &m.antigravityGuard
		g.mu.Lock()
		g.probes--
		if usable {
			g.touchLocked(allowed, end)
		}
		g.mu.Unlock()
	}()
	discover(discoveryCtx, model)
}

// confirmAntigravityPick renews lastUsed right before dispatch and rejects picks
// made stale by a concurrent switch or halt.
func (m *Manager) confirmAntigravityPick(authID string, now time.Time) error {
	if !m.antigravitySingleAccountEnabled() || authID == "" {
		return nil
	}
	g := &m.antigravityGuard
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.halted != "" {
		return g.haltedErrorLocked()
	}
	if g.active != authID {
		return errAntigravitySwitchWait()
	}
	g.touchLocked(authID, now)
	return nil
}

// AntigravityQuotaPollAllowed gates background quota polls: none after a halt;
// baseline polls are allowed for any account without renewing lastUsed, while
// activity/recheck polls require the active account (or none active yet) and
// renew lastUsed so another account cannot take over within 10 minutes.
func (m *Manager) AntigravityQuotaPollAllowed(authID string, baseline bool) bool {
	if !m.antigravitySingleAccountEnabled() {
		return true
	}
	g := &m.antigravityGuard
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.halted != "" || (!baseline && g.active != "" && g.active != authID) {
		return false
	}
	g.touchLocked(authID, time.Now())
	return true
}

// NoteAntigravityQuotaPollDone renews lastUsed when a poll of the active account
// finishes so the 10-minute isolation gap runs from the end of the poll.
func (m *Manager) NoteAntigravityQuotaPollDone(authID string) {
	if authID != "" {
		m.touchAntigravityActive(authID)
	}
}

// AntigravityQuotaRecheckDue reports whether the collector may poll authID
// without new successes to detect an early reset: only for a rate-limited active
// account with a recent request and no switchable alternative (otherwise polling
// would renew lastUsed and push back the normal switch).
func (m *Manager) AntigravityQuotaRecheckDue(authID string) bool {
	if !m.antigravitySingleAccountEnabled() || authID == "" {
		return false
	}
	now := time.Now()
	g := &m.antigravityGuard
	g.mu.Lock()
	eligible := g.halted == "" && g.active == authID &&
		!g.lastRequest.IsZero() && now.Sub(g.lastRequest) <= antigravitySingleAccountRecheckWindow
	lastModel := g.lastModel
	g.mu.Unlock()
	if !eligible {
		return false
	}
	auths := m.antigravityAuths()
	current := findEnabledAuth(auths, authID)
	if current == nil || !hasQuotaCooldown(current, now) {
		return false
	}
	return m.pickNextAntigravityAccount(auths, current, lastModel, now) == ""
}

// AntigravityRecoveryCheckDue reports whether authID is an inactive account still
// marked as out of quota. An early reset on it goes unseen, as inactive accounts are
// not polled, so the collector reads its quota now and then.
func (m *Manager) AntigravityRecoveryCheckDue(authID string) bool {
	if !m.antigravitySingleAccountEnabled() || authID == "" {
		return false
	}
	g := &m.antigravityGuard
	g.mu.Lock()
	eligible := g.halted == "" && g.active != authID
	g.mu.Unlock()
	if !eligible {
		return false
	}
	now := time.Now()
	auth := findEnabledAuth(m.antigravityAuths(), authID)
	return auth != nil && (hasQuotaCooldown(auth, now) || antigravityQuotaHintExhausted(authID, now))
}

// RefreshAntigravityForQuotaRecheck refreshes an expired token on the active
// account, or on one due for a recovery check, via the manager's refresh path so
// the collector can poll it.
func (m *Manager) RefreshAntigravityForQuotaRecheck(ctx context.Context, auth *Auth) (string, error) {
	if !m.antigravitySingleAccountEnabled() || auth == nil ||
		canonicalSchedulingProvider(executorKeyFromAuth(auth)) != "antigravity" || isAuthDisabled(auth) {
		return "", errors.New("antigravity quota recheck refresh not allowed")
	}
	g := &m.antigravityGuard
	g.mu.Lock()
	allowed := g.halted == "" && g.active == auth.ID
	g.mu.Unlock()
	if !allowed && !m.AntigravityRecoveryCheckDue(auth.ID) {
		return "", errors.New("antigravity account is neither active nor due for a recovery check")
	}
	refreshed, errRefresh := m.refreshAuthForRequestAtEpoch(ctx, auth.ID, "", auth.RegistrationEpoch)
	if errRefresh != nil {
		return "", errRefresh
	}
	token := strings.TrimSpace(authAccessToken(refreshed))
	if token == "" {
		return "", errors.New("refreshed antigravity auth missing access token")
	}
	return token, nil
}

// observeAntigravityInFlightEnd renews lastUsed when an Antigravity request or
// stream scope ends, including client cancellation that bypasses markResult.
func (m *Manager) observeAntigravityInFlightEnd(provider string) {
	if canonicalSchedulingProvider(provider) == "antigravity" {
		m.touchAntigravityActive("")
	}
}

// touchAntigravityActive renews lastUsed for authID (or g.active when empty).
func (m *Manager) touchAntigravityActive(authID string) {
	if !m.antigravitySingleAccountEnabled() {
		return
	}
	g := &m.antigravityGuard
	g.mu.Lock()
	if authID == "" {
		authID = g.active
	}
	g.touchLocked(authID, time.Now())
	g.mu.Unlock()
}

// ResetAntigravityQuotaPool propagates an early Antigravity quota reset across
// all Antigravity accounts in single-account mode (Antigravity resets the whole
// pool at once while inactive accounts are not polled). Returns the reset IDs.
func (m *Manager) ResetAntigravityQuotaPool(ctx context.Context) []string {
	if !m.antigravitySingleAccountEnabled() {
		return nil
	}
	now := time.Now()
	auths := m.antigravityAuths()
	ids := make([]string, 0, len(auths))
	lifted := 0
	for _, auth := range auths {
		ids = append(ids, auth.ID)
		clearQuotaHints(auth.ID)
		if !hasQuotaCooldown(auth, now) {
			continue
		}
		if _, _, errReset := m.ResetQuota(ctx, auth.ID); errReset != nil {
			log.WithError(errReset).WithField("auth_id", auth.ID).Warn("antigravity single-account: failed to lift cooldown after pool-wide early reset")
			continue
		}
		lifted++
	}
	log.Infof("antigravity single-account: early quota reset applied to %d account(s) (%d cooldown(s) lifted)", len(ids), lifted)
	return ids
}

func (m *Manager) observeAntigravitySingleAccountResult(result Result) {
	if !m.antigravitySingleAccountEnabled() || canonicalSchedulingProvider(result.Provider) != "antigravity" {
		return
	}
	g := &m.antigravityGuard
	g.mu.Lock()
	defer g.mu.Unlock()
	g.touchLocked(result.AuthID, time.Now())
	if result.Error != nil &&
		(isTOSViolationResultError(result.Error) || result.Error.Code == antigravityTerminalOAuthGrantCode) {
		g.haltLocked(result.AuthID, result.Error.Code)
	}
}

func (m *Manager) haltAntigravitySingleAccountOnRefreshError(provider, authID string, err error) {
	if !m.antigravitySingleAccountEnabled() || canonicalSchedulingProvider(provider) != "antigravity" ||
		(!isAntigravityRevokedGrantError(err) && !isTOSViolationError(err)) {
		return
	}
	g := &m.antigravityGuard
	g.mu.Lock()
	defer g.mu.Unlock()
	g.haltLocked(authID, "refresh failure")
}

// resolveAntigravityAccount picks the single allowed Antigravity account for
// model at now, runs onAllowed under the guard lock when an account is allowed
// (nil for read-only queries), and returns all other Antigravity IDs as excluded.
func (m *Manager) resolveAntigravityAccount(ctx context.Context, model string, now time.Time, onAllowed func(g *antigravitySingleAccountGuard, allowed string)) (map[string]struct{}, string, error) {
	auths := m.antigravityAuths()
	busy := m.otherAntigravityRequestsInFlight(ctx)

	g := &m.antigravityGuard
	g.mu.Lock()
	var allowed string
	var errGuard error
	if g.halted != "" {
		errGuard = g.haltedErrorLocked()
	} else {
		if trimmed := strings.TrimSpace(model); onAllowed != nil && slices.ContainsFunc(auths, func(auth *Auth) bool {
			return m.antigravityOffersModel(auth, trimmed)
		}) {
			g.noteDemandLocked(trimmed, now)
		}
		recent := busy || g.probes > 0 || (!g.lastUsed.IsZero() && now.Sub(g.lastUsed) < antigravitySingleAccountIdle)
		allowed, errGuard = m.chooseAntigravityAccount(auths, g, recent, model, now)
		if onAllowed != nil && allowed != "" {
			onAllowed(g, allowed)
		}
	}
	g.mu.Unlock()

	excluded := make(map[string]struct{}, len(auths))
	for _, auth := range auths {
		if auth.ID != allowed {
			excluded[auth.ID] = struct{}{}
		}
	}
	return excluded, allowed, errGuard
}

// chooseAntigravityAccount decides which account may serve model. The guard lock must be held.
func (m *Manager) chooseAntigravityAccount(auths []*Auth, g *antigravitySingleAccountGuard, recent bool, model string, now time.Time) (string, error) {
	active := g.active
	current := findEnabledAuth(auths, active)
	if current != nil && (subscriptionEnded(current, now) || selectorExcludesZeroWeight(m.Selector()) && authWeight(current) <= 0) {
		// An account whose subscription ended, or with zero weight under the weighted
		// selector, is never served, so treat it as removed.
		current = nil
	}
	if current != nil {
		keeping := m.antigravityAuthsKeepingModels(auths, current, g.demandedLocked(now, antigravitySingleAccountKeepDemand))
		exhausted, until := m.antigravityAccountExhausted(current, model, now)
		if !exhausted {
			if next := m.pickAntigravityAccountForMissingModel(auths, current, model, g.demandedLocked(now, antigravitySingleAccountDrainDemand), now); next != "" {
				if recent {
					// Drain every model, as for an exhausted account: side models the
					// active account does offer (flash-lite titles) must not keep
					// renewing the idle gap and pin Antigravity to it.
					return "", errAntigravitySwitchWait()
				}
				return next, nil
			}
			if !recent {
				if better := m.betterIdleAntigravityAccount(keeping, current, model, now); better != "" {
					return better, nil
				}
			}
			return current.ID, nil
		}
		if long, _ := antigravitySharedPoolExhausted(current, now); !long && !usesAntigravitySharedPool(current, m.antigravitySingleAccountModel(current, model)) {
			// Only this side model's own quota ran out: report its cooldown. Switching
			// would move every other model off an account that can still serve them.
			return current.ID, nil
		}
		next := m.pickNextAntigravityAccount(keeping, current, model, now)
		if next == "" {
			next = m.pickNextAntigravityAccount(auths, current, model, now)
		}
		if next == "" {
			// No account with quota is ready: stay on current, but serve no model on it.
			return m.refuseExhaustedAntigravityAccount(current, model, until, now)
		}
		if recent {
			// Drain: send no more traffic of any model to the exhausted account, so
			// side models with their own quota (flash-lite titles) cannot keep
			// renewing the idle gap and pin Antigravity to it.
			return "", errAntigravitySwitchWait()
		}
		return next, nil
	}
	if active != "" && recent {
		// Active account was removed or disabled; still honor the 10-minute idle gap.
		return "", errAntigravitySwitchWait()
	}
	id := m.pickNextAntigravityAccount(auths, nil, model, now)
	if first := findEnabledAuth(auths, id); first != nil {
		if exhausted, until := m.antigravityAccountExhausted(first, model, now); exhausted {
			// Every account is exhausted; the pick only reports the soonest cooldown.
			return m.refuseExhaustedAntigravityAccount(first, model, until, now)
		}
	}
	return id, nil
}

// antigravityOffersModel reports whether auth published a catalog with model.
func (m *Manager) antigravityOffersModel(auth *Auth, model string) bool {
	return model != "" && !isAuthDisabled(auth) && m.authSupportsRouteModel(registry.GetGlobalRegistry(), auth, model)
}

// antigravityLacksModel reports whether auth published a catalog without model.
// A cold account, with no catalog yet, is not known to lack anything.
func (m *Manager) antigravityLacksModel(auth *Auth, model string) bool {
	registryRef := registry.GetGlobalRegistry()
	return model != "" && !m.authSupportsRouteModel(registryRef, auth, model) && len(registryRef.GetModelsForClient(auth.ID)) > 0
}

// antigravityAuthsKeepingModels returns the auths that lack none of the models current offers.
func (m *Manager) antigravityAuthsKeepingModels(auths []*Auth, current *Auth, models []string) []*Auth {
	offered := make([]string, 0, len(models))
	for _, model := range models {
		if !m.antigravityLacksModel(current, model) {
			offered = append(offered, model)
		}
	}
	keeping := make([]*Auth, 0, len(auths))
	for _, auth := range auths {
		if !slices.ContainsFunc(offered, func(model string) bool { return m.antigravityLacksModel(auth, model) }) {
			keeping = append(keeping, auth)
		}
	}
	return keeping
}

// pickAntigravityAccountForMissingModel returns a usable account to replace current when
// current's published catalog lacks model or another recently demanded model, or "".
// The replacement must have published the missing model, so a mistyped name never drains
// the active account, and must keep the demanded models current offers, so accounts with
// disjoint catalogs do not take turns.
func (m *Manager) pickAntigravityAccountForMissingModel(auths []*Auth, current *Auth, model string, demanded []string, now time.Time) string {
	models := append([]string{strings.TrimSpace(model)}, demanded...)
	var keeping []*Auth
	for _, missing := range models {
		if !m.antigravityLacksModel(current, missing) {
			continue
		}
		if keeping == nil {
			keeping = m.antigravityAuthsKeepingModels(auths, current, models)
		}
		offering := make([]*Auth, 0, len(keeping))
		for _, auth := range keeping {
			if m.antigravityOffersModel(auth, missing) {
				offering = append(offering, auth)
			}
		}
		if next := m.pickNextAntigravityAccount(offering, current, missing, now); next != "" {
			return next
		}
	}
	return ""
}

// refuseExhaustedAntigravityAccount keeps an exhausted account from serving any model.
// For the model in a quota cooldown it returns the account so the selector reports
// that cooldown; other models (flash-lite, with their own quota) get the same
// cooldown as an error and never reach the account, so they cannot renew the idle gap.
func (m *Manager) refuseExhaustedAntigravityAccount(auth *Auth, model string, until, now time.Time) (string, error) {
	if exhausted, _ := m.hasLongQuotaCooldown(auth, model, now); exhausted {
		return auth.ID, nil
	}
	return "", newModelCooldownError(model, "antigravity", until.Sub(now))
}

// antigravityCooldownError corrects the reset time of a cooldown error, which reflects
// only the active account's cooldown for model, to when Antigravity can serve model again.
func (m *Manager) antigravityCooldownError(ctx context.Context, err error, providers []string, model string, opts cliproxyexecutor.Options, now time.Time) error {
	var cooldown *modelCooldownError
	if !errors.As(err, &cooldown) || cooldown == nil || pinnedAuthIDFromMetadata(opts.Metadata) != "" {
		return err
	}
	at := m.antigravityBackAt(ctx, model, now)
	resetIn := at.Sub(now)
	// A resetIn of zero means the pick failed for another reason than a cooldown.
	if at.IsZero() || resetIn <= 0 || (resetIn-cooldown.resetIn).Abs() < time.Second ||
		(len(providers) > 1 && resetIn > cooldown.resetIn) { // another provider is back first
		return err
	}
	return cooldown.withAntigravityReset(resetIn)
}

// antigravityBackAt returns when the active account, or another one after a switch, can
// serve model again, judging by the current cooldowns. It is zero when that is unknown.
func (m *Manager) antigravityBackAt(ctx context.Context, model string, now time.Time) time.Time {
	g := &m.antigravityGuard
	g.mu.Lock()
	active, lastUsed, probing, halted := g.active, g.lastUsed, g.probes > 0, g.halted
	g.mu.Unlock()
	if halted != "" {
		return time.Time{}
	}
	if probing || m.otherAntigravityRequestsInFlight(ctx) {
		lastUsed = now // the idle gap starts when they end
	}
	auths := m.antigravityAuths()
	current := findEnabledAuth(auths, active)
	excludeZeroWeight := selectorExcludesZeroWeight(m.Selector())
	if current != nil && (subscriptionEnded(current, now) || excludeZeroWeight && authWeight(current) <= 0) {
		current = nil // never served, see chooseAntigravityAccount
	}
	var backAt, switchUntil time.Time
	if current != nil {
		backAt, switchUntil = m.antigravityAccountBackAt(current, model, now)
		if long, next := m.hasLongQuotaCooldown(current, model, now); long && usesAntigravitySharedPool(current, m.antigravitySingleAccountModel(current, model)) {
			switchUntil = laterTime(switchUntil, next.Add(-antigravitySingleAccountWaitForReset))
		}
		if m.antigravityLacksModel(current, strings.TrimSpace(model)) || subscriptionEnded(current, backAt) {
			backAt = time.Time{} // it will not serve model then
		}
	}
	for _, auth := range auths {
		if isAuthDisabled(auth) || (excludeZeroWeight && authWeight(auth) <= 0) || m.antigravityLacksModel(auth, strings.TrimSpace(model)) {
			continue
		}
		if !m.lazyAntigravityCatalogEnabled() && !m.antigravityOffersModel(auth, strings.TrimSpace(model)) {
			// Outside lazy mode, a switch to a cold account never loads its catalog, so it
			// may leave Antigravity unable to serve model.
			return time.Time{}
		}
		if auth == current {
			continue
		}
		at, _ := m.antigravityAccountBackAt(auth, model, now)
		if at.IsZero() {
			continue
		}
		at = laterTime(at, lastUsed.Add(antigravitySingleAccountIdle))
		// Once the active account's cooldown is short enough to wait out, it is kept. Clients
		// get whole seconds, rounded up.
		canSwitch := current == nil || at.Add(time.Second).Before(switchUntil)
		if canSwitch && !subscriptionEnded(auth, at) && (backAt.IsZero() || at.Before(backAt)) {
			backAt = at
		}
	}
	return backAt
}

// antigravityAccountBackAt returns when auth can serve model again (zero when unknown)
// and when it stops being out of the shared pool (zero when it is not out of it).
func (m *Manager) antigravityAccountBackAt(auth *Auth, model string, now time.Time) (backAt, poolBackAt time.Time) {
	for stateModel := range auth.ModelStates {
		if long, next := hasLongQuotaCooldownFor(auth, stateModel, now); long && usesAntigravitySharedPool(auth, stateModel) {
			// See antigravitySharedPoolExhausted: only a long cooldown blocks every model.
			poolBackAt = laterTime(poolBackAt, next.Add(-antigravitySingleAccountWaitForReset))
		}
	}
	blocked, reason, next := isAuthBlockedForModelWithOptions(nil, auth, m.antigravitySingleAccountModel(auth, model), now, false)
	if blocked && (reason != blockReasonCooldown || next.IsZero()) {
		return time.Time{}, poolBackAt
	}
	return laterTime(now, laterTime(next, poolBackAt)), poolBackAt
}

// hasLongQuotaCooldown reports whether auth is in a non-capacity quota cooldown
// for model ending more than antigravitySingleAccountWaitForReset from now.
// It also returns when that cooldown ends.
func (m *Manager) hasLongQuotaCooldown(auth *Auth, model string, now time.Time) (bool, time.Time) {
	return hasLongQuotaCooldownFor(auth, m.antigravitySingleAccountModel(auth, model), now)
}

// antigravityAccountExhausted reports whether auth is in a long quota cooldown for
// model or is out of the shared pool, and when the earliest such cooldown ends.
func (m *Manager) antigravityAccountExhausted(auth *Auth, model string, now time.Time) (bool, time.Time) {
	exhausted, until := m.hasLongQuotaCooldown(auth, model, now)
	if long, next := antigravitySharedPoolExhausted(auth, now); long && (!exhausted || next.Before(until)) {
		exhausted, until = true, next
	}
	return exhausted, until
}

// antigravitySharedPoolExhausted reports whether auth is in a long quota cooldown for
// any model on the shared Gemini pool (Neon, Carbon, ...), and when the earliest one
// ends. Running out of that pool counts as running out of everything, side models with
// their own quota included. A side model's cooldown says nothing about the shared pool,
// so it blocks only that model.
func antigravitySharedPoolExhausted(auth *Auth, now time.Time) (bool, time.Time) {
	var exhausted bool
	var until time.Time
	for stateModel := range auth.ModelStates {
		long, next := hasLongQuotaCooldownFor(auth, stateModel, now)
		if long && (!exhausted || next.Before(until)) && usesAntigravitySharedPool(auth, stateModel) {
			exhausted, until = true, next
		}
	}
	return exhausted, until
}

// usesAntigravitySharedPool reports whether model draws on the shared Gemini pool.
// Claude and GPT models, flash-lite and image models have quotas of their own.
func usesAntigravitySharedPool(auth *Auth, model string) bool {
	model = strings.ToLower(canonicalModelKey(model))
	model = model[strings.LastIndex(model, "/")+1:]
	return strings.HasPrefix(model, "gemini-") &&
		!strings.Contains(model, "flash-lite") &&
		!isAntigravityImageModel(auth, model)
}

// isAntigravityImageModel reports whether the lowercase model generates images, by name
// or by the account's saved catalog. An expired catalog still counts, because a cooldown
// can outlive it.
func isAntigravityImageModel(auth *Auth, model string) bool {
	if strings.Contains(model, "nano-banana") || strings.Contains(model, "-image") {
		return true
	}
	hints, _ := auth.Metadata["antigravity_capability_hints"].(map[string]any)
	if hints["tieredModelIds"] == nil {
		return false
	}
	doc := ojson.NewDocString("{}")
	if errSet := doc.Set("tieredModelIds", hints["tieredModelIds"]); errSet != nil {
		return false
	}
	tiered := parseAntigravityTieredModelConfigFromResult(doc.Get("@this"))
	return tiered != nil && slices.Contains(tiered.ImageGeneration, model)
}

func hasLongQuotaCooldownFor(auth *Auth, checkModel string, now time.Time) (bool, time.Time) {
	blocked, reason, next := isAuthBlockedForModelWithOptions(nil, auth, checkModel, now, false)
	long := blocked &&
		reason == blockReasonCooldown &&
		isQuotaCooldownBlock(auth, checkModel, now) &&
		!isCapacityCooldown(auth, checkModel) &&
		!next.IsZero() && next.Sub(now) > antigravitySingleAccountWaitForReset
	return long, next
}

const (
	antigravityTierKnownReset = iota
	antigravityTierUnknownReset
	antigravityTierExhaustedHint
	antigravityTierBlocked
)

type antigravityCandidate struct {
	id       string
	cold     bool
	tier     int
	deadline time.Time
	limited  bool
}

func antigravityUsableCandidate(auth *Auth, cold bool, now time.Time) antigravityCandidate {
	deadline, limited := WeeklyResetRouting(auth, now)
	tier := antigravityTierKnownReset
	switch {
	case antigravityQuotaHintExhausted(auth.ID, now):
		tier = antigravityTierExhaustedHint
	case deadline.IsZero():
		tier = antigravityTierUnknownReset
	}
	return antigravityCandidate{id: auth.ID, cold: cold, tier: tier, deadline: deadline, limited: limited}
}

// selectBestAntigravityCandidate applies the same priority rule as weekly-reset
// routing: earliest tier (known reset -> unknown reset -> exhausted hint -> blocked),
// then earliest effective deadline with WeeklyResetTieBand giving 5h-limited
// accounts priority within the tie band, then warm (published catalog) over cold,
// then lexical ID.
func selectBestAntigravityCandidate(candidates []antigravityCandidate) (antigravityCandidate, bool) {
	if len(candidates) == 0 {
		return antigravityCandidate{}, false
	}
	bestTier := candidates[0].tier
	for _, cand := range candidates[1:] {
		if cand.tier < bestTier {
			bestTier = cand.tier
		}
	}
	top := make([]antigravityCandidate, 0, len(candidates))
	for _, cand := range candidates {
		if cand.tier == bestTier {
			top = append(top, cand)
		}
	}
	if bestTier == antigravityTierKnownReset {
		earliest := top[0].deadline
		for _, cand := range top[1:] {
			if cand.deadline.Before(earliest) {
				earliest = cand.deadline
			}
		}
		band := make([]antigravityCandidate, 0, len(top))
		limitedInBand := false
		for _, cand := range top {
			if !cand.deadline.After(earliest.Add(WeeklyResetTieBand)) {
				band = append(band, cand)
				limitedInBand = limitedInBand || cand.limited
			}
		}
		var best antigravityCandidate
		haveBest := false
		for _, cand := range band {
			if limitedInBand && !cand.limited {
				continue
			}
			if !haveBest ||
				cand.deadline.Before(best.deadline) ||
				(cand.deadline.Equal(best.deadline) && !cand.cold && best.cold) ||
				(cand.deadline.Equal(best.deadline) && cand.cold == best.cold && cand.id < best.id) {
				best, haveBest = cand, true
			}
		}
		return best, haveBest
	}
	best := top[0]
	for _, cand := range top[1:] {
		if cand.deadline.IsZero() != best.deadline.IsZero() {
			if !cand.deadline.IsZero() {
				best = cand
			}
			continue
		}
		if !cand.deadline.Equal(best.deadline) {
			if cand.deadline.Before(best.deadline) {
				best = cand
			}
			continue
		}
		if cand.cold != best.cold {
			if !cand.cold {
				best = cand
			}
			continue
		}
		if cand.id < best.id {
			best = cand
		}
	}
	return best, true
}

// betterIdleAntigravityAccount returns a higher-priority eligible account when
// Antigravity has already been idle for the full isolation gap and current is
// usable (not waiting out a short cooldown). Switching requires a strictly better
// tier or an effective deadline ahead of current by more than WeeklyResetTieBand
// (or a 5h-limited account within the tie band when current is not limited), so
// accounts with nearly equal deadlines do not flap.
func (m *Manager) betterIdleAntigravityAccount(auths []*Auth, current *Auth, model string, now time.Time) string {
	if blocked, _, _ := isAuthBlockedForModelWithOptions(nil, current, m.antigravitySingleAccountModel(current, model), now, false); blocked {
		return ""
	}
	cur := antigravityUsableCandidate(current, false, now)
	alt, ok := m.pickNextAntigravityCandidate(auths, current, model, now)
	if !ok || alt.tier == antigravityTierBlocked {
		return ""
	}
	if alt.tier != cur.tier {
		if alt.tier < cur.tier {
			return alt.id
		}
		return ""
	}
	if alt.tier != antigravityTierKnownReset {
		return ""
	}
	if alt.deadline.Add(WeeklyResetTieBand).Before(cur.deadline) {
		return alt.id
	}
	if !alt.deadline.After(cur.deadline.Add(WeeklyResetTieBand)) && alt.limited && !cur.limited {
		return alt.id
	}
	return ""
}

// pickNextAntigravityAccount returns the best eligible account other than current.
// Accounts that published a catalog without model are skipped; cold accounts with an
// unknown catalog remain eligible and tie-break behind warm accounts at equal priority.
// Priority follows WeeklyResetRouting: known weekly reset (earliest effective deadline,
// 5h-limited first within WeeklyResetTieBand), unknown reset, exhausted hints, and
// (only when current is nil) blocked accounts freeing up soonest so the caller reports
// a cooldown.
func (m *Manager) pickNextAntigravityAccount(auths []*Auth, current *Auth, model string, now time.Time) string {
	best, ok := m.pickNextAntigravityCandidate(auths, current, model, now)
	if !ok {
		return ""
	}
	return best.id
}

func (m *Manager) pickNextAntigravityCandidate(auths []*Auth, current *Auth, model string, now time.Time) (antigravityCandidate, bool) {
	registryRef := registry.GetGlobalRegistry()
	excludeZeroWeight := selectorExcludesZeroWeight(m.Selector())
	hasModel := strings.TrimSpace(model) != ""

	candidates := make([]antigravityCandidate, 0, len(auths))
	for _, auth := range auths {
		if auth == current || isAuthDisabled(auth) || subscriptionEnded(auth, now) || (excludeZeroWeight && authWeight(auth) <= 0) {
			continue
		}
		cold := false
		if hasModel && !m.authSupportsRouteModel(registryRef, auth, model) {
			if len(registryRef.GetModelsForClient(auth.ID)) > 0 {
				continue
			}
			cold = true
		}
		blocked, _, next := isAuthBlockedForModelWithOptions(nil, auth, m.antigravitySingleAccountModel(auth, model), now, false)
		if !blocked {
			// An account out of the shared pool is no replacement, even for a model
			// with its own quota; switching to it would hop between exhausted accounts.
			blocked, next = m.antigravityAccountExhausted(auth, model, now)
		}
		if blocked {
			if current != nil {
				continue
			}
			candidates = append(candidates, antigravityCandidate{id: auth.ID, cold: cold, tier: antigravityTierBlocked, deadline: next})
			continue
		}
		candidates = append(candidates, antigravityUsableCandidate(auth, cold, now))
	}
	return selectBestAntigravityCandidate(candidates)
}

func (m *Manager) antigravityAuths() []*Auth {
	m.mu.RLock()
	defer m.mu.RUnlock()
	auths := make([]*Auth, 0, len(m.auths))
	for _, auth := range m.auths {
		if canonicalSchedulingProvider(executorKeyFromAuth(auth)) == "antigravity" {
			auths = append(auths, auth.Clone())
		}
	}
	return auths
}

func (m *Manager) antigravitySingleAccountModel(auth *Auth, model string) string {
	if resolved := strings.TrimSpace(m.selectionModelForAuth(auth, model)); resolved != "" {
		return resolved
	}
	return model
}

// otherAntigravityRequestsInFlight reports whether an Antigravity request other
// than the one in ctx is still running, streams included.
func (m *Manager) otherAntigravityRequestsInFlight(ctx context.Context) bool {
	t := m.inFlightTracker
	if t == nil {
		return false
	}
	var own *inFlightScope
	if ctx != nil {
		own, _ = ctx.Value(inFlightScopeContextKey{}).(*inFlightScope)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	n := t.byProvider["antigravity"]
	if _, tracked := t.inflightScopes[own]; tracked && own.provider == "antigravity" {
		n--
	}
	return n > 0
}

func findEnabledAuth(auths []*Auth, id string) *Auth {
	if id == "" {
		return nil
	}
	for _, auth := range auths {
		if auth.ID == id && !isAuthDisabled(auth) {
			return auth
		}
	}
	return nil
}

// isCapacityCooldown reports whether the cooldown came from MODEL_CAPACITY_EXHAUSTED
// (server load rather than the account's quota).
func isCapacityCooldown(auth *Auth, model string) bool {
	state := existingModelState(auth, model)
	return state != nil && state.LastError != nil && strings.Contains(state.LastError.Message, "MODEL_CAPACITY_EXHAUSTED")
}

func hasQuotaCooldown(auth *Auth, now time.Time) bool {
	for _, view := range CooldownSnapshotForAuth(auth, now) {
		if view.Reason == "quota" || view.Reason == "credential_quota" {
			return true
		}
	}
	return false
}

func antigravityQuotaHintExhausted(authID string, now time.Time) bool {
	if weekly, _, ok := WeeklyQuotaHint(authID); ok && weekly.UsedPercent >= 100 && weekly.ResetAt.After(now) {
		return true
	}
	session, _, ok := SessionQuotaHint(authID)
	return ok && session.UsedPercent >= 100 && session.ResetAt.After(now)
}

func errAntigravitySwitchWait() error {
	waitMinutes := int(antigravitySingleAccountIdle / time.Minute)
	return wrapRequestStopError(&Error{
		Code: "antigravity_account_switch_wait",
		Message: fmt.Sprintf(
			"Antigravity is switching accounts under the single account policy, which requires a %d-minute quiet period. Concurrent requests do not block each other; wait %d minutes and continue as normal.",
			waitMinutes,
			waitMinutes,
		),
		Retryable:  true,
		HTTPStatus: http.StatusTooManyRequests,
	})
}

// mergeAuthIDs combines base and extra without mutating base (extra is caller-owned).
func mergeAuthIDs(base, extra map[string]struct{}) map[string]struct{} {
	if len(extra) == 0 {
		return base
	}
	if len(base) == 0 {
		return extra
	}
	for id := range base {
		extra[id] = struct{}{}
	}
	return extra
}
