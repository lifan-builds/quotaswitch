// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"math"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

type AccountCreditStatus struct {
	ID                    string     `json:"id"`
	Alias                 string     `json:"alias"`
	Email                 string     `json:"email,omitempty"`
	GrantUSD              float64    `json:"grant_usd"`
	BaselineUsedUSD       float64    `json:"baseline_used_usd"`
	MeteredUSD            float64    `json:"metered_usd"`
	UsedUSD               float64    `json:"used_usd"`
	RemainingUSD          float64    `json:"remaining_usd"`
	RemainingPercent      int        `json:"remaining_percent"`
	BurnRateUSDPerDay     float64    `json:"burn_rate_usd_per_day"`
	DaysUntilExpiry       *float64   `json:"days_until_expiry,omitempty"`
	RequiredBurnUSDPerDay *float64   `json:"required_burn_usd_per_day,omitempty"`
	DepletesInDays        *float64   `json:"depletes_in_days,omitempty"`
	ProjectedUnspentUSD   float64    `json:"projected_unspent_usd,omitempty"`
	ForecastStatus        string     `json:"forecast_status,omitempty"`
	Requests              int64      `json:"requests"`
	InputTokens           int64      `json:"input_tokens"`
	CachedTokens          int64      `json:"cached_tokens"`
	OutputTokens          int64      `json:"output_tokens"`
	EmbeddingTokens       int64      `json:"embedding_tokens,omitempty"`
	Images                int64      `json:"images,omitempty"`
	AudioChars            int64      `json:"audio_chars,omitempty"`
	Exhausted             bool       `json:"exhausted"`
	Expired               bool       `json:"expired"`
	CoolingDown           bool       `json:"cooling_down"`
	HasAdminKey           bool       `json:"has_admin_key"`
	LastModel             string     `json:"last_model,omitempty"`
	ExpiresAt             *time.Time `json:"expires_at,omitempty"`
	LastSyncedAt          *time.Time `json:"last_synced_at,omitempty"`
	UpdatedAt             *time.Time `json:"updated_at,omitempty"`

	hasKey          bool
	rawGrantUSD     float64
	rawRemainingUSD float64
}

func (s AccountCreditStatus) depleted() bool {
	grant, rem := s.rawGrantUSD, s.rawRemainingUSD
	if grant == 0 {
		grant, rem = s.GrantUSD, s.RemainingUSD
	}
	return s.Exhausted || (grant > 0 && rem <= 0)
}

type CreditsReport struct {
	primaryCredits         []string
	Accounts               []AccountCreditStatus `json:"accounts"`
	TotalGrantUSD          float64               `json:"total_grant_usd"`
	TotalUsedUSD           float64               `json:"total_used_usd"`
	TotalRemainingUSD      float64               `json:"total_remaining_usd"`
	RemainingPercent       int                   `json:"remaining_percent"`
	TotalBurnRateUSDPerDay float64               `json:"total_burn_rate_usd_per_day"`
	RequiredBurnUSDPerDay  float64               `json:"required_burn_usd_per_day,omitempty"`
	DepletesInDays         *float64              `json:"depletes_in_days,omitempty"`
	ProjectedUnspentUSD    float64               `json:"projected_unspent_usd,omitempty"`
	ActivePoolAccounts     int                   `json:"active_pool_accounts"`
	UpdatedAt              time.Time             `json:"updated_at"`
}

func roundCents(v float64) float64 {
	return math.Round(v*100) / 100
}

func roundTenths(v float64) float64 {
	return math.Round(v*10) / 10
}

func roundMicroUSD(v float64) float64 {
	return math.Round(v*1_000_000) / 1_000_000
}

func (p *Pool) RecordAPIKeyUsage(acct codex.StoredAccount, delta codex.CreditCallDelta) {
	if p == nil || p.CodexStore == nil || acct.AuthMode != codex.AuthModeAPIKey {
		return
	}
	_ = p.CodexStore.RecordCreditCall(acct, delta, p.now())
}

func (p *Pool) MarkAPIKeyExhausted(acct codex.StoredAccount) {
	if p == nil || p.CodexStore == nil || acct.AuthMode != codex.AuthModeAPIKey {
		return
	}
	_ = p.CodexStore.MarkCreditExhausted(acct, p.now())
}

func (p *Pool) codexCreditBlocked(acct codex.StoredAccount, native bool) bool {
	if p == nil || acct.AuthMode != codex.AuthModeAPIKey {
		return false
	}
	now := p.now()
	if acct.SubscriptionExpiresAt != nil && !acct.SubscriptionExpiresAt.After(now) {
		return true
	}
	if native && p.isCoolingDown(BackendCodex, acct.ID, now) {
		return true
	}
	if p.CodexStore == nil {
		return false
	}
	ledger, err := p.CodexStore.LoadCreditLedger()
	if err != nil {
		return native
	}
	entry, _ := ledger.Lookup(acct)
	if entry.Exhausted || (entry.GrantUSD > 0 && entry.RemainingUSD(now, acct.SubscriptionExpiresAt) <= 0) {
		return true
	}
	return native && entry.GrantUSD <= 0
}

func (p *Pool) CreditsSummary() (*CreditsReport, error) {
	now := p.now()
	if p == nil || p.CodexStore == nil {
		return &CreditsReport{Accounts: []AccountCreditStatus{}, UpdatedAt: now.UTC()}, nil
	}
	data, err := p.CodexStore.Load()
	if err != nil {
		return nil, err
	}
	ledger, err := p.CodexStore.LoadCreditLedger()
	if err != nil {
		return nil, err
	}

	return p.creditForecast(data.Accounts, ledger, now), nil
}

func (p *Pool) creditForecast(accounts []codex.StoredAccount, ledger *codex.CreditLedger, now time.Time) *CreditsReport {
	var apiAccts []codex.StoredAccount
	for _, acct := range accounts {
		if acct.AuthMode == codex.AuthModeAPIKey {
			apiAccts = append(apiAccts, acct)
		}
	}
	sortAPIKeyAccountsByExpiry(apiAccts)

	out := &CreditsReport{
		Accounts:  make([]AccountCreditStatus, 0, len(apiAccts)),
		UpdatedAt: now.UTC(),
	}
	var rawTotalBurn float64
	for _, acct := range apiAccts {
		entry, ok := ledger.Lookup(acct)
		expired := acct.SubscriptionExpiresAt != nil && !acct.SubscriptionExpiresAt.After(now)
		used := entry.UsedUSD()
		rem := entry.RemainingUSD(now, acct.SubscriptionExpiresAt)
		pct := entry.RemainingPercent(now, acct.SubscriptionExpiresAt)
		cooling := p.isCoolingDown(BackendCodex, acct.ID, now)
		rawBurn := ledger.BurnRateUSDPerDay(acct, now)
		burn := roundCents(rawBurn)
		if rawBurn > 0 && burn == 0 {
			burn = 0.01
		}

		var updatedPtr *time.Time
		if ok && !entry.UpdatedAt.IsZero() {
			t := entry.UpdatedAt
			updatedPtr = &t
		}
		hasAdmin := acct.AuthData.AdminKey != nil && strings.TrimSpace(*acct.AuthData.AdminKey) != ""

		st := AccountCreditStatus{
			ID:                acct.ID,
			Alias:             acct.Name,
			Email:             acct.EmailString(),
			GrantUSD:          roundCents(entry.GrantUSD),
			BaselineUsedUSD:   roundMicroUSD(entry.BaselineUsedUSD),
			MeteredUSD:        roundMicroUSD(entry.MeteredUSD),
			UsedUSD:           roundCents(used),
			RemainingUSD:      roundCents(rem),
			RemainingPercent:  pct,
			BurnRateUSDPerDay: burn,
			Requests:          entry.Requests,
			InputTokens:       entry.InputTokens,
			CachedTokens:      entry.CachedTokens,
			OutputTokens:      entry.OutputTokens,
			EmbeddingTokens:   entry.EmbeddingTokens,
			Images:            entry.Images,
			AudioChars:        entry.AudioChars,
			Exhausted:         entry.Exhausted,
			Expired:           expired,
			CoolingDown:       cooling,
			HasAdminKey:       hasAdmin,
			LastModel:         entry.LastModel,
			ExpiresAt:         acct.SubscriptionExpiresAt,
			LastSyncedAt:      entry.LastSyncedAt,
			UpdatedAt:         updatedPtr,
			hasKey:            acct.AuthData.Key != nil && strings.TrimSpace(*acct.AuthData.Key) != "",
			rawGrantUSD:       entry.GrantUSD,
			rawRemainingUSD:   rem,
		}
		switch {
		case expired:
			zero := 0.0
			st.DaysUntilExpiry = &zero
			st.ForecastStatus = "expired"
		case entry.Exhausted || (entry.GrantUSD > 0 && rem <= 0):
			if acct.SubscriptionExpiresAt != nil {
				d := roundTenths(math.Max(0, acct.SubscriptionExpiresAt.Sub(now).Hours()/24.0))
				st.DaysUntilExpiry = &d
			}
			st.ForecastStatus = "exhausted"
		default:
			if acct.SubscriptionExpiresAt != nil {
				rawDays := math.Max(0, acct.SubscriptionExpiresAt.Sub(now).Hours()/24.0)
				d := roundTenths(rawDays)
				st.DaysUntilExpiry = &d
				if rem > 0 {
					req := roundCents(rem / math.Max(rawDays, 1.0/24.0))
					st.RequiredBurnUSDPerDay = &req
				}
			}
			if rem > 0 && rawBurn > 0 {
				dep := roundTenths(rem / rawBurn)
				st.DepletesInDays = &dep
				if acct.SubscriptionExpiresAt != nil {
					rawDays := math.Max(0, acct.SubscriptionExpiresAt.Sub(now).Hours()/24.0)
					projectedSpend := rawBurn * rawDays
					if projectedSpend+0.005 >= rem {
						st.ForecastStatus = "on_track"
					} else {
						st.ForecastStatus = "at_risk"
						st.ProjectedUnspentUSD = roundCents(rem - projectedSpend)
					}
				} else {
					st.ForecastStatus = "depleting"
				}
			} else if rem > 0 {
				st.ForecastStatus = "idle"
				if acct.SubscriptionExpiresAt != nil {
					st.ProjectedUnspentUSD = roundCents(rem)
				}
			}
		}

		out.Accounts = append(out.Accounts, st)
		out.TotalGrantUSD += entry.GrantUSD
		if !expired {
			out.TotalRemainingUSD += rem
			rawTotalBurn += rawBurn
		} else {
			rawTotalBurn += ledger.Trailing24hBurnRateUSDPerDay(acct, now)
		}
		out.TotalUsedUSD += used
		if st.hasKey && !expired && !st.depleted() && !cooling {
			out.ActivePoolAccounts++
		}
	}
	out.TotalGrantUSD = roundCents(out.TotalGrantUSD)
	out.TotalUsedUSD = roundCents(out.TotalUsedUSD)
	out.TotalRemainingUSD = roundCents(out.TotalRemainingUSD)
	out.TotalBurnRateUSDPerDay = roundCents(rawTotalBurn)
	if rawTotalBurn > 0 && out.TotalBurnRateUSDPerDay == 0 {
		out.TotalBurnRateUSDPerDay = 0.01
	}
	if out.TotalGrantUSD > 0 {
		out.RemainingPercent = int(math.Round((out.TotalRemainingUSD / out.TotalGrantUSD) * 100))
	}
	if out.TotalRemainingUSD > 0 && rawTotalBurn > 0 {
		dep := roundTenths(out.TotalRemainingUSD / rawTotalBurn)
		out.DepletesInDays = &dep
	}

	// Compute sequential soonest-expiry-first (EDF) required burn rate and projected unspent USD.
	cumRem := 0.0
	maxReqPerDay := 0.0
	availHours := 0.0
	prevHours := 0.0
	unspent := 0.0
	burnPerHour := rawTotalBurn / 24.0
	// Include earlier grants needed to reach a shortfall at a later deadline.
	var ready []string
	for _, st := range out.Accounts {
		if st.ExpiresAt == nil || st.Expired || st.depleted() || st.rawRemainingUSD <= 0 {
			continue
		}
		hours := math.Max(0, st.ExpiresAt.Sub(now).Hours())
		cumRem += st.rawRemainingUSD
		reqPerDay := cumRem / math.Max(hours/24.0, 1.0/24.0)
		if reqPerDay > maxReqPerDay {
			maxReqPerDay = reqPerDay
		}
		availHours += hours - prevHours
		prevHours = hours
		eligible := hours <= 14*24 && !st.CoolingDown && st.hasKey
		if eligible {
			ready = append(ready, st.ID)
		}
		budget := burnPerHour * availHours
		if burnPerHour > 0 && budget >= st.rawRemainingUSD {
			availHours -= st.rawRemainingUSD / burnPerHour
		} else {
			unspent += st.rawRemainingUSD - budget
			if eligible && roundCents(unspent) > 0 {
				out.primaryCredits = ready
			}
			availHours = 0
		}
	}
	out.RequiredBurnUSDPerDay = roundCents(maxReqPerDay)
	out.ProjectedUnspentUSD = roundCents(math.Max(0, unspent))
	return out
}
