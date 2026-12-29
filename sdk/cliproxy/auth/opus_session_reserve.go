package auth

import (
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NewOpusReserveSelector adds a soft reserve for existing Claude Opus sessions
// to weekly-reset routing. The caller must enable session affinity.
func NewOpusReserveSelector(fableTarget bool) *WeightedRoundRobinSelector {
	return &WeightedRoundRobinSelector{resetBoost: &weeklyResetBoost{
		opusSessionReserve: true, fableResetTarget: fableTarget, opusActivity: &opusActivity{},
	}}
}

func (b *weeklyResetBoost) reserveOpus(model string) bool {
	return b != nil && b.opusSessionReserve && strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "claude-opus")
}

const (
	// opusReservePercent is how much of the week is held back from new Opus sessions.
	opusReservePercent = 5.0
	// opusReserveAllIn is how long before its deadline an account takes every new session.
	opusReserveAllIn = 2 * time.Hour
	// opusSessionBurn is the percentage of a week one session is expected to use per hour.
	// It is set low, as most sessions go quiet long before the deadline. Replaying real
	// traffic at 2-3 %/h, this wasted the least quota without interrupting more sessions.
	opusSessionBurn = 0.1
	// opusReserveIdleAfter is how long a session must go without an Opus request before it
	// stops counting. It leaves room for a long tool run.
	opusReserveIdleAfter = 15 * time.Minute
)

// opusActivity records which sessions are using Opus on each account.
type opusActivity struct {
	// admit makes choosing an account and taking one of its places one step, so concurrent
	// new sessions cannot share a place.
	admit sync.Mutex

	mu sync.Mutex
	// last is when each session last started or finished a request, by account.
	last      map[string]map[string]time.Time
	anonymous int
}

// opusSessionKey carries the session ID of a new pick to the ranking.
type opusSessionKey struct{}

// skipOpusClaimKey marks a pick that spends no quota and must not take a place.
type skipOpusClaimKey struct{}

// noteOpus records an Opus request of session on authID.
func (b *weeklyResetBoost) noteOpus(authID, session, model string) {
	if !b.reserveOpus(model) || session == "" {
		return
	}
	now, activity := b.clock(), b.opusActivity
	activity.mu.Lock()
	defer activity.mu.Unlock()
	activity.dropQuietLocked(authID, now)
	if activity.last == nil {
		activity.last = make(map[string]map[string]time.Time)
	}
	if activity.last[authID] == nil {
		activity.last[authID] = make(map[string]time.Time)
	}
	activity.last[authID][session] = now
}

// claimOpus gives a new session a place on authID. A request without a session ID is
// counted as a session of its own.
func (b *weeklyResetBoost) claimOpus(authID, session, model string) {
	if session == "" {
		b.opusActivity.mu.Lock()
		b.opusActivity.anonymous++
		session = "anonymous-" + strconv.Itoa(b.opusActivity.anonymous)
		b.opusActivity.mu.Unlock()
	}
	b.noteOpus(authID, session, model)
}

// releaseOpus gives up the place of a session that a failure moved off authID.
func (b *weeklyResetBoost) releaseOpus(authID, session, model string) {
	if b.reserveOpus(model) {
		b.opusActivity.mu.Lock()
		defer b.opusActivity.mu.Unlock()
		delete(b.opusActivity.last[authID], session)
	}
}

// activeOpus returns how many sessions are using Opus on authID.
func (b *weeklyResetBoost) activeOpus(authID string, now time.Time) int {
	b.opusActivity.mu.Lock()
	defer b.opusActivity.mu.Unlock()
	b.opusActivity.dropQuietLocked(authID, now)
	return len(b.opusActivity.last[authID])
}

// dropQuietLocked forgets the sessions of authID that went quiet. Callers hold a.mu.
func (a *opusActivity) dropQuietLocked(authID string, now time.Time) {
	for session, last := range a.last[authID] {
		if now.Sub(last) >= opusReserveIdleAfter {
			delete(a.last[authID], session)
		}
	}
}

// opusReservePlaces returns how many sessions an account inside its reserve should have
// to use up left percent of its week by its deadline. There is always at least one, as
// the reserve protects nothing without a session, and no limit near the deadline.
func opusReservePlaces(left float64, until time.Duration) int {
	if until <= opusReserveAllIn {
		return math.MaxInt
	}
	return max(1, int(math.Ceil(left/(opusSessionBurn*until.Hours()))))
}

// reserveOpusSessions runs only on unbound picks. Preserve normal ranking
// when there is no known alternative with headroom. The actual expiry matters
// here, not the adjusted deadline used to order accounts.
func (b *weeklyResetBoost) reserveOpusSessions(weights map[string]int64, auths []*Auth, now time.Time, fable *Auth) {
	var draining []string
	hasRoom := false
	for _, auth := range auths {
		if auth == nil || weights[auth.ID] <= 0 || !strings.EqualFold(auth.Provider, "claude") {
			continue
		}
		week, ok := b.weeklyQuota(auth)
		if !ok || week.UsedPercent < 0 || week.ResetAt.IsZero() {
			continue
		}
		used, deadline := currentWeek(auth, week, now)
		if expiry, ok := b.generalResetExpiry(auth, now); ok && expiry.Before(deadline) {
			deadline = expiry
		} else if fable != nil && fable.ID == auth.ID {
			used += (100 - b.fableUsed(auth, now)) / 2
		}
		left := 100 - used
		if left <= 0 || left <= opusReservePercent && b.activeOpus(auth.ID, now) >= opusReservePlaces(left, deadline.Sub(now)) {
			draining = append(draining, auth.ID)
		} else {
			hasRoom = true
		}
	}
	if hasRoom {
		for _, id := range draining {
			delete(weights, id)
		}
	}
}
