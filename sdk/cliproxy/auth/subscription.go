package auth

import (
	"net/http"
	"time"
)

// SubscriptionState is where a credential's cancelled subscription stands. It is empty
// for a subscription that renews.
type SubscriptionState string

const (
	// SubscriptionEnding is cancelled and still paid for.
	SubscriptionEnding SubscriptionState = "ending"
	// SubscriptionGrace is past its end date but still served. The end date only names a
	// day; providers have kept serving for over half a day after it.
	SubscriptionGrace SubscriptionState = "grace"
	// SubscriptionEnded no longer has any quota: the credential is not a candidate for
	// any request, is not polled, and has no routing deadline until its end date moves.
	SubscriptionEnded SubscriptionState = "ended"
)

// subscriptionGracePeriod bounds SubscriptionGrace.
const subscriptionGracePeriod = 24 * time.Hour

// SubscriptionStateAt returns the subscription state of auth at now. Past its end date a
// subscription has ended once the provider refuses the credential, and at the latest
// after subscriptionGracePeriod.
func SubscriptionStateAt(auth *Auth, now time.Time) SubscriptionState {
	endsAt, ok := SubscriptionEndsAt(auth)
	switch {
	case !ok:
		return ""
	case now.Before(endsAt):
		return SubscriptionEnding
	case now.Before(endsAt.Add(subscriptionGracePeriod)) && !refusedSince(auth, endsAt):
		return SubscriptionGrace
	default:
		return SubscriptionEnded
	}
}

func subscriptionEnded(auth *Auth, now time.Time) bool {
	return SubscriptionStateAt(auth, now) == SubscriptionEnded
}

// subscriptionCutoff returns when auth's subscription has ended at the latest, zero when
// it renews.
func subscriptionCutoff(auth *Auth) time.Time {
	endsAt, ok := SubscriptionEndsAt(auth)
	if !ok {
		return time.Time{}
	}
	return endsAt.Add(subscriptionGracePeriod)
}

// refusedSince reports whether the last result of any model at or after since was the
// provider refusing the account (402 or 403).
func refusedSince(auth *Auth, since time.Time) bool {
	for _, state := range auth.ModelStates {
		if state == nil || state.LastError == nil || state.UpdatedAt.Before(since) {
			continue
		}
		status := state.LastError.HTTPStatus
		if (status == http.StatusPaymentRequired || status == http.StatusForbidden) && !isCloudflareChallengeResultError(state.LastError) {
			return true
		}
	}
	return false
}

// withoutEndedSubscriptions drops the credentials whose subscription has ended, which
// like disabled ones are no candidates: counting them would hide that all others are
// cooling down.
func withoutEndedSubscriptions(auths []*Auth, now time.Time) []*Auth {
	for i, auth := range auths {
		if !subscriptionEnded(auth, now) {
			continue
		}
		kept := append(make([]*Auth, 0, len(auths)-1), auths[:i]...)
		for _, rest := range auths[i+1:] {
			if !subscriptionEnded(rest, now) {
				kept = append(kept, rest)
			}
		}
		return kept
	}
	return auths
}
