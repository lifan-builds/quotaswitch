// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const (
	defaultCooldown                  = 2 * time.Minute
	seatHeadroomTTL                  = 10 * time.Minute
	seatZeroHeadroomTTL              = 5 * time.Minute
	defaultCodexMaxConcurrency       = 2
	maxCodexMaxConcurrency           = 3
	unknownResetBenchDuration        = 30 * time.Minute
	unknownResetRecheckInterval      = 5 * time.Minute
	maxTransientRetryAfter           = 5 * time.Minute
	envCodexMaxConcurrency           = "QUOTASWITCH_CODEX_MAX_CONCURRENCY"
	defaultCodexSeatDispatchInterval = 350 * time.Millisecond
	maxCodexSeatDispatchInterval     = 2 * time.Second
	codexBurstWindow                 = 60 * time.Second
	codexBurstSoftThreshold          = 10
	envCodexSeatPaceInterval         = "QUOTASWITCH_CODEX_SEAT_PACE_INTERVAL"
	singleSeatDefaultConcurrency     = defaultCodexMaxConcurrency
	minPacedConcurrency              = 1
	maxTransient429Retries           = 4
	maxTransient429TotalWait         = 65 * time.Second
	maxExplicitTransientWait         = 60 * time.Second
	pacerSuccessStepUp               = 4
)

type codexSlotWaiter struct {
	ch      chan struct{}
	granted bool
}

type codexSeatPacer struct {
	inFlight         int
	limit            int // 0 = uncapped unless scarce-seat concurrency cap applies
	consecutiveOK    int
	consecutive429   int
	paceUntil        time.Time
	lastRateLimitAt  time.Time
	lastDispatchAt   time.Time
	recentDispatches []time.Time
	waiters          []*codexSlotWaiter
}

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
	owner            string
	remainingPct     int
	hasFiveHour      *bool
	pressure         bool
	fiveHourResetAt  time.Time
	updatedAt        time.Time
	retryAt          time.Time
	checkWeeklyReset bool
}

type Pool struct {
	health            healthTracker
	alerts            chan authAlert
	alertSeats        map[string]map[string]string
	activeLowHeadroom map[string]lowHeadroomAlert
	CodexStore        *codex.Store
	CodexOAuth        codex.OAuthConfig
	AutoRelogin       *codex.AutoReloginer
	AgyStore          *registry.Store
	AgyStorage        *agy.Storage
	AgyUsage          *usage.Client
	Now               func() time.Time
	// CodexRunning reports whether Codex is running; the active account's single-use
	// refresh token must not be rotated while Codex holds it.
	CodexRunning func() bool
	// CodexMaxConcurrencyPerSeat sets the hard in-flight concurrency cap per
	// Codex OAuth seat (default 2, clamped to [1, 3]).
	CodexMaxConcurrencyPerSeat int
	// CodexSeatMinDispatchInterval sets the smooth minimum spacing between
	// consecutive dispatches on the same Codex OAuth seat (default 750ms;
	// negative disables dispatch pacing). Under burst spikes, spacing ramps
	// smoothly up to maxCodexSeatDispatchInterval.
	CodexSeatMinDispatchInterval time.Duration
	// SessionAffinityTTL sets the sticky session-to-account TTL (default 36h,
	// clamped to [24h, 48h]).
	SessionAffinityTTL time.Duration
	// CodexPoolStatePath optionally overrides the atomic persistence path for
	// sessionAffinity and benchedUntil state (defaults to codex_pool_state.json
	// inside CodexStore.SwitcherDir).
	CodexPoolStatePath string
	// CircuitBreaker tracks Codex OAuth 429 storms and 401 ban waves and trips
	// codex_oauth_gate.json back to disabled automatically.
	CircuitBreaker *codex.OAuthCircuitBreaker
	// DisableCodexLiveAuthAutoSync disables automatic 2-way synchronization of
	// ~/.codex/auth.json (can also be disabled via QUOTASWITCH_CODEX_LIVE_SYNC=0).
	DisableCodexLiveAuthAutoSync bool
	// Logf receives non-secret pool lifecycle metadata (never tokens or prompts).
	Logf func(string, ...any)

	mu                sync.Mutex
	persistMu         sync.Mutex
	poolStateFile     os.FileInfo
	preferredCodex    string
	preferredAgy      string
	cooldownUntil     map[string]time.Time
	benchedUntil      map[string]time.Time
	benchInfo         map[string]codexBenchInfo
	benchClearedAt    map[string]time.Time
	rateLimitUntil    map[string]time.Time
	seatPacers        map[string]*codexSeatPacer
	seatHeadroom      map[string]seatHeadroomEntry
	weeklyHistory     map[string]weeklyHistory
	seatUsedAt        map[string]time.Time
	seatInstallIDs    map[string]string
	sessionAffinity   map[string]sessionAffinityBinding
	quotaChecks       map[string]*nativeQuotaCheck
	projectCache      map[string]string
	creditMu          sync.Mutex
	inFlightCredit    map[string]float64
	codexRefreshLocks sync.Map
}

func NewPool(codexStore *codex.Store, agyStore *registry.Store, agyStorage *agy.Storage, agyUsage *usage.Client) *Pool {
	if agyUsage == nil {
		agyUsage = usage.NewClient("gateway")
	}
	p := &Pool{
		CodexStore:      codexStore,
		CodexOAuth:      codex.DefaultOAuthConfig(),
		AgyStore:        agyStore,
		AgyStorage:      agyStorage,
		AgyUsage:        agyUsage,
		Now:             time.Now,
		CircuitBreaker:  codex.NewOAuthCircuitBreaker(codex.DefaultOAuthCircuitBreakerConfig()),
		cooldownUntil:   make(map[string]time.Time),
		benchedUntil:    make(map[string]time.Time),
		rateLimitUntil:  make(map[string]time.Time),
		seatPacers:      make(map[string]*codexSeatPacer),
		seatHeadroom:    make(map[string]seatHeadroomEntry),
		seatInstallIDs:  make(map[string]string),
		sessionAffinity: make(map[string]sessionAffinityBinding),
		projectCache:    make(map[string]string),
		inFlightCredit:  make(map[string]float64),
	}
	_ = p.LoadCodexPoolState()
	return p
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

// CodexOAuthGate returns the persisted Codex OAuth pool gate and effective status.
// If the persisted gate is only a temporary quota_reset pause while at least
// one eligible ChatGPT OAuth seat is healthy and usable, the stale quota_reset
// lock is automatically cleared so healthy seats keep serving traffic. Confirmed
// downgrade locks (Item 633) and 401 ban waves are never bypassed.
func (p *Pool) CodexOAuthGate() (*codex.OAuthPoolGate, string) {
	now := p.now()
	if p == nil || p.CodexStore == nil {
		return (*codex.Store)(nil).OAuthGate(now)
	}
	// An unreadable reset notification must not displace live routing state.
	p.syncCodexClears()
	gate, status := p.CodexStore.OAuthGate(now)
	if status == codex.OAuthPoolStatusDisabled && gate != nil && gate.IsQuotaResetLock() && p.countUsableCodexOAuthSeats(now, "") > 0 {
		if cleared, ok, err := p.CodexStore.ClearQuotaResetGate(now, "auto-cleared stale quota_reset gate: healthy Codex OAuth seat available"); err == nil && ok && cleared != nil {
			return cleared, codex.OAuthPoolStatusFull
		}
		return p.CodexStore.OAuthGate(now)
	}
	return gate, status
}

// countUsableCodexOAuthSeats counts stored ChatGPT OAuth seats (excluding
// excludeID) that are locally eligible and not benched, cooling down,
// auth-invalid, or known quota-exhausted. Never triggers network calls.
func (p *Pool) countUsableCodexOAuthSeats(now time.Time, excludeID string) int {
	if p == nil || p.CodexStore == nil {
		return 0
	}
	data, err := p.CodexStore.Load()
	if err != nil || data == nil {
		return 0
	}
	excludeID = strings.TrimSpace(excludeID)
	usable := 0
	for _, acct := range data.Accounts {
		if acct.AuthMode != codex.AuthModeChatGPT {
			continue
		}
		if excludeID != "" && acct.ID == excludeID {
			continue
		}
		if acct.IsAuthInvalid() || p.health.auth(registry.SafeAlias(acct.Name, acct.ID), BackendCodex).State != "" {
			continue
		}
		if p.isCodexBenched(acct.ID, now) || p.isCoolingDown(BackendCodex, acct.ID, now) {
			continue
		}
		if e, known := p.codexHeadroom(acct); known {
			if e.quotaBlocked(true) || e.remainingPct <= CodexSessionReservePct {
				continue
			}
			usable++
			continue
		}
		if acct.AuthStatus == codex.AuthStatusQuotaExhausted {
			continue
		}
		usable++
	}
	return usable
}

// CodexOAuthDisabled reports whether the Codex OAuth pool is disabled (zero seats,
// zero OpenAI usage/health/token-refresh polling).
func (p *Pool) CodexOAuthDisabled() bool {
	_, status := p.CodexOAuthGate()
	return status == codex.OAuthPoolStatusDisabled
}

func (p *Pool) recordCodexCanarySuccess(seatID string) {
	if p == nil || p.CodexStore == nil || strings.TrimSpace(seatID) == "" {
		return
	}
	now := p.now()
	gate, status := p.CodexOAuthGate()
	if status != codex.OAuthPoolStatusCanary || gate == nil || gate.CanarySeatID != seatID {
		return
	}
	_ = p.CodexStore.RecordCanarySuccess(now, seatID)
}

func (p *Pool) recordCodexOAuthCircuitEvent(eventType, seatID string, status int, detail string) (bool, string) {
	return p.recordCodexOAuthCircuitEventWithReset(eventType, seatID, status, detail, time.Time{})
}

func (p *Pool) recordCodexOAuthCircuitEventWithReset(eventType, seatID string, status int, detail string, explicitReset time.Time) (bool, string) {
	if p == nil || p.CodexStore == nil || strings.TrimSpace(seatID) == "" {
		return false, ""
	}
	p.mu.Lock()
	cb := p.CircuitBreaker
	if cb == nil {
		cb = codex.NewOAuthCircuitBreaker(codex.DefaultOAuthCircuitBreakerConfig())
		p.CircuitBreaker = cb
	}
	p.mu.Unlock()
	now := p.now()
	var nextReset time.Time
	otherHealthy := -1
	if eventType == codex.OAuthCircuitEvent429 {
		nextReset = p.nextCodexFiveHourReset(now, explicitReset)
		otherHealthy = p.countUsableCodexOAuthSeats(now, seatID)
	}
	tripped, reason, _ := cb.RecordWithResetAndRemaining(p.CodexStore, now, eventType, seatID, status, detail, nextReset, otherHealthy)
	return tripped, reason
}

func (p *Pool) nextCodexFiveHourReset(now, explicitReset time.Time) time.Time {
	var earliest time.Time
	consider := func(t time.Time) {
		if t.IsZero() || !t.After(now) {
			return
		}
		if t.Sub(now) > codex.MaxCircuit429Cooldown {
			return
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	consider(explicitReset)
	p.mu.Lock()
	for k, e := range p.seatHeadroom {
		if !strings.HasPrefix(k, BackendCodex+":") {
			continue
		}
		consider(e.fiveHourResetAt)
		if e.remainingPct == 0 && e.hasFiveHour != nil && *e.hasFiveHour {
			consider(e.retryAt)
		}
	}
	p.mu.Unlock()
	return earliest
}

func (p *Pool) codexSeatConcurrencyLimit() int {
	limit := defaultCodexMaxConcurrency
	if p != nil && p.CodexMaxConcurrencyPerSeat > 0 {
		limit = p.CodexMaxConcurrencyPerSeat
	} else if raw := strings.TrimSpace(os.Getenv(envCodexMaxConcurrency)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	if limit < minPacedConcurrency {
		return minPacedConcurrency
	}
	if limit > maxCodexMaxConcurrency {
		return maxCodexMaxConcurrency
	}
	return limit
}

// MarkCodexBenched benches a Codex OAuth seat for duration d (defaulting to
// unknownResetBenchDuration when d <= 0) without inventing a 6-hour ban.
func (p *Pool) MarkCodexBenched(id string, d time.Duration) {
	p.markCodexBenchedWithReset(id, d, "", d > 0, time.Time{})
}

func (p *Pool) markCodexBenched(id string, d time.Duration, owner string) {
	p.markCodexBenchedWithReset(id, d, owner, d > 0, time.Time{})
}

func (p *Pool) markCodexBenchedWithReset(id string, d time.Duration, owner string, resetKnown bool, expectedResetAt time.Time) {
	if p == nil || id == "" {
		return
	}
	if d <= 0 {
		d = unknownResetBenchDuration
		resetKnown = false
	}
	now := p.now()
	until := now.Add(d)
	if resetKnown && expectedResetAt.IsZero() {
		expectedResetAt = until
	}
	p.mu.Lock()
	if p.benchedUntil == nil {
		p.benchedUntil = make(map[string]time.Time)
	}
	if p.benchInfo == nil {
		p.benchInfo = make(map[string]codexBenchInfo)
	}
	p.benchInfo[id] = codexBenchInfo{
		At:              now.UTC(),
		Owner:           owner,
		ResetKnown:      resetKnown,
		ExpectedResetAt: expectedResetAt.UTC(),
	}
	if until.After(p.benchedUntil[id]) {
		p.benchedUntil[id] = until
	}
	if p.cooldownUntil == nil {
		p.cooldownUntil = make(map[string]time.Time)
	}
	key := p.cooldownKey(BackendCodex, id)
	if until.After(p.cooldownUntil[key]) {
		p.cooldownUntil[key] = until
	}
	if p.preferredCodex == id {
		p.preferredCodex = ""
	}
	p.mu.Unlock()
	_ = p.persistCodexPoolState()
}

// transientThrottleCooldown computes a short cooldown for transient 429/TPM/RPM
// throttling: honors explicit Retry-After (seconds or HTTP-date) clamped to
// maxTransientRetryAfter, otherwise uses progressive 15s -> 30s -> 60s backoff.
func (p *Pool) transientThrottleCooldown(id string, now time.Time, err error) time.Duration {
	if explicitWait, ok := codexExplicitRetryWait(now, err); ok && explicitWait > 0 {
		if explicitWait > maxTransientRetryAfter {
			return maxTransientRetryAfter
		}
		if explicitWait < time.Second {
			return time.Second
		}
		return explicitWait
	}
	steps := [...]time.Duration{15 * time.Second, 30 * time.Second, 60 * time.Second}
	if p == nil || id == "" {
		return steps[0]
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seatPacers == nil {
		p.seatPacers = make(map[string]*codexSeatPacer)
	}
	pacer := p.seatPacers[id]
	if pacer == nil {
		pacer = &codexSeatPacer{}
		p.seatPacers[id] = pacer
	}
	if pacer.lastRateLimitAt.IsZero() || now.Sub(pacer.lastRateLimitAt) > 5*time.Minute {
		pacer.consecutive429 = 0
	}
	pacer.consecutive429++
	pacer.lastRateLimitAt = now
	idx := min(max(0, pacer.consecutive429-1), len(steps)-1)
	return steps[idx]
}

// recordCodexShortCooldown applies a short transient rate-limit cooldown to a
// Codex OAuth seat without benching it, zeroing its headroom, or disabling the pool.
func (p *Pool) recordCodexShortCooldown(id string, now time.Time, err error) time.Duration {
	if p == nil || id == "" {
		return 0
	}
	d := p.transientThrottleCooldown(id, now, err)
	until := now.Add(d)
	p.mu.Lock()
	if p.rateLimitUntil == nil {
		p.rateLimitUntil = make(map[string]time.Time)
	}
	key := p.cooldownKey(BackendCodex, id)
	if until.After(p.rateLimitUntil[key]) {
		p.rateLimitUntil[key] = until
	}
	if p.seatPacers == nil {
		p.seatPacers = make(map[string]*codexSeatPacer)
	}
	pacer := p.seatPacers[id]
	if pacer == nil {
		pacer = &codexSeatPacer{}
		p.seatPacers[id] = pacer
	}
	pacer.consecutiveOK = 0
	pacer.lastRateLimitAt = now
	if until.After(pacer.paceUntil) {
		pacer.paceUntil = until
	}
	p.mu.Unlock()
	return d
}

func (p *Pool) CodexBenchedUntil(id string) (time.Time, bool) {
	if p == nil || id == "" {
		return time.Time{}, false
	}
	now := p.now()
	pruned := false
	p.mu.Lock()
	until, ok := p.benchedUntil[id]
	if !ok || !until.After(now) {
		if ok {
			delete(p.benchedUntil, id)
			delete(p.benchInfo, id)
			pruned = true
		}
		p.mu.Unlock()
		if pruned {
			_ = p.persistCodexPoolState()
		}
		return time.Time{}, false
	}
	p.mu.Unlock()
	return until, true
}

func (p *Pool) isCodexBenched(id string, now time.Time) bool {
	if p == nil || id == "" {
		return false
	}
	pruned := false
	p.mu.Lock()
	until, ok := p.benchedUntil[id]
	if !ok {
		p.mu.Unlock()
		return false
	}
	if !until.After(now) {
		delete(p.benchedUntil, id)
		delete(p.benchInfo, id)
		pruned = true
		p.mu.Unlock()
		if pruned {
			_ = p.persistCodexPoolState()
		}
		return false
	}
	p.mu.Unlock()
	return true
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
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	key := p.cooldownKey(provider, id)
	// A stream started before a quota denial or bench can finish well after it.
	if provider == BackendCodex && p.benchedUntil[id].After(now) {
		return
	}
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
			if tier := p.codexStickyTierLocked(id, now); tier > 0 && tier >= p.codexStickyTierLocked(p.preferredCodex, now) {
				p.preferredCodex = id
			}
		case BackendAgy:
			p.preferredAgy = id
		}
	}
	if provider == BackendAgy {
		if p.seatUsedAt == nil {
			p.seatUsedAt = make(map[string]time.Time)
		}
		p.seatUsedAt[key] = now
	}
}

func (p *Pool) recordAgySeatUsed(id string) {
	if p == nil || strings.TrimSpace(id) == "" {
		return
	}
	p.mu.Lock()
	if p.seatUsedAt == nil {
		p.seatUsedAt = make(map[string]time.Time)
	}
	p.seatUsedAt[p.cooldownKey(BackendAgy, id)] = p.now()
	p.mu.Unlock()
}

func (p *Pool) isCoolingDown(provider, id string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := p.cooldownKey(provider, id)
	if provider == BackendCodex && p.benchedUntil[id].After(now) {
		return true
	}
	if p.seatHeadroom[key].retryAt.After(now) {
		return true
	}
	if until, ok := p.rateLimitUntil[key]; ok {
		if until.After(now) {
			return true
		}
		delete(p.rateLimitUntil, key)
	}
	until, ok := p.cooldownUntil[key]
	if !ok {
		return false
	}
	if !until.After(now) {
		delete(p.cooldownUntil, key)
		return false
	}
	return true
}

func (p *Pool) isCodexTransientRateLimited(id string, now time.Time) bool {
	if p == nil || id == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := p.cooldownKey(BackendCodex, id)
	if p.benchedUntil[id].After(now) {
		return false
	}
	if p.seatHeadroom[key].retryAt.After(now) {
		return false
	}
	if until, ok := p.cooldownUntil[key]; ok && until.After(now) {
		return false
	}
	until, ok := p.rateLimitUntil[key]
	if !ok {
		return false
	}
	if !until.After(now) {
		delete(p.rateLimitUntil, key)
		return false
	}
	return true
}

func (p *Pool) codexRateLimitRemaining(id string, now time.Time) time.Duration {
	if p == nil || id == "" {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := p.cooldownKey(BackendCodex, id)
	until, ok := p.rateLimitUntil[key]
	if !ok {
		return 0
	}
	if !until.After(now) {
		delete(p.rateLimitUntil, key)
		return 0
	}
	return until.Sub(now)
}

func (p *Pool) markCodexRateLimited(id string, holdoffUntil time.Time, explicitWait time.Duration, attemptStartedAt time.Time) time.Duration {
	if p == nil || id == "" {
		return 0
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rateLimitUntil == nil {
		p.rateLimitUntil = make(map[string]time.Time)
	}
	key := p.cooldownKey(BackendCodex, id)
	if holdoffUntil.After(p.rateLimitUntil[key]) {
		p.rateLimitUntil[key] = holdoffUntil
	}
	if p.seatPacers == nil {
		p.seatPacers = make(map[string]*codexSeatPacer)
	}
	pacer := p.seatPacers[id]
	if pacer == nil {
		pacer = &codexSeatPacer{}
		p.seatPacers[id] = pacer
	}
	pacer.consecutiveOK = 0
	sameBurst := !pacer.lastRateLimitAt.IsZero() && !attemptStartedAt.IsZero() && !attemptStartedAt.After(pacer.lastRateLimitAt)
	if !sameBurst {
		pacer.consecutive429++
		pacer.lastRateLimitAt = now
		// Adaptive concurrency tightening (AIMD): immediately drop to 2 on first
		// transient 429 burst, and to 1 if 429s persist under contention.
		if pacer.consecutive429 == 1 {
			nextLimit := 2
			if pacer.limit == 0 || nextLimit < pacer.limit {
				pacer.limit = max(minPacedConcurrency, nextLimit)
			}
		} else {
			pacer.limit = minPacedConcurrency
		}
	}

	var wait time.Duration
	if explicitWait > 0 && explicitWait <= maxExplicitTransientWait {
		wait = explicitWait
		if target := now.Add(explicitWait); target.After(pacer.paceUntil) {
			pacer.paceUntil = target
		}
	} else if explicitWait == 0 {
		if sameBurst && pacer.paceUntil.After(now) {
			wait = pacer.paceUntil.Sub(now)
		} else {
			backoffs := [...]time.Duration{
				500 * time.Millisecond,
				1200 * time.Millisecond,
				2500 * time.Millisecond,
				5000 * time.Millisecond,
			}
			idx := max(0, min(pacer.consecutive429-1, len(backoffs)-1))
			base := backoffs[idx]
			jitter := time.Duration(rand.Int64N(int64(base / 4)))
			wait = base + jitter
			if target := now.Add(wait); target.After(pacer.paceUntil) {
				pacer.paceUntil = target
			}
		}
	}
	return wait
}

func (p *Pool) recordCodexSeatSuccess(id string, attemptStartedAt time.Time) {
	if p == nil || id == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	pacer := p.seatPacers[id]
	if pacer == nil {
		return
	}
	pacer.consecutive429 = 0
	pacer.consecutiveOK++
	if !pacer.lastRateLimitAt.IsZero() && attemptStartedAt.After(pacer.lastRateLimitAt) {
		delete(p.rateLimitUntil, p.cooldownKey(BackendCodex, id))
		pacer.paceUntil = time.Time{}
	}
	if pacer.limit > 0 && pacer.consecutiveOK >= pacerSuccessStepUp {
		pacer.consecutiveOK = 0
		pacer.limit++
		if pacer.limit >= singleSeatDefaultConcurrency {
			pacer.limit = 0
		}
		p.grantCodexSeatWaitersLocked(id, pacer)
	}
	if p.canCleanupCodexPacerLocked(pacer, p.now()) {
		delete(p.seatPacers, id)
	}
}

func (p *Pool) codexSeatEffectiveLimitLocked(pacer *codexSeatPacer) int {
	effLimit := p.codexSeatConcurrencyLimit()
	if pacer != nil && pacer.limit > 0 && pacer.limit < effLimit {
		effLimit = pacer.limit
	}
	return effLimit
}

func (p *Pool) grantCodexSeatWaitersLocked(id string, pacer *codexSeatPacer) {
	if pacer == nil || len(pacer.waiters) == 0 {
		return
	}
	effLimit := p.codexSeatEffectiveLimitLocked(pacer)
	for len(pacer.waiters) > 0 && (effLimit <= 0 || pacer.inFlight < effLimit) {
		w := pacer.waiters[0]
		pacer.waiters[0] = nil
		pacer.waiters = pacer.waiters[1:]
		pacer.inFlight++
		w.granted = true
		close(w.ch)
	}
	if len(pacer.waiters) == 0 {
		pacer.waiters = nil
	}
}

func (p *Pool) codexSeatDispatchInterval() time.Duration {
	if p != nil && p.CodexSeatMinDispatchInterval < 0 {
		return 0
	}
	if p != nil && p.CodexSeatMinDispatchInterval > 0 {
		return min(p.CodexSeatMinDispatchInterval, maxCodexSeatDispatchInterval)
	}
	if raw := strings.TrimSpace(os.Getenv(envCodexSeatPaceInterval)); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil {
			if d <= 0 {
				return 0
			}
			return min(d, maxCodexSeatDispatchInterval)
		}
	}
	return defaultCodexSeatDispatchInterval
}

func (p *Pool) pruneCodexDispatchesLocked(pacer *codexSeatPacer, now time.Time) {
	if pacer == nil || len(pacer.recentDispatches) == 0 {
		return
	}
	cutoff := now.Add(-codexBurstWindow)
	keep := pacer.recentDispatches[:0]
	for _, ts := range pacer.recentDispatches {
		if ts.After(cutoff) {
			keep = append(keep, ts)
		}
	}
	if len(keep) == 0 {
		pacer.recentDispatches = nil
	} else {
		pacer.recentDispatches = keep
	}
}

func (p *Pool) nextCodexDispatchWaitLocked(pacer *codexSeatPacer, now time.Time) time.Duration {
	base := p.codexSeatDispatchInterval()
	if base <= 0 || pacer == nil || pacer.lastDispatchAt.IsZero() {
		return 0
	}
	p.pruneCodexDispatchesLocked(pacer, now)
	interval := base
	n := len(pacer.recentDispatches)
	if n >= codexBurstSoftThreshold*2 {
		interval = min(base*4, maxCodexSeatDispatchInterval)
	} else if n >= codexBurstSoftThreshold {
		interval = min(base*2, maxCodexSeatDispatchInterval)
	}
	nextAllowed := pacer.lastDispatchAt.Add(interval)
	if !nextAllowed.After(now) {
		return 0
	}
	return min(nextAllowed.Sub(now), maxCodexSeatDispatchInterval)
}

func (p *Pool) recordCodexDispatchLocked(pacer *codexSeatPacer, now time.Time) {
	if pacer == nil || p.codexSeatDispatchInterval() <= 0 {
		return
	}
	p.pruneCodexDispatchesLocked(pacer, now)
	pacer.lastDispatchAt = now
	pacer.recentDispatches = append(pacer.recentDispatches, now)
}

func (p *Pool) canCleanupCodexPacerLocked(pacer *codexSeatPacer, now time.Time) bool {
	if pacer == nil {
		return false
	}
	p.pruneCodexDispatchesLocked(pacer, now)
	return pacer.inFlight == 0 &&
		len(pacer.waiters) == 0 &&
		pacer.limit == 0 &&
		!pacer.paceUntil.After(now) &&
		len(pacer.recentDispatches) == 0
}

func (p *Pool) releaseCodexSeatSlotLocked(id string) {
	cur := p.seatPacers[id]
	if cur == nil {
		return
	}
	if cur.inFlight > 0 {
		cur.inFlight--
	}
	p.grantCodexSeatWaitersLocked(id, cur)
	if p.canCleanupCodexPacerLocked(cur, p.now()) {
		delete(p.seatPacers, id)
	}
}

func (p *Pool) makeCodexSlotReleaser(id string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			p.releaseCodexSeatSlotLocked(id)
			p.mu.Unlock()
		})
	}
}

// reorderCodexCandidatesForAvailability spills new/unbound sessions off
// saturated OAuth seats onto idle peer seats so concurrent workers spread
// evenly across healthy seats. Conversations already bound to a healthy seat
// stay strictly pinned to that seat (never hopping seats mid-conversation).
func (p *Pool) reorderCodexCandidatesForAvailability(candidates []CodexCandidate, bound sessionAffinityBinding) []CodexCandidate {
	if p == nil || len(candidates) < 2 || candidates[0].AuthMode != codex.AuthModeChatGPT {
		return candidates
	}
	if bound.seatID != "" && bound.seatID == candidates[0].ID {
		return candidates
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()

	seatState := func(cand CodexCandidate) (tier int, inFlight int, waiters int, effLimit int, paced bool) {
		tier = p.codexStickyTierLocked(cand.ID, now)
		pacer := p.seatPacers[cand.ID]
		effLimit = p.codexSeatEffectiveLimitLocked(pacer)
		if pacer != nil {
			inFlight = pacer.inFlight
			waiters = len(pacer.waiters)
			paced = pacer.paceUntil.After(now)
		}
		return tier, inFlight, waiters, effLimit, paced
	}

	c0Tier, c0InFlight, c0Waiters, c0Limit, c0Paced := seatState(candidates[0])
	if !c0Paced && (c0Limit <= 0 || (c0InFlight < c0Limit && c0Waiters == 0)) {
		return candidates
	}

	c0Load := c0InFlight + c0Waiters
	isBound := bound.seatID != "" && bound.seatID == candidates[0].ID

	bestFreeIdx := -1
	bestFreeTier := -1
	bestFreeInFlight := 0

	bestQueuedIdx := -1
	bestQueuedTier := -1
	bestQueuedLoad := 0

	for i := 1; i < len(candidates); i++ {
		cand := candidates[i]
		if cand.AuthMode != codex.AuthModeChatGPT {
			continue
		}
		tier, inFlight, waiters, effLimit, paced := seatState(cand)
		if tier == 0 {
			continue
		}
		if e, ok := p.seatHeadroomEntryLocked(BackendCodex, cand.ID, now); ok && e.remainingPct <= CodexSessionReservePct {
			continue
		}
		if !paced && (effLimit <= 0 || (inFlight < effLimit && waiters == 0)) {
			if bestFreeIdx == -1 || tier > bestFreeTier || (tier == bestFreeTier && inFlight < bestFreeInFlight) {
				bestFreeIdx = i
				bestFreeTier = tier
				bestFreeInFlight = inFlight
			}
			continue
		}
		if paced {
			continue
		}
		load := inFlight + waiters
		better := false
		if isBound {
			better = load+1 < c0Load || (tier > c0Tier && load <= c0Load)
		} else {
			better = load < c0Load || (tier > c0Tier && load <= c0Load)
		}
		if !better {
			continue
		}
		if bestQueuedIdx == -1 || load < bestQueuedLoad || (load == bestQueuedLoad && tier > bestQueuedTier) {
			bestQueuedIdx = i
			bestQueuedTier = tier
			bestQueuedLoad = load
		}
	}

	pick := bestFreeIdx
	if pick == -1 {
		pick = bestQueuedIdx
	}
	if pick <= 0 {
		return candidates
	}
	ordered := make([]CodexCandidate, 0, len(candidates))
	ordered = append(ordered, candidates[pick])
	ordered = append(ordered, candidates[:pick]...)
	ordered = append(ordered, candidates[pick+1:]...)
	return ordered
}

// shouldDeferBusyCodexSeat reports whether candID is currently full and at
// least one later non-deferred OAuth candidate has an open slot right now.
func (p *Pool) shouldDeferBusyCodexSeat(candID string, rest []CodexCandidate, deferred map[string]bool) bool {
	if p == nil || candID == "" || len(rest) == 0 {
		return false
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()

	pacer := p.seatPacers[candID]
	effLimit := p.codexSeatEffectiveLimitLocked(pacer)
	if pacer == nil || (effLimit <= 0 || (pacer.inFlight < effLimit && len(pacer.waiters) == 0)) {
		return false
	}
	for _, other := range rest {
		if other.AuthMode != codex.AuthModeChatGPT || deferred[other.ID] || other.ID == candID {
			continue
		}
		if p.codexStickyTierLocked(other.ID, now) == 0 {
			continue
		}
		if e, ok := p.seatHeadroomEntryLocked(BackendCodex, other.ID, now); ok && e.remainingPct <= CodexSessionReservePct {
			continue
		}
		op := p.seatPacers[other.ID]
		oLimit := p.codexSeatEffectiveLimitLocked(op)
		if op == nil || (!op.paceUntil.After(now) && (oLimit <= 0 || (op.inFlight < oLimit && len(op.waiters) == 0))) {
			return true
		}
	}
	return false
}

func (p *Pool) acquireCodexSeatSlot(ctx context.Context, id string, scarce bool, sleepFn func(context.Context, time.Duration) error) (func(), error) {
	if p == nil || id == "" {
		return func() {}, nil
	}
	if t := timingFor(ctx); t != nil {
		start := time.Now()
		defer func() {
			t.slots++
			t.wait += time.Since(start)
			t.canceledWait = ctx.Err() != nil
		}()
	}
	pacedOnce := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		now := p.now()
		p.mu.Lock()
		pacer := p.seatPacers[id]
		if scarce && !pacedOnce && pacer != nil && pacer.paceUntil.After(now) {
			wait := pacer.paceUntil.Sub(now)
			p.mu.Unlock()
			if err := sleepFn(ctx, wait); err != nil {
				return nil, err
			}
			// Guard against a frozen test clock that does not advance across sleepFn.
			if !p.now().After(now) {
				pacedOnce = true
			}
			continue
		}
		effLimit := p.codexSeatEffectiveLimitLocked(pacer)
		if effLimit > 0 && pacer != nil && (pacer.inFlight >= effLimit || len(pacer.waiters) > 0) {
			w := &codexSlotWaiter{ch: make(chan struct{})}
			pacer.waiters = append(pacer.waiters, w)
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				p.mu.Lock()
				if w.granted {
					p.releaseCodexSeatSlotLocked(id)
				} else if cur := p.seatPacers[id]; cur != nil {
					for i, cand := range cur.waiters {
						if cand == w {
							copy(cur.waiters[i:], cur.waiters[i+1:])
							cur.waiters[len(cur.waiters)-1] = nil
							cur.waiters = cur.waiters[:len(cur.waiters)-1]
							break
						}
					}
					if len(cur.waiters) == 0 {
						cur.waiters = nil
					}
					if p.canCleanupCodexPacerLocked(cur, p.now()) {
						delete(p.seatPacers, id)
					}
				}
				p.mu.Unlock()
				return nil, ctx.Err()
			case <-w.ch:
				if err := ctx.Err(); err != nil {
					p.mu.Lock()
					p.releaseCodexSeatSlotLocked(id)
					p.mu.Unlock()
					return nil, err
				}
				p.mu.Lock()
				now = p.now()
				if scarce && !pacedOnce && p.seatPacers[id] != nil && p.seatPacers[id].paceUntil.After(now) {
					wait := p.seatPacers[id].paceUntil.Sub(now)
					p.releaseCodexSeatSlotLocked(id)
					p.mu.Unlock()
					if err := sleepFn(ctx, wait); err != nil {
						return nil, err
					}
					if !p.now().After(now) {
						pacedOnce = true
					}
					continue
				}
				var dispatchWait time.Duration
				if sleepFn != nil {
					dispatchWait = p.nextCodexDispatchWaitLocked(p.seatPacers[id], now)
					p.recordCodexDispatchLocked(p.seatPacers[id], now.Add(dispatchWait))
				}
				if p.seatUsedAt == nil {
					p.seatUsedAt = make(map[string]time.Time)
				}
				p.seatUsedAt[id] = now.Add(dispatchWait)
				p.mu.Unlock()
				if dispatchWait > 0 {
					if err := sleepFn(ctx, dispatchWait); err != nil {
						p.mu.Lock()
						p.releaseCodexSeatSlotLocked(id)
						p.mu.Unlock()
						return nil, err
					}
				}
				return p.makeCodexSlotReleaser(id), nil
			}
		}
		if p.seatPacers == nil {
			p.seatPacers = make(map[string]*codexSeatPacer)
		}
		if pacer == nil {
			pacer = &codexSeatPacer{}
			p.seatPacers[id] = pacer
		}
		pacer.inFlight++
		var dispatchWait time.Duration
		if sleepFn != nil {
			dispatchWait = p.nextCodexDispatchWaitLocked(pacer, now)
			p.recordCodexDispatchLocked(pacer, now.Add(dispatchWait))
		}
		if p.seatUsedAt == nil {
			p.seatUsedAt = make(map[string]time.Time)
		}
		p.seatUsedAt[id] = now.Add(dispatchWait)
		p.mu.Unlock()
		if dispatchWait > 0 {
			if err := sleepFn(ctx, dispatchWait); err != nil {
				p.mu.Lock()
				p.releaseCodexSeatSlotLocked(id)
				p.mu.Unlock()
				return nil, err
			}
		}

		return p.makeCodexSlotReleaser(id), nil
	}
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
	if e.owner == "" {
		e.owner = prev.owner
	} else {
		checking := p.quotaChecks[id]
		if (checking != nil && checking.owner != e.owner) || (prev.owner != "" && prev.owner != e.owner) {
			// A slow response from the former workspace cannot replace a
			// newer observation after the slot was rebound.
			return
		}
	}
	e.updatedAt = p.now()
	if prev.retryAt.After(e.updatedAt) && !e.retryAt.After(prev.retryAt) {
		return
	}
	if e.hasFiveHour == nil {
		e.hasFiveHour = prev.hasFiveHour
	}
	if provider == BackendCodex && e.hasFiveHour != nil {
		if *e.hasFiveHour || e.remainingPct == 0 {
			delete(p.weeklyHistory, id)
		} else {
			if p.weeklyHistory == nil {
				p.weeklyHistory = make(map[string]weeklyHistory)
			}
			h := p.weeklyHistory[id]
			if h.owner != e.owner {
				h = weeklyHistory{owner: e.owner}
			}
			h.observe(e.updatedAt, e.remainingPct)
			p.weeklyHistory[id] = h
		}
	}
	if e.fiveHourResetAt.IsZero() && prev.fiveHourResetAt.After(e.updatedAt) {
		e.fiveHourResetAt = prev.fiveHourResetAt
	}
	p.seatHeadroom[key] = e
	if p.alerts != nil && e.remainingPct < usage.LowHeadroomPercent {
		p.queueAlert(authAlert{Pool: provider, Reason: "low_headroom", Action: "rotate"})
	}
}

func (p *Pool) observeCodexStreamHeadroom(cand CodexCandidate, remainingPct int, pinPreferred bool) {
	if p == nil || cand.AuthMode == codex.AuthModeAPIKey {
		return
	}
	p.updateSeatHeadroom(BackendCodex, cand.ID, seatHeadroomEntry{
		owner:        cand.Account.SeatDigest(),
		remainingPct: remainingPct,
	})
	if pinPreferred {
		p.pinPreferredCodex(cand.ID)
	}
}

func (p *Pool) pinPreferredCodex(id string) {
	if p == nil || id == "" {
		return
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	candTier := p.codexStickyTierLocked(id, now)
	if candTier == 0 {
		return
	}
	if p.preferredCodex == "" || candTier > p.codexStickyTierLocked(p.preferredCodex, now) {
		p.preferredCodex = id
	}
}

func (p *Pool) codexStickyTierLocked(id string, now time.Time) int {
	if id == "" {
		return 0
	}
	if p.benchedUntil[id].After(now) {
		return 0
	}
	key := p.cooldownKey(BackendCodex, id)
	if until, ok := p.cooldownUntil[key]; ok && until.After(now) {
		return 0
	}
	if until, ok := p.rateLimitUntil[key]; ok && until.After(now) {
		return 0
	}
	e, ok := p.seatHeadroomEntryLocked(BackendCodex, id, now)
	if !ok && !e.pressure {
		return 1
	}
	if e.retryAt.After(now) || e.quotaBlocked(true) {
		return 0
	}
	return e.codexTier()
}

func (p *Pool) seatHeadroomEntryLocked(provider, id string, now time.Time) (seatHeadroomEntry, bool) {
	key := p.cooldownKey(provider, id)
	e, ok := p.seatHeadroom[key]
	var stale seatHeadroomEntry
	if provider == BackendCodex {
		if h, exists := p.weeklyHistory[id]; exists {
			// Pressure survives the ten-minute TTL without making stale
			// headroom available for authorization or quota reporting.
			h.prune(now)
			if len(h.samples) == 0 {
				delete(p.weeklyHistory, id)
			} else {
				p.weeklyHistory[id] = h
				e.pressure = h.samples[0].remaining-h.samples[len(h.samples)-1].remaining >= 10
				stale = seatHeadroomEntry{owner: h.owner, pressure: e.pressure}
			}
		}
	}
	if !ok {
		return stale, false
	}
	if !e.retryAt.IsZero() {
		if !e.retryAt.After(now) {
			delete(p.seatHeadroom, key)
			return stale, false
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
		return stale, false
	}
	return e, true
}

func (p *Pool) seatHeadroomEntry(provider, id string) (seatHeadroomEntry, bool) {
	if p == nil || strings.TrimSpace(id) == "" {
		return seatHeadroomEntry{}, false
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seatHeadroomEntryLocked(provider, id, now)
}

func (p *Pool) SeatHeadroom(provider, id string) (int, bool) {
	e, ok := p.seatHeadroomEntry(provider, id)
	if !ok {
		return 0, false
	}
	return e.remainingPct, true
}

func (e seatHeadroomEntry) codexTier() int {
	if e.remainingPct <= CodexSessionReservePct || e.pressure {
		return 0
	}
	if e.hasFiveHour != nil && *e.hasFiveHour {
		return 2
	}
	return 1
}

// Rank ready seats from one reading each. Sorting must not take locks or
// observe different scores for the same seat as concurrent requests finish.
type seatRank struct {
	index       int
	active      bool
	sticky      bool
	pressure    bool
	tier, score int
}

func rankSeat(provider string, index int, active, sticky bool, e seatHeadroomEntry, known bool) (seatRank, bool) {
	r := seatRank{index: index, active: active, tier: 1, score: 50}
	if known {
		r.score = e.remainingPct
		if provider == BackendCodex {
			if e.quotaBlocked(true) {
				return r, false
			}
			r.tier = e.codexTier()
		}
	}
	if e.pressure {
		r.pressure, r.tier = true, 0
	}
	if sticky && (provider != BackendCodex || r.tier > 0) {
		r.sticky = true
	}
	return r, true
}

func sortReadySeats(seats []seatRank, background bool) {
	sort.SliceStable(seats, func(i, j int) bool {
		a, b := seats[i], seats[j]
		if a.pressure != b.pressure {
			return !a.pressure
		}
		if background && a.active != b.active {
			return !a.active
		}
		if a.tier != b.tier {
			return a.tier > b.tier
		}
		if a.sticky != b.sticky {
			return a.sticky
		}
		return a.score > b.score
	})
}

// codexIdleSampleInterval spaces usage polls of idle seats: a seat that served
// no request since its last headroom observation cannot have spent quota, and
// resets expire the entry early via retryAt. Kept under seatHeadroomTTL so the
// entry never lapses between samples.
const codexIdleSampleInterval = seatHeadroomTTL - time.Minute

// codexSeatSampleFresh reports whether a healthy, idle seat's headroom is
// recent enough to skip this minute's usage poll.
func (p *Pool) codexSeatSampleFresh(acct codex.StoredAccount, now time.Time) bool {
	if acct.IsAuthInvalid() || p.health.auth(registry.SafeAlias(acct.Name, acct.ID), BackendCodex).State != "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.seatHeadroomEntryLocked(BackendCodex, acct.ID, now)
	if !ok || e.remainingPct < usage.LowHeadroomPercent || e.checkWeeklyReset || now.Sub(e.updatedAt) >= codexIdleSampleInterval {
		return false
	}
	if pacer := p.seatPacers[acct.ID]; pacer != nil && pacer.inFlight > 0 {
		return false
	}
	return p.seatUsedAt[acct.ID].Before(e.updatedAt)
}

// agySeatSampleFresh reports whether a healthy, idle standby Antigravity seat
// has a recent enough headroom observation to skip this minute's usage poll.
// The active seat is always polled because external agy CLI/Desktop sessions
// can spend its quota without passing through the gateway.
func (p *Pool) agySeatSampleFresh(id, alias string, active bool, now time.Time) bool {
	if active || p.health.auth(alias, BackendAgy).State != "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.seatHeadroomEntryLocked(BackendAgy, id, now)
	if !ok || e.remainingPct < usage.LowHeadroomPercent || now.Sub(e.updatedAt) >= codexIdleSampleInterval {
		return false
	}
	return p.seatUsedAt[p.cooldownKey(BackendAgy, id)].Before(e.updatedAt)
}

// SyncSeatHeadroom refreshes cached OAuth headroom across Codex and Antigravity seats.
func (p *Pool) SyncSeatHeadroom(ctx context.Context, codexUsage *codex.UsageClient) {
	if p == nil {
		return
	}
	now := p.now()
	gate, gateStatus := p.CodexOAuthGate()
	quotaReset := gateStatus == codex.OAuthPoolStatusDisabled && gate.IsQuotaResetLock()
	if (gateStatus != codex.OAuthPoolStatusDisabled || quotaReset) && p.CodexStore != nil && codexUsage != nil {
		if p.codexLiveAuthAutoSyncEnabled() {
			p.SyncCodexLiveAuthFromDisk(now)
		}
		data := new(codex.AccountsStore)
		if _, err := p.CodexStore.SyncActiveFromLiveAuth(data, now); err == nil {
			seats := map[string]string{}
			codexRunning := p.CodexRunning != nil && p.CodexRunning()
			for _, acct := range data.Accounts {
				if acct.AuthMode != codex.AuthModeChatGPT {
					continue
				}
				if p.isCodexBenched(acct.ID, now) && (quotaReset || gate.AllowsSeat(acct, now)) {
					if ctx.Err() == nil {
						p.recheckCodexBench(ctx, codexUsage, acct)
					}
					continue
				}
				if !gate.AllowsSeat(acct, now) {
					continue
				}
				seats[acct.ID] = registry.SafeAlias(acct.Name, acct.ID)
				if ctx.Err() != nil {
					continue
				}
				if p.codexSeatSampleFresh(acct, now) {
					continue
				}
				active := data.ActiveAccountID != nil && *data.ActiveAccountID == acct.ID
				p.sampleCodex(ctx, codexUsage, acct, active && codexRunning)
			}
			p.setAlertSeats(BackendCodex, seats)
			if ctx.Err() == nil && p.codexLiveAuthAutoSyncEnabled() {
				_, _ = p.MaybeAutoRotateCodexLiveAuth(p.now())
			}
		}
	}
	if p.health.dir != "" {
		if report, err := p.CreditsSummary(); err == nil {
			p.observeCredits(report)
			p.alertCredits(report)
		}
	}
	if p.AgyStore != nil && p.AgyUsage != nil {
		if reg, err := p.AgyStore.Load(); err == nil {
			seats := map[string]string{}
			for _, acct := range reg.Accounts {
				seats[acct.ID] = registry.SafeAlias(acct.Alias, acct.ID)
				if ctx.Err() != nil {
					continue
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
				if p.agySeatSampleFresh(acct.ID, alias, acct.ID == reg.Active, now) {
					continue
				}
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
			p.setAlertSeats(BackendAgy, seats)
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

var (
	ErrAPIKeyCreditsExhausted = errors.New("all configured OpenAI API key accounts have exhausted their credits")
	ErrModelNotAllowed        = errors.New("no configured relay supports the requested model")
	ErrCodexSeatsBenched      = errors.New("all matching Codex OAuth seats are benched after capacity/rate-limit errors")
)

func (p *Pool) CodexCandidatesWithMode(accountFilter, authPref string) ([]CodexCandidate, error) {
	return p.CodexCandidatesForTier(accountFilter, authPref, TierPrimary)
}

func (p *Pool) CodexCandidatesForTier(accountFilter, authPref, tier string) ([]CodexCandidate, error) {
	return p.CodexCandidatesForRequest(accountFilter, authPref, tier, "")
}

func (p *Pool) CodexCandidatesForRequest(accountFilter, authPref, tier, requestedModel string) ([]CodexCandidate, error) {
	normAuth, err := normalizeAuthPref(authPref)
	if err != nil {
		return nil, err
	}
	return p.codexCandidatesForRequest(accountFilter, normAuth, tier, creditReserveForTier(tier), requestedModel, false)
}

// Native Codex uses subscription-first routing and skips cooling keys.
const nativePoolAuth = "native"

func (p *Pool) codexCandidates(accountFilter, normAuth, tier string) ([]CodexCandidate, error) {
	return p.codexCandidatesForRequest(accountFilter, normAuth, tier, creditReserveForTier(tier), "", normAuth == nativePoolAuth)
}

func (p *Pool) codexCandidatesWithReserve(accountFilter, normAuth, tier string, minReserveUSD float64) ([]CodexCandidate, error) {
	return p.codexCandidatesForRequest(accountFilter, normAuth, tier, minReserveUSD, "", false)
}

func (p *Pool) codexCandidatesForRequest(accountFilter, normAuth, tier string, minReserveUSD float64, requestedModel string, requireResponses bool) ([]CodexCandidate, error) {
	native := normAuth == nativePoolAuth
	var useAPI, useOAuth, useRelay, apiFirst bool
	switch normAuth {
	case "auto", nativePoolAuth:
		// Strict 3-tier order: (1) OAuth seats -> (2) official API credits -> (3) third-party relays.
		useOAuth, useAPI, useRelay = true, true, true
	case "credits_first":
		useAPI, useOAuth, useRelay, apiFirst = true, true, true, true
	case "api_key":
		useAPI, useRelay, apiFirst = true, true, true
	case "relay":
		useRelay = true
	case "oauth":
		useOAuth = true
	}
	if p.CodexStore == nil {
		return nil, errors.New("Codex account store is not configured")
	}
	now := p.now()
	gate, gateStatus := p.CodexOAuthGate()
	oauthDisabled := gateStatus == codex.OAuthPoolStatusDisabled
	if oauthDisabled {
		if normAuth == "oauth" {
			return nil, codex.ErrCodexOAuthDisabled
		}
		useOAuth = false
	}
	data, err := p.CodexStore.LoadSynced(now)
	if err != nil {
		return nil, err
	}
	if len(data.Accounts) == 0 {
		if _, _, addErr := p.CodexStore.AddFromLiveAuth("", now); addErr == nil {
			data, err = p.CodexStore.Load()
			if err != nil {
				return nil, err
			}
		}
	}
	if len(data.Accounts) == 0 {
		return nil, codex.ErrNoAccounts
	}

	var ledger *codex.CreditLedger
	var inFlight map[string]float64
	var ledgerErr error
	var officialAPIAccts []codex.StoredAccount
	var relayAccts []codex.StoredAccount
	oauthAccts := make([]int, 0, len(data.Accounts))
	exhaustedAPICount := 0
	disallowedRelayModel := false
	isolatedOAuth := false
	benchedOAuth := false
	needLedger := true
	conflicts := conflictingCreditRoutes(data.Accounts, now)
	reqDecision := RouteDecision{Tier: tier, RequestedModel: strings.TrimPrefix(strings.TrimSpace(requestedModel), "models/")}
	if d, err := ClassifyRequest(requestedModel, "", ""); err == nil {
		reqDecision = d
		reqDecision.Tier = tier
	}
	for idx, acct := range data.Accounts {
		if !matchesAccountFilter(acct, accountFilter) {
			continue
		}
		if acct.AuthMode == codex.AuthModeAPIKey {
			if acct.SubscriptionExpiresAt != nil && !acct.SubscriptionExpiresAt.After(now) {
				continue
			}
			if acct.AuthData.Key == nil || strings.TrimSpace(*acct.AuthData.Key) == "" {
				continue
			}
			if acct.IsRelay() {
				if !useRelay {
					continue
				}
				if requireResponses && acct.RelayWireAPI() == codex.WireAPIChatCompletions {
					continue
				}
				if strings.TrimSpace(requestedModel) != "" {
					if _, allowed := relayModelFor(reqDecision, requestedModel, acct); !allowed {
						disallowedRelayModel = true
						continue
					}
				}
				if needLedger {
					ledger, inFlight, ledgerErr = p.snapshotCreditState()
					needLedger = false
				}
				entry, _ := ledger.Lookup(acct)
				if entry.Exhausted {
					exhaustedAPICount++
					continue
				}
				if entry.GrantUSD > 0 {
					usable := entry.UsableUSDForAccount(acct, now) - inFlight[acct.ID]
					if usable <= 0 {
						exhaustedAPICount++
						continue
					}
				}
				relayAccts = append(relayAccts, acct)
				continue
			}

			if !useAPI {
				continue
			}
			if needLedger {
				ledger, inFlight, ledgerErr = p.snapshotCreditState()
				needLedger = false
			}
			if ledgerErr != nil || conflicts[acct.ID] || acct.SubscriptionExpiresAt == nil {
				exhaustedAPICount++
				continue
			}
			entry, _ := ledger.Lookup(acct)
			if entry.Exhausted || entry.GrantUSD <= 0 || !entry.OfficialFreeCreditAllowed(acct, now) {
				exhaustedAPICount++
				continue
			}
			usable := entry.UsableUSDForAccount(acct, now) - inFlight[acct.ID]
			if usable <= 0 || usable+1e-9 < minReserveUSD {
				exhaustedAPICount++
				continue
			}
			officialAPIAccts = append(officialAPIAccts, acct)
		} else if useOAuth && acct.AuthMode == codex.AuthModeChatGPT {
			if !gate.AllowsSeat(acct, now) {
				continue
			}
			if p.isCodexBenched(acct.ID, now) {
				benchedOAuth = true
				continue
			}
			if p.health.auth(registry.SafeAlias(acct.Name, acct.ID), BackendCodex).State != "" || acct.IsAuthInvalid() {
				isolatedOAuth = true
				continue
			}
			oauthAccts = append(oauthAccts, idx)
		}
	}
	sortAPIKeyAccountsByExpiry(officialAPIAccts)
	sortAPIKeyAccountsByExpiry(relayAccts)

	p.mu.Lock()
	preferred := p.preferredCodex
	p.mu.Unlock()
	stickyID := preferred
	if preferred == "" && data.ActiveAccountID != nil {
		preferred = *data.ActiveAccountID
	}

	startIdx := 0
	if preferred != "" {
		for i, idx := range oauthAccts {
			if data.Accounts[idx].ID == preferred {
				startIdx = i
				break
			}
		}
	}

	readyAPI := make([]CodexCandidate, 0, len(officialAPIAccts))
	var coolingAPI []CodexCandidate
	for _, acct := range officialAPIAccts {
		cand := buildCodexCandidate(acct, data.ActiveAccountID != nil && *data.ActiveAccountID == acct.ID)
		if p.isCoolingDown(BackendCodex, acct.ID, now) {
			if !native {
				coolingAPI = append(coolingAPI, cand)
			}
		} else {
			readyAPI = append(readyAPI, cand)
		}
	}

	readyRelay := make([]CodexCandidate, 0, len(relayAccts))
	var coolingRelay []CodexCandidate
	for _, acct := range relayAccts {
		cand := buildCodexCandidate(acct, data.ActiveAccountID != nil && *data.ActiveAccountID == acct.ID)
		if p.isCoolingDown(BackendCodex, acct.ID, now) {
			if !native {
				coolingRelay = append(coolingRelay, cand)
			}
		} else {
			readyRelay = append(readyRelay, cand)
		}
	}

	ready := make([]seatRank, 0, len(oauthAccts))
	var rateLimitedOAuth []CodexCandidate
	var coolingOAuth []CodexCandidate
	exhaustedOAuth := false
	for offset := range oauthAccts {
		idx := oauthAccts[(startIdx+offset)%len(oauthAccts)]
		acct := &data.Accounts[idx]
		active := data.ActiveAccountID != nil && *data.ActiveAccountID == acct.ID
		e, known := p.codexHeadroom(*acct)
		rank, eligible := rankSeat(BackendCodex, idx, active, acct.ID == stickyID, e, known)
		if !eligible {
			exhaustedOAuth = true
			continue
		}
		if p.isCodexTransientRateLimited(acct.ID, now) {
			rateLimitedOAuth = append(rateLimitedOAuth, buildCodexCandidate(*acct, active))
		} else if p.isCoolingDown(BackendCodex, acct.ID, now) {
			coolingOAuth = append(coolingOAuth, buildCodexCandidate(*acct, active))
		} else {
			ready = append(ready, rank)
		}
	}
	sortReadySeats(ready, apiFirst || strings.EqualFold(strings.TrimSpace(tier), TierBackground))

	out := make([]CodexCandidate, 0, len(readyAPI)+len(readyRelay)+len(ready)+len(rateLimitedOAuth)+len(coolingAPI)+len(coolingRelay)+len(coolingOAuth))
	appendReadyOAuth := func() {
		for _, rank := range ready {
			out = append(out, buildCodexCandidate(data.Accounts[rank.index], rank.active))
		}
	}
	if !apiFirst {
		appendReadyOAuth()
		out = append(out, readyAPI...)
		out = append(out, readyRelay...)
		out = append(out, rateLimitedOAuth...)
		out = append(out, coolingOAuth...)
		out = append(out, coolingAPI...)
		out = append(out, coolingRelay...)
	} else {
		out = append(out, readyAPI...)
		appendReadyOAuth()
		out = append(out, readyRelay...)
		out = append(out, coolingAPI...)
		out = append(out, rateLimitedOAuth...)
		out = append(out, coolingOAuth...)
		out = append(out, coolingRelay...)
	}
	if len(out) == 0 {
		if oauthDisabled && !disallowedRelayModel && exhaustedAPICount == 0 {
			return nil, codex.ErrCodexOAuthDisabled
		}
		if disallowedRelayModel {
			return nil, fmt.Errorf("%w: %s", ErrModelNotAllowed, strings.TrimSpace(requestedModel))
		}
		if benchedOAuth {
			return nil, ErrCodexSeatsBenched
		}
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
	return p.OpenAIAPIKeyCandidatesWithReserve(accountFilter, creditReservePlatformUSD)
}

func (p *Pool) OpenAIAPIKeyCandidatesWithReserve(accountFilter string, minReserveUSD float64) ([]CodexCandidate, error) {
	return p.codexCandidatesWithReserve(accountFilter, "api_key", TierPrimary, minReserveUSD)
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
	if gate, gateStatus := p.CodexOAuthGate(); gateStatus == codex.OAuthPoolStatusDisabled || !gate.AllowsSeat(cand.Account, p.now()) {
		return codex.ErrCodexOAuthDisabled
	}
	lock, _ := p.codexRefreshLocks.LoadOrStore(cand.ID, new(sync.Mutex))
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	alias := registry.SafeAlias(cand.Account.Name, cand.ID)
	if p.health.auth(alias, BackendCodex).State != "" || cand.Account.IsAuthInvalid() {
		return errors.New("OAuth seat is isolated")
	}
	defer func() {
		if result != nil {
			source := "gateway_token"
			if force {
				source = "gateway_token_after_401"
			}
			p.observeCodexSeat(cand.Account, result, false, source)
		}
	}()
	now := p.now()
	if !force && !codex.NeedsRefresh(cand.Account.AuthData.IDToken, cand.AccessToken, now) {
		return nil
	}
	if p.CodexStore != nil {
		refreshed, err := p.CodexStore.RefreshAccount(ctx, codex.RefreshAccountOptions{
			AccountID:        cand.ID,
			ExpectedSeat:     &cand.Account,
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
		if refreshed.IsAuthInvalid() {
			return codex.ErrRefreshRejected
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

	ready := make([]seatRank, 0, len(all))
	var cooling []AgyCandidate
	for idx, cand := range all {
		if p.health.auth(cand.Alias, BackendAgy).State != "" {
			continue
		}
		if p.isCoolingDown(BackendAgy, cand.ID, now) {
			cooling = append(cooling, cand)
		} else {
			e, known := p.seatHeadroomEntry(BackendAgy, cand.ID)
			rank, _ := rankSeat(BackendAgy, idx, cand.Active, false, e, known)
			ready = append(ready, rank)
		}
	}
	sortReadySeats(ready, strings.EqualFold(strings.TrimSpace(tier), TierBackground))
	out := make([]AgyCandidate, 0, len(ready)+len(cooling))
	for _, rank := range ready {
		out = append(out, all[rank.index])
	}
	return append(out, cooling...), nil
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
	if cand.Alias == "" {
		defer func() {
			if result != nil {
				p.alertAuth(BackendAgy, "active", 0, result)
			}
		}()
	} else {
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
	ledger, _, ledgerErr := p.snapshotCreditState()
	now := p.now()
	conflicts := conflictingCreditRoutes(data.Accounts, now)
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
		if !acct.IsRelay() {
			if ledgerErr != nil || acct.SubscriptionExpiresAt == nil || conflicts[acct.ID] {
				continue
			}
			entry, _ := ledger.Lookup(acct)
			if entry.Exhausted || entry.GrantUSD <= 0 || !entry.OfficialFreeCreditAllowed(acct, now) {
				continue
			}
		}
		if matchesAccountFilter(acct, filter) {
			return true
		}
	}
	return false
}

func shouldFailoverStatus(status int, errMsg string) bool {
	if status == 0 || status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests || status >= 500 || isQuotaHardExhausted(errMsg) {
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
		strings.Contains(lower, "exceeded your current quota") ||
		strings.Contains(lower, "quota exceeded")
}

func isUnsupportedModelError(status int, errMsg string) bool {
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
