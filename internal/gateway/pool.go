// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"errors"
	"net/http"
	"os"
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

const (
	defaultCooldown     = 2 * time.Minute
	seatHeadroomTTL     = 10 * time.Minute
	seatZeroHeadroomTTL = 5 * time.Minute
)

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
	Alias       string
	Active      bool
	ID          string
	DisplayName string
	Email       string
	Token       *agy.TokenFile
}

type seatHeadroomEntry struct {
	remainingPct     int
	hasFiveHour      *bool
	updatedAt        time.Time
	retryAt          time.Time
	checkWeeklyReset bool
}

type Pool struct {
	health     healthTracker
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
	quotaChecks       sync.Map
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
	p.markHealthy(provider, id, true)
}

func (p *Pool) markHealthy(provider, id string, updatePreferred bool) {
	if p == nil || id == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := p.cooldownKey(provider, id)
	// A stream started before a quota denial can finish well after it.
	if e, ok := p.seatHeadroom[key]; provider == BackendCodex && ok && e.remainingPct == 0 {
		return
	}
	delete(p.cooldownUntil, key)
	if e, ok := p.seatHeadroom[key]; ok && e.remainingPct == 0 {
		delete(p.seatHeadroom, key)
	}
	if updatePreferred {
		switch provider {
		case BackendCodex:
			p.preferredCodex = id
		case BackendAgy:
			p.preferredAgy = id
		}
	}
}

func (p *Pool) isCoolingDown(provider, id string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := p.cooldownKey(provider, id)
	if p.seatHeadroom[key].retryAt.After(now) {
		return true
	}
	until, ok := p.cooldownUntil[key]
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
	p.updateSeatHeadroom(provider, id, seatHeadroomEntry{remainingPct: remainingPct})
}

func (p *Pool) UpdateCodexSeatHeadroom(id string, remainingPct int, hasFiveHour bool) {
	p.updateSeatHeadroom(BackendCodex, id, seatHeadroomEntry{remainingPct: remainingPct, hasFiveHour: &hasFiveHour})
}

func (p *Pool) updateSeatHeadroom(provider, id string, e seatHeadroomEntry) {
	if p == nil || strings.TrimSpace(id) == "" {
		return
	}
	e.remainingPct = min(100, max(0, e.remainingPct))
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seatHeadroom == nil {
		p.seatHeadroom = make(map[string]seatHeadroomEntry)
	}
	key := p.cooldownKey(provider, id)
	prev := p.seatHeadroom[key]
	e.updatedAt = p.now()
	if prev.retryAt.After(e.updatedAt) && !e.retryAt.After(prev.retryAt) {
		return
	}
	if e.hasFiveHour == nil {
		e.hasFiveHour = prev.hasFiveHour
	}
	p.seatHeadroom[key] = e
}

func (p *Pool) seatHeadroomEntry(provider, id string) (seatHeadroomEntry, bool) {
	if p == nil || strings.TrimSpace(id) == "" {
		return seatHeadroomEntry{}, false
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	key := p.cooldownKey(provider, id)
	e, ok := p.seatHeadroom[key]
	if !ok {
		return seatHeadroomEntry{}, false
	}
	if !e.retryAt.IsZero() {
		if !e.retryAt.After(now) {
			delete(p.seatHeadroom, key)
			return seatHeadroomEntry{}, false
		}
		return e, true
	}
	ttl := seatHeadroomTTL
	if e.remainingPct == 0 {
		ttl = seatZeroHeadroomTTL
		if until, cooling := p.cooldownUntil[key]; cooling && until.After(now) {
			return e, true
		}
	}
	if !e.updatedAt.IsZero() && now.Sub(e.updatedAt) >= ttl {
		delete(p.seatHeadroom, key)
		return seatHeadroomEntry{}, false
	}
	return e, true
}

func (p *Pool) SeatHeadroom(provider, id string) (int, bool) {
	e, ok := p.seatHeadroomEntry(provider, id)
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

// codexSeatRank returns (tier, score) for ranking ready Codex OAuth seats:
// tier 2 = 5H rolling-window seat above reserve (>1%),
// tier 1 = usable weekly-only or unsampled seat,
// tier 0 = exhausted or at/below reserve (<=1%).
func (p *Pool) codexSeatRank(id string) (tier int, score int) {
	e, ok := p.seatHeadroomEntry(BackendCodex, id)
	if !ok {
		return 1, 50
	}
	if e.remainingPct <= 1 {
		return 0, e.remainingPct
	}
	if e.hasFiveHour != nil && *e.hasFiveHour {
		return 2, e.remainingPct
	}
	return 1, e.remainingPct
}

// SyncSeatHeadroom refreshes cached OAuth headroom across Codex and Antigravity seats.
func (p *Pool) SyncSeatHeadroom(ctx context.Context, codexUsage *codex.UsageClient) {
	if p == nil {
		return
	}
	if p.CodexStore != nil && codexUsage != nil {
		data := new(codex.AccountsStore)
		if _, err := p.CodexStore.SyncActiveFromLiveAuth(data, p.now()); err == nil {
			codexRunning := p.CodexRunning != nil && p.CodexRunning()
			for _, acct := range data.Accounts {
				if acct.AuthMode != codex.AuthModeChatGPT || ctx.Err() != nil {
					continue
				}
				active := data.ActiveAccountID != nil && *data.ActiveAccountID == acct.ID
				p.sampleCodex(ctx, codexUsage, acct, active && codexRunning)
			}
		}
	}
	if p.health.dir != "" {
		if report, err := p.CreditsSummary(); err == nil {
			p.observeCredits(report)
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
				alias := registry.SafeAlias(acct.Alias, acct.ID)
				failure := p.health.auth(alias, BackendAgy)
				if failure.State != "" && p.now().Sub(failure.At) < time.Minute {
					continue
				}
				if failure.State == "reauth_needed" || failure.State == "retrying" {
					// A reauthorized account has a new snapshot. Leave the old grant alone.
					path, err := p.AgyStore.AccountTokenPath(acct.ID)
					info, statErr := os.Stat(path)
					if err != nil || statErr != nil || !info.ModTime().After(failure.At) {
						continue
					}
				} else if failure.State == "failed" {
					failure.State = "retrying"
					p.health.transition(failure)
					p.AgyUsage.EvictAccessToken(tf)
				}
				snap, uErr := p.AgyUsage.Fetch(ctx, acct.ID, tf)
				p.observeSeat(alias, BackendAgy, uErr, failure.State != "")
				if uErr == nil {
					p.observeQuota(alias, snap.Sample)
					if pct, has := snap.PrimaryHeadroom(); has {
						p.UpdateSeatHeadroom(BackendAgy, acct.ID, pct)
					} else {
						p.mu.Lock()
						delete(p.seatHeadroom, p.cooldownKey(BackendAgy, acct.ID))
						p.mu.Unlock()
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
	normAuth, err := normalizeAuthPref(authPref)
	if err != nil {
		return nil, err
	}
	var useAPI, useOAuth, apiFirst bool
	switch normAuth {
	case "auto":
		useAPI, useOAuth = true, true
		apiFirst = strings.EqualFold(strings.TrimSpace(tier), TierBackground)
	case "credits_first":
		useAPI, useOAuth, apiFirst = true, true, true
	case "api_key":
		useAPI, apiFirst = true, true
	case "oauth":
		useOAuth = true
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
	isolatedOAuth := false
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
		} else if useOAuth && acct.AuthMode == codex.AuthModeChatGPT {
			if p.health.auth(registry.SafeAlias(acct.Name, acct.ID), BackendCodex).State != "" {
				isolatedOAuth = true
				continue
			}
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
	exhaustedOAuth := false
	anyHeadroom := false
	for offset := 0; offset < len(oauthAccts); offset++ {
		acct := oauthAccts[(startIdx+offset)%len(oauthAccts)]
		if p.codexQuotaBlocked(acct.ID, true) {
			exhaustedOAuth = true
			continue
		}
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
			ti, si := p.codexSeatRank(readyOAuth[i].ID)
			tj, sj := p.codexSeatRank(readyOAuth[j].ID)
			if ti != tj {
				return ti > tj
			}
			return si > sj
		})
	} else if anyHeadroom {
		sort.SliceStable(readyOAuth, func(i, j int) bool {
			ti, si := p.codexSeatRank(readyOAuth[i].ID)
			tj, sj := p.codexSeatRank(readyOAuth[j].ID)
			if ti != tj {
				return ti > tj
			}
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
		if exhaustedOAuth {
			return nil, errNoIncludedQuota
		}
		if isolatedOAuth {
			return nil, errors.New("all matching OAuth seats are isolated")
		}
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
func (p *Pool) EnsureCodexToken(ctx context.Context, cand *CodexCandidate, force bool) (result error) {
	if cand == nil {
		return errors.New("nil Codex candidate")
	}
	if cand.AuthMode == codex.AuthModeAPIKey {
		if cand.APIKey == "" {
			return codex.ErrMissingTokens
		}
		return nil
	}
	lock, _ := p.codexRefreshLocks.LoadOrStore(cand.ID, new(sync.Mutex))
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	alias := registry.SafeAlias(cand.Account.Name, cand.ID)
	if p.health.auth(alias, BackendCodex).State != "" {
		return errors.New("OAuth seat is isolated")
	}
	defer func() {
		if result != nil {
			p.observeSeat(alias, BackendCodex, result, false)
		}
	}()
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
				Alias:       registry.SafeAlias(acct.Alias, acct.ID),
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
		if p.health.auth(cand.Alias, BackendAgy).State != "" {
			continue
		}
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
func (p *Pool) ResolveAgySession(ctx context.Context, cand *AgyCandidate, forceRefresh bool) (access, project string, result error) {
	if cand == nil || cand.Token == nil {
		return "", "", usage.ErrMissingAuth
	}
	if cand.Alias != "" {
		if p.health.auth(cand.Alias, BackendAgy).State != "" {
			return "", "", errors.New("OAuth seat is isolated")
		}
		defer func() {
			if result != nil {
				p.observeSeat(cand.Alias, BackendAgy, result, false)
			}
		}()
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
		if err != nil {
			return "", "", err
		}
		if tok != "" {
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

func (p *Pool) hasMatchingCodexAPIKey(filter, authPref string) bool {
	normAuth, err := normalizeAuthPref(authPref)
	if err != nil || normAuth == "oauth" || p == nil || p.CodexStore == nil {
		return false
	}
	data, err := p.CodexStore.Load()
	if err != nil {
		return false
	}
	now := p.now()
	for _, acct := range data.Accounts {
		if acct.AuthMode != codex.AuthModeAPIKey {
			continue
		}
		if acct.AuthData.Key == nil || strings.TrimSpace(*acct.AuthData.Key) == "" {
			continue
		}
		if acct.SubscriptionExpiresAt != nil && !acct.SubscriptionExpiresAt.After(now) {
			continue
		}
		if matchesAccountFilter(acct, filter) {
			return true
		}
	}
	return false
}

func shouldFailoverStatus(status int, errMsg string) bool {
	if status == 0 || status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests || status >= 500 {
		return true
	}
	lower := strings.ToLower(errMsg)
	return strings.Contains(lower, "quota") ||
		strings.Contains(lower, "rate_limit") ||
		strings.Contains(lower, "usage_limit") ||
		strings.Contains(lower, "resource_exhausted") ||
		strings.Contains(lower, "exhausted")
}

func isQuotaHardExhausted(errMsg string) bool {
	lower := strings.ToLower(errMsg)
	return strings.Contains(lower, "insufficient_quota") ||
		strings.Contains(lower, "credit_balance_exhausted") ||
		strings.Contains(lower, "billing_hard_limit_reached") ||
		strings.Contains(lower, "exceeded your current quota")
}

func isOAuthUnsupportedModelError(status int, errMsg string) bool {
	if status != http.StatusBadRequest && status != http.StatusNotFound {
		return false
	}
	lower := strings.ToLower(errMsg)
	return strings.Contains(lower, "not supported when using codex") ||
		strings.Contains(lower, "model_not_found") ||
		strings.Contains(lower, "model_not_in_accessible_catalog") ||
		(strings.Contains(lower, "model") && strings.Contains(lower, "does not exist"))
}

func cooldownForError(status int, errMsg string) time.Duration {
	if isQuotaHardExhausted(errMsg) {
		return 6 * time.Hour
	}
	return cooldownForStatus(status)
}

func cooldownForStatus(status int) time.Duration {
	switch status {
	case http.StatusTooManyRequests:
		return 5 * time.Minute
	case http.StatusUnauthorized, http.StatusForbidden:
		return 10 * time.Minute
	default:
		return defaultCooldown
	}
}
