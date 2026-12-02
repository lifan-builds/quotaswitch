// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const defaultCooldown = 2 * time.Minute

type CodexCandidate struct {
	Active      bool
	ID          string
	DisplayName string
	AuthMode    string
	AccessToken string
	APIKey      string
	AccountID   string
	Account     codex.StoredAccount
}

type AgyCandidate struct {
	Active      bool
	ID          string
	DisplayName string
	Email       string
	Token       *agy.TokenFile
}

type seatHeadroomEntry struct {
	remainingPct int
	updatedAt    time.Time
}

type Pool struct {
	CodexStore *codex.Store
	CodexOAuth codex.OAuthConfig
	AgyStore   *registry.Store
	AgyStorage *agy.Storage
	AgyUsage   *usage.Client
	Now        func() time.Time
	// CodexRunning reports whether Codex is running; the active account's single-use
	// refresh token must not be rotated while Codex holds it.
	CodexRunning func() bool

	mu                sync.Mutex
	preferredCodex    string
	preferredAgy      string
	cooldownUntil     map[string]time.Time
	seatHeadroom      map[string]seatHeadroomEntry
	projectCache      map[string]string
	apiKeyRoundRobin  atomic.Uint64
	codexRefreshLocks sync.Map
}

func NewPool(codexStore *codex.Store, agyStore *registry.Store, agyStorage *agy.Storage, agyUsage *usage.Client) *Pool {
	if agyUsage == nil {
		agyUsage = usage.NewClient("gateway")
	}
	return &Pool{
		CodexStore:    codexStore,
		CodexOAuth:    codex.DefaultOAuthConfig(),
		AgyStore:      agyStore,
		AgyStorage:    agyStorage,
		AgyUsage:      agyUsage,
		Now:           time.Now,
		cooldownUntil: make(map[string]time.Time),
		seatHeadroom:  make(map[string]seatHeadroomEntry),
		projectCache:  make(map[string]string),
	}
}

func (p *Pool) now() time.Time {
	if p != nil && p.Now != nil {
		return p.Now().Round(0)
	}
	return time.Now().Round(0)
}

func (p *Pool) cooldownKey(provider, id string) string {
	return provider + ":" + id
}

func (p *Pool) MarkCooldown(provider, id string, d time.Duration) {
	if id == "" {
		return
	}
	if d <= 0 {
		d = defaultCooldown
	}
	p.mu.Lock()
	if p.cooldownUntil == nil {
		p.cooldownUntil = make(map[string]time.Time)
	}
	p.cooldownUntil[p.cooldownKey(provider, id)] = p.now().Add(d)
	p.mu.Unlock()
}

func (p *Pool) MarkHealthy(provider, id string) {
	if id == "" {
		return
	}
	p.mu.Lock()
	delete(p.cooldownUntil, p.cooldownKey(provider, id))
	switch provider {
	case BackendCodex:
		p.preferredCodex = id
	case BackendAgy:
		p.preferredAgy = id
	}
	p.mu.Unlock()
}

func (p *Pool) isCoolingDown(provider, id string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	until, ok := p.cooldownUntil[p.cooldownKey(provider, id)]
	if !ok {
		return false
	}
	if !until.After(now) {
		delete(p.cooldownUntil, p.cooldownKey(provider, id))
		return false
	}
	return true
}

func (p *Pool) UpdateSeatHeadroom(provider, id string, remainingPct int) {
	if p == nil || strings.TrimSpace(id) == "" {
		return
	}
	if remainingPct < 0 {
		remainingPct = 0
	} else if remainingPct > 100 {
		remainingPct = 100
	}
	p.mu.Lock()
	if p.seatHeadroom == nil {
		p.seatHeadroom = make(map[string]seatHeadroomEntry)
	}
	p.seatHeadroom[p.cooldownKey(provider, id)] = seatHeadroomEntry{
		remainingPct: remainingPct,
		updatedAt:    p.now(),
	}
	p.mu.Unlock()
}

func (p *Pool) SeatHeadroom(provider, id string) (int, bool) {
	if p == nil || strings.TrimSpace(id) == "" {
		return 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.seatHeadroom[p.cooldownKey(provider, id)]
	if !ok {
		return 0, false
	}
	return e.remainingPct, true
}

func (p *Pool) seatHeadroomScore(provider, id string) (score int, known bool) {
	pct, ok := p.SeatHeadroom(provider, id)
	if !ok {
		return 50, false
	}
	return pct, true
}

// SyncSeatHeadroom refreshes cached OAuth headroom across Codex and Antigravity seats.
func (p *Pool) SyncSeatHeadroom(ctx context.Context, codexUsage *codex.UsageClient) {
	if p == nil {
		return
	}
	if p.CodexStore != nil && codexUsage != nil {
		if data, err := p.CodexStore.Load(); err == nil {
			now := p.now()
			_, _ = p.CodexStore.SyncActiveFromLiveAuth(data, now)
			codexRunning := p.CodexRunning != nil && p.CodexRunning()
			for _, acct := range data.Accounts {
				if acct.AuthMode != codex.AuthModeChatGPT || ctx.Err() != nil {
					continue
				}
				active := data.ActiveAccountID != nil && *data.ActiveAccountID == acct.ID
				if snap, uErr := codexUsage.FetchUsage(ctx, p.CodexStore, acct, active && codexRunning); uErr == nil {
					p.UpdateSeatHeadroom(BackendCodex, acct.ID, snap.MinRemainingPercent())
				}
			}
		}
	}
	if p.AgyStore != nil && p.AgyUsage != nil {
		if reg, err := p.AgyStore.Load(); err == nil {
			for _, acct := range reg.Accounts {
				if ctx.Err() != nil {
					break
				}
				raw, lErr := p.AgyStore.LoadToken(acct.ID)
				if lErr != nil {
					continue
				}
				tf, pErr := agy.ParseTokenFile(raw)
				if pErr != nil {
					continue
				}
				if snap, uErr := p.AgyUsage.Fetch(ctx, acct.ID, tf); uErr == nil {
					pct := 100
					has := false
					if snap.FiveHour != nil {
						pct = snap.FiveHour.RemainingPercent
						has = true
					}
					if snap.Weekly != nil && (!has || snap.Weekly.RemainingPercent < pct) {
						pct = snap.Weekly.RemainingPercent
						has = true
					}
					if has {
						p.UpdateSeatHeadroom(BackendAgy, acct.ID, pct)
					}
				}
			}
		}
	}
}

func buildCodexCandidate(acct codex.StoredAccount, active bool) CodexCandidate {
	cand := CodexCandidate{
		Active:      active,
		ID:          acct.ID,
		DisplayName: acct.DisplayName(),
		AuthMode:    acct.AuthMode,
		AccessToken: strings.TrimSpace(acct.AuthData.AccessToken),
		Account:     acct,
	}
	if acct.AuthData.Key != nil {
		cand.APIKey = strings.TrimSpace(*acct.AuthData.Key)
	}
	if acct.AuthData.AccountID != nil {
		cand.AccountID = strings.TrimSpace(*acct.AuthData.AccountID)
	}
	if cand.AccountID == "" && acct.AuthData.IDToken != "" {
		claims := codex.ParseIDTokenClaims(acct.AuthData.IDToken)
		cand.AccountID = strings.TrimSpace(claims.ChatGPTAccountID)
	}
	return cand
}

func matchesAccountFilter(acct codex.StoredAccount, filter string) bool {
	q := strings.TrimSpace(filter)
	if q == "" {
		return true
	}
	return strings.EqualFold(acct.ID, q) ||
		strings.EqualFold(acct.Name, q) ||
		strings.EqualFold(acct.DisplayName(), q) ||
		strings.EqualFold(acct.EmailString(), q)
}

func sortAPIKeyAccountsByExpiry(accts []codex.StoredAccount) {
	sort.SliceStable(accts, func(i, j int) bool {
		ei := accts[i].SubscriptionExpiresAt
		ej := accts[j].SubscriptionExpiresAt
		if ei == nil && ej == nil {
			return false
		}
		if ei == nil {
			return false
		}
		if ej == nil {
			return true
		}
		return ei.Before(*ej)
	})
}

var ErrAPIKeyCreditsExhausted = errors.New("all configured OpenAI API key accounts have exhausted their credits")

func (p *Pool) CodexCandidatesWithMode(accountFilter, authPref string) ([]CodexCandidate, error) {
	return p.CodexCandidatesForTier(accountFilter, authPref, TierPrimary)
}

func (p *Pool) CodexCandidatesForTier(accountFilter, authPref, tier string) ([]CodexCandidate, error) {
	var useAPI, useOAuth, apiFirst bool
	switch strings.ToLower(strings.TrimSpace(authPref)) {
	case "", "auto":
		useAPI, useOAuth = true, true
		apiFirst = strings.EqualFold(strings.TrimSpace(tier), TierBackground)
	case "credits_first", "background", "autopilot":
		useAPI, useOAuth, apiFirst = true, true, true
	case "api_key", "apikey", "credits":
		useAPI, apiFirst = true, true
	case "oauth":
		useOAuth = true
	default:
		return nil, fmt.Errorf("unknown Codex auth mode %q", authPref)
	}
	if p.CodexStore == nil {
		return nil, errors.New("Codex account store is not configured")
	}
	data, err := p.CodexStore.Load()
	if err != nil {
		return nil, err
	}
	now := p.now()
	_, _ = p.CodexStore.SyncActiveFromLiveAuth(data, now)
	if len(data.Accounts) == 0 {
		if _, _, addErr := p.CodexStore.AddFromLiveAuth("", now); addErr == nil {
			data, _ = p.CodexStore.Load()
		}
	}
	if len(data.Accounts) == 0 {
		return nil, codex.ErrNoAccounts
	}

	ledger, _ := p.CodexStore.LoadCreditLedger()

	var apiAccts []codex.StoredAccount
	var oauthAccts []codex.StoredAccount
	exhaustedAPICount := 0
	for _, acct := range data.Accounts {
		if !matchesAccountFilter(acct, accountFilter) {
			continue
		}
		if acct.AuthMode == codex.AuthModeAPIKey {
			if !useAPI || (acct.SubscriptionExpiresAt != nil && !acct.SubscriptionExpiresAt.After(now)) {
				continue
			}
			if acct.AuthData.Key == nil || strings.TrimSpace(*acct.AuthData.Key) == "" {
				continue
			}
			if strings.TrimSpace(accountFilter) == "" && ledger != nil {
				if entry, ok := ledger.Lookup(acct); ok && (entry.Exhausted || (entry.GrantUSD > 0 && entry.RemainingUSD(now, acct.SubscriptionExpiresAt) <= 0)) {
					exhaustedAPICount++
					continue
				}
			}
			apiAccts = append(apiAccts, acct)
		} else if useOAuth {
			oauthAccts = append(oauthAccts, acct)
		}
	}
	sortAPIKeyAccountsByExpiry(apiAccts)

	p.mu.Lock()
	preferred := p.preferredCodex
	p.mu.Unlock()
	if preferred == "" && data.ActiveAccountID != nil {
		preferred = *data.ActiveAccountID
	}

	startIdx := 0
	if preferred != "" {
		for i, a := range oauthAccts {
			if a.ID == preferred {
				startIdx = i
				break
			}
		}
	}

	readyAPI := make([]CodexCandidate, 0, len(apiAccts))
	coolingAPI := make([]CodexCandidate, 0, len(apiAccts))
	for _, acct := range apiAccts {
		cand := buildCodexCandidate(acct, data.ActiveAccountID != nil && *data.ActiveAccountID == acct.ID)
		if p.isCoolingDown(BackendCodex, acct.ID, now) {
			coolingAPI = append(coolingAPI, cand)
		} else {
			readyAPI = append(readyAPI, cand)
		}
	}

	readyOAuth := make([]CodexCandidate, 0, len(oauthAccts))
	coolingOAuth := make([]CodexCandidate, 0, len(oauthAccts))
	anyHeadroom := false
	for offset := 0; offset < len(oauthAccts); offset++ {
		acct := oauthAccts[(startIdx+offset)%len(oauthAccts)]
		cand := buildCodexCandidate(acct, data.ActiveAccountID != nil && *data.ActiveAccountID == acct.ID)
		if p.isCoolingDown(BackendCodex, acct.ID, now) {
			coolingOAuth = append(coolingOAuth, cand)
		} else {
			if _, ok := p.SeatHeadroom(BackendCodex, acct.ID); ok {
				anyHeadroom = true
			}
			readyOAuth = append(readyOAuth, cand)
		}
	}
	if strings.EqualFold(strings.TrimSpace(tier), TierBackground) || apiFirst {
		sort.SliceStable(readyOAuth, func(i, j int) bool {
			if readyOAuth[i].Active != readyOAuth[j].Active {
				return !readyOAuth[i].Active
			}
			if !anyHeadroom {
				return false
			}
			si, _ := p.seatHeadroomScore(BackendCodex, readyOAuth[i].ID)
			sj, _ := p.seatHeadroomScore(BackendCodex, readyOAuth[j].ID)
			return si > sj
		})
	} else if anyHeadroom {
		sort.SliceStable(readyOAuth, func(i, j int) bool {
			si, _ := p.seatHeadroomScore(BackendCodex, readyOAuth[i].ID)
			sj, _ := p.seatHeadroomScore(BackendCodex, readyOAuth[j].ID)
			return si > sj
		})
	}

	orderedReadyAPI := make([]CodexCandidate, 0, len(readyAPI))
	if len(readyAPI) > 0 {
		soonest := readyAPI[0].Account.SubscriptionExpiresAt
		bucketSize := 1
		for ; bucketSize < len(readyAPI); bucketSize++ {
			expiry := readyAPI[bucketSize].Account.SubscriptionExpiresAt
			if soonest != nil && (expiry == nil || expiry.Sub(*soonest) >= 24*time.Hour) {
				break
			}
		}
		start := 0
		if bucketSize > 1 {
			start = int((p.apiKeyRoundRobin.Add(1) - 1) % uint64(bucketSize))
		}
		orderedReadyAPI = append(orderedReadyAPI, readyAPI[start:bucketSize]...)
		orderedReadyAPI = append(orderedReadyAPI, readyAPI[:start]...)
		orderedReadyAPI = append(orderedReadyAPI, readyAPI[bucketSize:]...)
	}

	out := make([]CodexCandidate, 0, len(orderedReadyAPI)+len(readyOAuth)+len(coolingAPI)+len(coolingOAuth))
	if apiFirst {
		out = append(out, orderedReadyAPI...)
		out = append(out, readyOAuth...)
		out = append(out, coolingAPI...)
		out = append(out, coolingOAuth...)
	} else {
		out = append(out, readyOAuth...)
		out = append(out, orderedReadyAPI...)
		out = append(out, coolingOAuth...)
		out = append(out, coolingAPI...)
	}
	if len(out) == 0 {
		if exhaustedAPICount > 0 {
			return nil, ErrAPIKeyCreditsExhausted
		}
		return nil, codex.ErrNotFound
	}
	return out, nil
}

func (p *Pool) OpenAIAPIKeyCandidates(accountFilter string) ([]CodexCandidate, error) {
	return p.CodexCandidatesWithMode(accountFilter, "api_key")
}

// EnsureCodexToken refreshes a Codex candidate's OAuth token if it is expired or Force is true.
func (p *Pool) EnsureCodexToken(ctx context.Context, cand *CodexCandidate, force bool) error {
	if cand == nil {
		return errors.New("nil Codex candidate")
	}
	if cand.AuthMode == codex.AuthModeAPIKey {
		if cand.APIKey == "" {
			return codex.ErrMissingTokens
		}
		return nil
	}
	now := p.now()
	if !force && !codex.NeedsRefresh(cand.Account.AuthData.IDToken, cand.AccessToken, now) {
		return nil
	}
	if p.CodexStore != nil {
		refreshed, err := p.CodexStore.RefreshAccount(ctx, codex.RefreshAccountOptions{
			AccountID:        cand.ID,
			OAuth:            p.CodexOAuth,
			Force:            force,
			Now:              now,
			PreviousAccess:   cand.AccessToken,
			PreviousRefresh:  cand.Account.AuthData.RefreshToken,
			ActiveCodexInUse: p.CodexRunning,
		})
		if err != nil {
			return err
		}
		*cand = buildCodexCandidate(refreshed, cand.Active)
		return nil
	}
	lock, _ := p.codexRefreshLocks.LoadOrStore(cand.ID, new(sync.Mutex))
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	refreshTok := strings.TrimSpace(cand.Account.AuthData.RefreshToken)
	if refreshTok == "" {
		if cand.AccessToken != "" && !force {
			return nil
		}
		return codex.ErrMissingTokens
	}
	cfg := p.CodexOAuth
	if cfg.Issuer == "" {
		cfg = codex.DefaultOAuthConfig()
	}
	refreshCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	refreshed, err := codex.RefreshTokens(refreshCtx, cfg, refreshTok)
	cancel()
	if err != nil {
		return err
	}
	cand.AccessToken = strings.TrimSpace(refreshed.AccessToken)
	cand.Account.AuthData.AccessToken = cand.AccessToken
	cand.Account.AuthData.RefreshToken = refreshed.RefreshToken
	if refreshed.IDToken != "" {
		cand.Account.AuthData.IDToken = refreshed.IDToken
	}
	if refreshed.AccountID != nil && strings.TrimSpace(*refreshed.AccountID) != "" {
		cand.Account.AuthData.AccountID = refreshed.AccountID
		cand.AccountID = strings.TrimSpace(*refreshed.AccountID)
	}
	return nil
}

func matchesAgyFilter(id, alias, displayName, email, filter string) bool {
	q := strings.TrimSpace(filter)
	if q == "" {
		return true
	}
	return strings.EqualFold(id, q) ||
		strings.EqualFold(alias, q) ||
		strings.EqualFold(displayName, q) ||
		strings.EqualFold(email, q)
}

// AgyCandidates returns ordered Antigravity accounts ready for request execution.
func (p *Pool) AgyCandidates() ([]AgyCandidate, error) {
	return p.AgyCandidatesForTier("", TierPrimary)
}

// AgyCandidatesForTier returns Antigravity accounts ordered for the requested routing tier.
func (p *Pool) AgyCandidatesForTier(accountFilter, tier string) ([]AgyCandidate, error) {
	now := p.now()
	var reg *registry.Registry
	if p.AgyStore != nil {
		if loaded, err := p.AgyStore.Load(); err == nil {
			reg = loaded
		}
	}

	p.mu.Lock()
	preferred := p.preferredAgy
	p.mu.Unlock()
	if preferred == "" && reg != nil {
		preferred = reg.Active
	}

	var all []AgyCandidate
	if reg != nil && p.AgyStore != nil && len(reg.Accounts) > 0 {
		startIdx := 0
		if preferred != "" {
			for i, a := range reg.Accounts {
				if a.ID == preferred {
					startIdx = i
					break
				}
			}
		}
		for offset := 0; offset < len(reg.Accounts); offset++ {
			acct := reg.Accounts[(startIdx+offset)%len(reg.Accounts)]
			if !matchesAgyFilter(acct.ID, acct.Alias, acct.DisplayName(), acct.Email, accountFilter) {
				continue
			}
			raw, err := p.AgyStore.LoadToken(acct.ID)
			if err != nil {
				continue
			}
			tf, err := agy.ParseTokenFile(raw)
			if err != nil {
				continue
			}
			all = append(all, AgyCandidate{
				Active:      reg.Active == acct.ID,
				ID:          acct.ID,
				DisplayName: acct.DisplayName(),
				Email:       acct.Email,
				Token:       tf,
			})
		}
	}

	if len(all) == 0 && strings.TrimSpace(accountFilter) == "" && p.AgyStorage != nil {
		if res, err := p.AgyStorage.Read(); err == nil {
			if tf, pErr := agy.ParseTokenFile(res.Raw); pErr == nil && tf != nil {
				all = append(all, AgyCandidate{
					Active:      true,
					ID:          agyLiveCandidateID(tf),
					DisplayName: tf.Email(),
					Email:       tf.Email(),
					Token:       tf,
				})
			}
		}
	}

	if len(all) == 0 {
		return nil, errors.New("no stored Antigravity accounts available")
	}

	ready := make([]AgyCandidate, 0, len(all))
	cooling := make([]AgyCandidate, 0, len(all))
	anyHeadroom := false
	for _, cand := range all {
		if p.isCoolingDown(BackendAgy, cand.ID, now) {
			cooling = append(cooling, cand)
		} else {
			if _, ok := p.SeatHeadroom(BackendAgy, cand.ID); ok {
				anyHeadroom = true
			}
			ready = append(ready, cand)
		}
	}
	if strings.EqualFold(strings.TrimSpace(tier), TierBackground) {
		sort.SliceStable(ready, func(i, j int) bool {
			if ready[i].Active != ready[j].Active {
				return !ready[i].Active
			}
			if !anyHeadroom {
				return false
			}
			si, _ := p.seatHeadroomScore(BackendAgy, ready[i].ID)
			sj, _ := p.seatHeadroomScore(BackendAgy, ready[j].ID)
			return si > sj
		})
	} else if anyHeadroom {
		sort.SliceStable(ready, func(i, j int) bool {
			si, _ := p.seatHeadroomScore(BackendAgy, ready[i].ID)
			sj, _ := p.seatHeadroomScore(BackendAgy, ready[j].ID)
			return si > sj
		})
	}
	return append(ready, cooling...), nil
}

func agyLiveCandidateID(tf *agy.TokenFile) string {
	if tf == nil {
		return "live"
	}
	if fp := strings.TrimSpace(tf.Fingerprint()); fp != "" {
		return "live:" + fp
	}
	if sub := strings.TrimSpace(tf.Subject()); sub != "" {
		return "live:sub:" + sub
	}
	if email := strings.ToLower(strings.TrimSpace(tf.Email())); email != "" {
		return "live:email:" + email
	}
	return "live"
}

func agyProjectCacheKey(cand *AgyCandidate) string {
	if cand == nil {
		return ""
	}
	id := strings.TrimSpace(cand.ID)
	fp := ""
	if cand.Token != nil {
		fp = strings.TrimSpace(cand.Token.Fingerprint())
	}
	if id == "" || id == "live" {
		return agyLiveCandidateID(cand.Token)
	}
	if fp != "" && !strings.HasPrefix(id, "live:") {
		return id + ":" + fp
	}
	return id
}

// ResolveAgySession returns a valid OAuth access token and CloudCode project ID for an Antigravity candidate.
func (p *Pool) ResolveAgySession(ctx context.Context, cand *AgyCandidate, forceRefresh bool) (string, string, error) {
	if cand == nil || cand.Token == nil {
		return "", "", usage.ErrMissingAuth
	}
	if p.AgyUsage == nil {
		p.AgyUsage = usage.NewClient("gateway")
	}
	if forceRefresh {
		p.AgyUsage.EvictAccessToken(cand.Token)
	}

	cacheKey := agyProjectCacheKey(cand)
	p.mu.Lock()
	cachedProj := p.projectCache[cacheKey]
	p.mu.Unlock()

	if cachedProj != "" && !forceRefresh {
		tok, err := p.AgyUsage.AccessToken(ctx, cand.Token)
		if err == nil && tok != "" {
			return tok, cachedProj, nil
		}
	}

	tok, proj, err := p.AgyUsage.ResolveProject(ctx, cand.Token)
	if err != nil {
		return "", "", err
	}
	if proj != "" {
		p.mu.Lock()
		if p.projectCache == nil {
			p.projectCache = make(map[string]string)
		}
		p.projectCache[cacheKey] = proj
		p.mu.Unlock()
	}
	return tok, proj, nil
}

// Summary returns the count of pooled Codex and Antigravity accounts.
func (p *Pool) Summary() (codexCount int, agyCount int) {
	if p.CodexStore != nil {
		if data, err := p.CodexStore.Load(); err == nil {
			codexCount = len(data.Accounts)
		}
	}
	if p.AgyStore != nil {
		if reg, err := p.AgyStore.Load(); err == nil {
			agyCount = len(reg.Accounts)
		}
	}
	return codexCount, agyCount
}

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
}

type CreditsReport struct {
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

	var apiAccts []codex.StoredAccount
	for _, acct := range data.Accounts {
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
			if rem > 0 && burn > 0 {
				dep := roundTenths(rem / burn)
				st.DepletesInDays = &dep
				if acct.SubscriptionExpiresAt != nil {
					rawDays := math.Max(0, acct.SubscriptionExpiresAt.Sub(now).Hours()/24.0)
					projectedSpend := burn * rawDays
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
			rawTotalBurn += burn
		}
		out.TotalUsedUSD += used
		if !expired && !entry.Exhausted && !cooling {
			out.ActivePoolAccounts++
		}
	}
	out.TotalGrantUSD = roundCents(out.TotalGrantUSD)
	out.TotalUsedUSD = roundCents(out.TotalUsedUSD)
	out.TotalRemainingUSD = roundCents(out.TotalRemainingUSD)
	out.TotalBurnRateUSDPerDay = roundCents(rawTotalBurn)
	if out.TotalGrantUSD > 0 {
		out.RemainingPercent = int(math.Round((out.TotalRemainingUSD / out.TotalGrantUSD) * 100))
	}
	if out.TotalRemainingUSD > 0 && out.TotalBurnRateUSDPerDay > 0 {
		dep := roundTenths(out.TotalRemainingUSD / out.TotalBurnRateUSDPerDay)
		out.DepletesInDays = &dep
	}

	// Compute sequential soonest-expiry-first (EDF) required burn rate and projected unspent USD.
	cumRem := 0.0
	maxReqPerDay := 0.0
	availHours := 0.0
	prevHours := 0.0
	unspent := 0.0
	burnPerHour := out.TotalBurnRateUSDPerDay / 24.0
	for _, st := range out.Accounts {
		if st.ExpiresAt == nil || st.Expired || st.Exhausted || st.RemainingUSD <= 0 {
			continue
		}
		hours := math.Max(0, st.ExpiresAt.Sub(now).Hours())
		cumRem += st.RemainingUSD
		reqPerDay := cumRem / math.Max(hours/24.0, 1.0/24.0)
		if reqPerDay > maxReqPerDay {
			maxReqPerDay = reqPerDay
		}
		availHours += hours - prevHours
		prevHours = hours
		budget := burnPerHour * availHours
		if burnPerHour > 0 && budget >= st.RemainingUSD {
			availHours -= st.RemainingUSD / burnPerHour
		} else {
			unspent += st.RemainingUSD - budget
			availHours = 0
		}
	}
	out.RequiredBurnUSDPerDay = roundCents(maxReqPerDay)
	out.ProjectedUnspentUSD = roundCents(math.Max(0, unspent))
	return out, nil
}
