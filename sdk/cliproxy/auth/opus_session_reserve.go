package auth

import (
	"strings"
	"time"
)

// NewOpusReserveSelector adds a soft reserve for existing Claude Opus sessions
// to weekly-reset routing. The caller must enable session affinity.
func NewOpusReserveSelector(fableTarget bool) *WeightedRoundRobinSelector {
	return &WeightedRoundRobinSelector{resetBoost: &weeklyResetBoost{
		opusSessionReserve: true, fableResetTarget: fableTarget,
	}}
}

func (b *weeklyResetBoost) reserveOpus(model string) bool {
	return b != nil && b.opusSessionReserve && strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "claude-opus")
}

// opusReserveIdleAfter is how long an account must go without a request before it counts
// as having no session to protect. It leaves room for a long reply or tool run.
const opusReserveIdleAfter = 15 * time.Minute

func (b *weeklyResetBoost) lastPickedRegistry() *quotaHintRegistry[time.Time] {
	if b.lastPicked != nil {
		return b.lastPicked
	}
	return defaultLastPicked
}

// notePick records that a request was sent to authID.
func (b *weeklyResetBoost) notePick(authID string) {
	if b != nil && b.opusSessionReserve {
		now := b.clock()
		b.lastPickedRegistry().set(authID, now, now)
	}
}

// idle reports whether no request reached auth within opusReserveIdleAfter.
func (b *weeklyResetBoost) idle(auth *Auth, now time.Time) bool {
	last, _, ok := b.lastPickedRegistry().get(auth.ID)
	return !ok || now.Sub(last) >= opusReserveIdleAfter
}

// opusReservePercent protects five weekly percentage points. In the final
// five hours, taper to zero so new work can spend otherwise stranded quota.
func opusReservePercent(left time.Duration) float64 {
	const horizon = 5 * time.Hour
	fraction := min(1.0, max(0.0, float64(left)/float64(horizon)))
	return 5 * fraction * fraction
}

// reserveOpusSessions runs only on unbound picks. Preserve normal ranking
// when there is no known alternative with headroom. The actual expiry matters
// here, not the adjusted deadline used to order accounts. The reserve exists for
// sessions already on the account, so an idle one with quota left takes a new session,
// whose requests then close it again.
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
		if left <= opusReservePercent(deadline.Sub(now)) && (left <= 0 || !b.idle(auth, now)) {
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
