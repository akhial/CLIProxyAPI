package auth

import "time"

// defaultGeneralResetHints holds the expiry of each credential's unused general reset,
// zero when it has none.
var defaultGeneralResetHints = &quotaHintRegistry[time.Time]{}

// SetGeneralResetHint records when a credential's unused general reset, one that clears
// its weekly limit, expires. A zero expiresAt means it has none that expires. Replacement
// and observedAt follow SetWeeklyQuotaHint.
func SetGeneralResetHint(authID string, expiresAt, observedAt time.Time) {
	defaultGeneralResetHints.set(authID, expiresAt, observedAt)
}

// generalResetExpiry returns when auth's unused general reset expires, if it has one.
func (b *weeklyResetBoost) generalResetExpiry(auth *Auth, now time.Time) (time.Time, bool) {
	registry := defaultGeneralResetHints
	if b != nil && b.generalResets != nil {
		registry = b.generalResets
	}
	expiresAt, _, ok := registry.get(auth.ID)
	return expiresAt, ok && expiresAt.After(now)
}

// generalResetDeadline is the effective deadline of a credential whose unused general
// reset expires before its week ends: whatever is left of the week by then is refilled
// for nothing. Resets of one campaign expire together, so the deadline moves up to
// WeeklyResetTieBand earlier with use: the credential closest to its limit goes first,
// and the most resets are claimed in time. The 5-hour adjustment does not apply, since it
// would favor the credential with the most left.
func generalResetDeadline(expiresAt time.Time, used float64) time.Time {
	return expiresAt.Add(-time.Duration(used / 100 * float64(WeeklyResetTieBand)))
}
