package management

import (
	"errors"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	quotaHistoryDefaultRange = 14 * 24 * time.Hour
	quotaHistoryMaxRange     = 45 * 24 * time.Hour
)

type quotaHistoryResponse struct {
	Enabled             bool                  `json:"enabled"`
	Now                 int64                 `json:"now"`
	PollIntervalSeconds int64                 `json:"poll_interval_seconds"`
	Accounts            []quotaHistoryAccount `json:"accounts"`
}

type quotaHistoryAccount struct {
	AuthID    string `json:"auth_id"`
	AuthIndex string `json:"auth_index"`
	FileName  string `json:"file_name"`
	Provider  string `json:"provider"`
	Label     string `json:"label"`
	Email     string `json:"email"`
	Plan      string `json:"plan"`
	// Plans lists each plan from its first sample on, oldest first, so a chart can
	// weigh samples taken before a plan change by the old plan.
	Plans   []quotaHistoryPlanChange   `json:"plans,omitempty"`
	Windows []quotaHistoryWindowSeries `json:"windows"`
	Routing *quotaHistoryRouting       `json:"routing,omitempty"`
	// ResetGrants is the saved banked-reset state of a Claude account; absent until read.
	ResetGrants *quotaHistoryResetGrants `json:"reset_grants,omitempty"`
}

// quotaHistoryRouting is where the weekly-reset routing strategy places a credential
// now, so the management UI shows the router's own order.
type quotaHistoryRouting struct {
	// Deadline is the effective deadline (Unix ms): the earliest goes first.
	Deadline       int64 `json:"deadline,omitempty"`
	SessionLimited bool  `json:"session_limited"`
	// SessionShare is the weekly % one full 5-hour window allows (0 when unknown).
	SessionShare float64 `json:"session_share,omitempty"`
	// Drain is the weekly %/h the pool's daily traffic would spend if it all went here.
	Drain float64 `json:"drain,omitempty"`
	// SubscriptionEndsAt is the cancelled subscription end instant (Unix ms), when set.
	SubscriptionEndsAt int64 `json:"subscription_ends_at,omitempty"`
	// SubscriptionState is "ending", "grace" or "ended" for a cancelled subscription.
	SubscriptionState coreauth.SubscriptionState `json:"subscription_state,omitempty"`
}

// quotaHistoryResetGrants is a saved banked-reset record. Stale is true between a claim
// and the read that follows it.
type quotaHistoryResetGrants struct {
	claudeResetGrants
	Stale bool `json:"stale"`
}

type quotaHistoryWindowSeries struct {
	ID            string              `json:"id"`
	PeriodSeconds int64               `json:"period_seconds"`
	Points        []quotaHistoryPoint `json:"points"`
	// DroppedAt is set when the credential stopped reporting the window: the
	// instant of the newest sample, from a source that used to report it, that
	// no longer does. A Claude plan exempt from the 5-hour limit drops five_hour.
	DroppedAt int64 `json:"dropped_at,omitempty"`
}

// quotaHistoryPlanChange encodes as [t_ms, plan].
type quotaHistoryPlanChange struct {
	T    int64
	Plan string
}

// MarshalJSON implements json.Marshaler.
func (p quotaHistoryPlanChange) MarshalJSON() ([]byte, error) {
	buf := make([]byte, 0, 32)
	buf = append(buf, '[')
	buf = strconv.AppendInt(buf, p.T, 10)
	buf = append(buf, ',')
	buf = strconv.AppendQuote(buf, p.Plan)
	return append(buf, ']'), nil
}

// quotaHistoryPoint encodes as [t_ms, used_percent, reset_at_ms|null].
type quotaHistoryPoint struct {
	T       int64
	Used    float64
	ResetAt int64
}

// MarshalJSON implements json.Marshaler.
func (p quotaHistoryPoint) MarshalJSON() ([]byte, error) {
	buf := make([]byte, 0, 48)
	buf = append(buf, '[')
	buf = strconv.AppendInt(buf, p.T, 10)
	buf = append(buf, ',')
	buf = strconv.AppendFloat(buf, p.Used, 'f', -1, 64)
	buf = append(buf, ',')
	if p.ResetAt > 0 {
		buf = strconv.AppendInt(buf, p.ResetAt, 10)
	} else {
		buf = append(buf, "null"...)
	}
	return append(buf, ']'), nil
}

// GetQuotaHistory returns the recorded Claude, Codex and Antigravity quota samples grouped by
// credential and window.
//
// Endpoint:
//
//	GET /v8/management/quota/history?from=<unix ms>&to=<unix ms>
//
// to defaults to now and from to 14 days before to; ranges longer than 45 days
// are clamped to the 45 days ending at to. Accounts include credentials that
// have since been removed. A window the credential no longer reports carries
// dropped_at. When the collector is disabled the response has enabled=false
// and no accounts.
func (h *Handler) GetQuotaHistory(c *gin.Context) {
	collector := quotaHistoryCollectorFor(h)
	now := time.Now()
	if collector != nil {
		now = collector.nowFunc()
	}
	from, to, errRange := parseQuotaHistoryRange(c.Query("from"), c.Query("to"), now)
	if errRange != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errRange.Error()})
		return
	}
	response := quotaHistoryResponse{
		Now:      now.UnixMilli(),
		Accounts: []quotaHistoryAccount{},
	}
	if collector == nil {
		c.JSON(http.StatusOK, response)
		return
	}
	samples, errRead := collector.store.Read(time.UnixMilli(from), time.UnixMilli(to))
	if errRead != nil {
		log.WithError(errRead).Warn("quota history: failed to read samples")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read quota history"})
		return
	}
	response.Enabled = true
	response.PollIntervalSeconds = int64(collector.pollInterval / time.Second)
	response.Accounts = buildQuotaHistoryAccounts(samples)
	addQuotaHistoryRouting(response.Accounts, h.quotaHistoryAuths(), now)
	addQuotaHistoryResetGrants(response.Accounts, collector.resets)
	c.JSON(http.StatusOK, response)
}

// addQuotaHistoryRouting fills each account's routing placement from its live credential.
func addQuotaHistoryRouting(accounts []quotaHistoryAccount, auths []*coreauth.Auth, now time.Time) {
	byID := make(map[string]*coreauth.Auth, len(auths))
	for _, auth := range auths {
		if auth != nil {
			byID[auth.ID] = auth
		}
	}
	for index := range accounts {
		auth := byID[accounts[index].AuthID]
		if auth == nil {
			continue
		}
		deadline, limited := coreauth.WeeklyResetRouting(auth, now)
		routing := &quotaHistoryRouting{SessionLimited: limited}
		if !deadline.IsZero() {
			routing.Deadline = deadline.UnixMilli()
		}
		if stats, _, ok := coreauth.RoutingStatsFor(auth.ID); ok {
			routing.SessionShare = math.Round(stats.SessionSharePercent*100) / 100
			routing.Drain = math.Round(stats.DrainPercentPerHour*100) / 100
		}
		if endsAt, ok := coreauth.SubscriptionEndsAt(auth); ok {
			routing.SubscriptionEndsAt = endsAt.UnixMilli()
			routing.SubscriptionState = coreauth.SubscriptionStateAt(auth, now)
		}
		accounts[index].Routing = routing
	}
}

// addQuotaHistoryResetGrants fills each account's saved banked resets.
func addQuotaHistoryResetGrants(accounts []quotaHistoryAccount, resets *quotaHistoryResetStore) {
	if resets == nil {
		return
	}
	for index := range accounts {
		if record, ok, stale := resets.Get(accounts[index].AuthID); ok {
			accounts[index].ResetGrants = &quotaHistoryResetGrants{claudeResetGrants: record, Stale: stale}
		}
	}
}

// parseQuotaHistoryRange validates the from/to query values (Unix ms) and
// applies the defaults and the maximum range.
func parseQuotaHistoryRange(fromRaw, toRaw string, now time.Time) (int64, int64, error) {
	to := now.UnixMilli()
	if raw := strings.TrimSpace(toRaw); raw != "" {
		value, errParse := strconv.ParseInt(raw, 10, 64)
		if errParse != nil || value <= 0 {
			return 0, 0, errors.New("invalid to: expected unix milliseconds")
		}
		to = value
	}
	from := to - quotaHistoryDefaultRange.Milliseconds()
	if raw := strings.TrimSpace(fromRaw); raw != "" {
		value, errParse := strconv.ParseInt(raw, 10, 64)
		if errParse != nil || value < 0 {
			return 0, 0, errors.New("invalid from: expected unix milliseconds")
		}
		from = value
	}
	if from > to {
		return 0, 0, errors.New("invalid range: from is after to")
	}
	if to-from > quotaHistoryMaxRange.Milliseconds() {
		from = to - quotaHistoryMaxRange.Milliseconds()
	}
	if from < 0 {
		from = 0
	}
	return from, to, nil
}

// quotaHistoryAccountKey returns the grouping key for samples belonging to the
// same account. Hashed Codex filenames embed the plan suffix
// ("codex-<8hex>-<email>-<plan>.json"), so plan upgrades change AuthID/FileName;
// folding them by (accountHash, email) preserves continuous history across plan
// changes without ever merging distinct workspaces that share an email.
func quotaHistoryAccountKey(sample quotaHistorySample) string {
	if strings.EqualFold(strings.TrimSpace(sample.Provider), "codex") {
		fileName := strings.TrimSpace(sample.FileName)
		if fileName == "" {
			fileName = strings.TrimSpace(sample.AuthID)
		}
		if hash, email, ok := codex.ParseHashedCredentialIdentity(fileName, sample.Email); ok {
			return "codex:" + hash + ":" + email
		}
	}
	return sample.AuthID
}

// buildQuotaHistoryAccounts groups samples by credential and window. Points are
// sorted by time with one point per timestamp (the last recorded wins), and
// account metadata comes from the most recent sample.
//
// A window is dropped when the newest sample from the sources that reported it
// (usage polls report every window, response headers only some) lacks it.
func buildQuotaHistoryAccounts(samples []quotaHistorySample) []quotaHistoryAccount {
	sort.SliceStable(samples, func(i, j int) bool { return samples[i].T < samples[j].T })

	// sourceSample is the window set of a source's newest sample.
	type sourceSample struct {
		t   int64
		ids map[string]bool
	}
	type accountSeries struct {
		account quotaHistoryAccount
		windows map[string]*quotaHistoryWindowSeries
		// newestBySource and sourcesByWindow detect dropped windows.
		newestBySource  map[string]*sourceSample
		sourcesByWindow map[string]map[string]bool
	}
	byKey := make(map[string]*accountSeries)
	for _, sample := range samples {
		key := quotaHistoryAccountKey(sample)
		series := byKey[key]
		if series == nil {
			series = &accountSeries{
				windows:         make(map[string]*quotaHistoryWindowSeries),
				newestBySource:  make(map[string]*sourceSample),
				sourcesByWindow: make(map[string]map[string]bool),
			}
			byKey[key] = series
		}
		// Lines of one source at the same instant are one sample.
		newest := series.newestBySource[sample.Src]
		if newest == nil || sample.T > newest.t {
			newest = &sourceSample{t: sample.T, ids: make(map[string]bool)}
			series.newestBySource[sample.Src] = newest
		}
		// Samples are sorted, so the last one seen is the most recent.
		plans := series.account.Plans
		if count := len(plans); sample.Plan != "" && (count == 0 || plans[count-1].Plan != sample.Plan) {
			plans = append(plans, quotaHistoryPlanChange{T: sample.T, Plan: sample.Plan})
		}
		series.account = quotaHistoryAccount{
			AuthID:    sample.AuthID,
			AuthIndex: sample.AuthIndex,
			FileName:  sample.FileName,
			Provider:  sample.Provider,
			Label:     sample.Label,
			Email:     sample.Email,
			Plan:      sample.Plan,
			Plans:     plans,
		}
		for _, window := range sample.Windows {
			if window.ID == "" {
				continue
			}
			windowSeries := series.windows[window.ID]
			if windowSeries == nil {
				windowSeries = &quotaHistoryWindowSeries{ID: window.ID}
				series.windows[window.ID] = windowSeries
			}
			if window.PeriodS > 0 {
				windowSeries.PeriodSeconds = window.PeriodS
			}
			newest.ids[window.ID] = true
			sources := series.sourcesByWindow[window.ID]
			if sources == nil {
				sources = make(map[string]bool)
				series.sourcesByWindow[window.ID] = sources
			}
			sources[sample.Src] = true
			point := quotaHistoryPoint{T: sample.T, Used: window.Used, ResetAt: window.ResetAt}
			if count := len(windowSeries.Points); count > 0 && windowSeries.Points[count-1].T == sample.T {
				windowSeries.Points[count-1] = point
				continue
			}
			windowSeries.Points = append(windowSeries.Points, point)
		}
	}

	accounts := make([]quotaHistoryAccount, 0, len(byKey))
	for _, series := range byKey {
		account := series.account
		account.Windows = make([]quotaHistoryWindowSeries, 0, len(series.windows))
		for id, windowSeries := range series.windows {
			var newestT int64
			reported := false
			for source := range series.sourcesByWindow[id] {
				newest := series.newestBySource[source]
				switch {
				case newest.t > newestT:
					newestT, reported = newest.t, newest.ids[id]
				case newest.t == newestT:
					reported = reported || newest.ids[id]
				}
			}
			if !reported {
				windowSeries.DroppedAt = newestT
			}
			if account.Provider == "antigravity" && id == quotaHistoryWindowSevenDay {
				windowSeries.Points = filterAntigravityRefillGlitches(windowSeries.Points)
			}
			account.Windows = append(account.Windows, *windowSeries)
		}
		sort.Slice(account.Windows, func(i, j int) bool {
			ri, rj := quotaHistoryWindowRank(account.Windows[i].ID), quotaHistoryWindowRank(account.Windows[j].ID)
			if ri != rj {
				return ri < rj
			}
			return account.Windows[i].ID < account.Windows[j].ID
		})
		accounts = append(accounts, account)
	}
	sort.Slice(accounts, func(i, j int) bool {
		if accounts[i].Provider != accounts[j].Provider {
			return accounts[i].Provider < accounts[j].Provider
		}
		if accounts[i].FileName != accounts[j].FileName {
			return accounts[i].FileName < accounts[j].FileName
		}
		return accounts[i].AuthID < accounts[j].AuthID
	})
	return accounts
}

// filterAntigravityRefillGlitches removes short-lived usage dips from the
// response only. A poll can briefly report a different pool. Wait for a
// return to the original usage and reset time before discarding any points.
func filterAntigravityRefillGlitches(points []quotaHistoryPoint) []quotaHistoryPoint {
	const (
		minDrop        = 5
		usageTolerance = 2
		maxPolls       = 4
	)
	if len(points) < 3 {
		return points
	}
	out := points[:1]
	for i := 1; i < len(points); i++ {
		prev := out[len(out)-1]
		dip := points[i]
		if prev.Used-dip.Used >= minDrop && prev.ResetAt > dip.T {
			for j := i + 1; j < len(points) && j <= i+maxPolls; j++ {
				recovery := points[j]
				if recovery.T >= prev.ResetAt || recovery.T-dip.T > (45*time.Minute).Milliseconds() {
					break
				}
				if recovery.Used < prev.Used-usageTolerance {
					continue
				}
				resetDrift := time.UnixMilli(recovery.ResetAt).Sub(time.UnixMilli(prev.ResetAt))
				if recovery.ResetAt > 0 && resetDrift.Abs() <= 10*time.Minute {
					i = j
				}
				break
			}
		}
		out = append(out, points[i])
	}
	return out
}

func quotaHistoryWindowRank(id string) int {
	switch id {
	case quotaHistoryWindowFiveHour:
		return 0
	case quotaHistoryWindowSevenDay:
		return 1
	case quotaHistoryWindowMonthly:
		return 2
	default:
		return 3
	}
}
