// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"maps"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

type sharedCreditLedger struct {
	mu       sync.Mutex
	inFlight map[string]float64
}

var (
	sharedCreditLedgersMu sync.Mutex
	sharedCreditLedgers   = make(map[string]*sharedCreditLedger)
)

func sharedCreditLedgerFor(store *codex.Store) *sharedCreditLedger {
	if store == nil {
		return nil
	}
	key := filepath.Clean(store.CreditLedgerPath())
	if key == "" || key == "." {
		return nil
	}
	sharedCreditLedgersMu.Lock()
	defer sharedCreditLedgersMu.Unlock()
	st := sharedCreditLedgers[key]
	if st == nil {
		st = &sharedCreditLedger{inFlight: make(map[string]float64)}
		sharedCreditLedgers[key] = st
	}
	return st
}

func (p *Pool) lockCredit() func() {
	p.creditMu.Lock()
	shared := sharedCreditLedgerFor(p.CodexStore)
	if shared != nil {
		shared.mu.Lock()
		return func() {
			shared.mu.Unlock()
			p.creditMu.Unlock()
		}
	}
	return func() {
		p.creditMu.Unlock()
	}
}

func (p *Pool) inFlightMapLocked() map[string]float64 {
	if shared := sharedCreditLedgerFor(p.CodexStore); shared != nil {
		return shared.inFlight
	}
	if p.inFlightCredit == nil {
		p.inFlightCredit = make(map[string]float64)
	}
	return p.inFlightCredit
}

func (p *Pool) syncPoolInFlightLocked(id string, m map[string]float64) {
	if p.inFlightCredit == nil {
		p.inFlightCredit = make(map[string]float64)
	}
	if v, ok := m[id]; ok && v > 1e-9 {
		p.inFlightCredit[id] = v
	} else {
		delete(p.inFlightCredit, id)
	}
}

func (p *Pool) addInFlightLocked(id string, delta float64) {
	if delta <= 0 {
		return
	}
	m := p.inFlightMapLocked()
	m[id] += delta
	p.syncPoolInFlightLocked(id, m)
}

func (p *Pool) subInFlightLocked(id string, delta float64) {
	if delta <= 0 {
		return
	}
	m := p.inFlightMapLocked()
	rem := m[id] - delta
	if rem <= 1e-9 {
		delete(m, id)
	} else {
		m[id] = rem
	}
	p.syncPoolInFlightLocked(id, m)
}

const (
	// Per-request in-flight budget reservations (USD) held atomically while an
	// API-key request is active, then reconciled against actual metered usage.
	creditReservePrimaryUSD    = 0.50
	creditReserveBackgroundUSD = 0.15
	creditReserveImageUSD      = 0.25
	creditReservePlatformUSD   = 0.05
	creditReserveJobUSD        = 2.00
)

func creditReserveForTier(tier string) float64 {
	if strings.EqualFold(strings.TrimSpace(tier), TierBackground) {
		return creditReserveBackgroundUSD
	}
	return creditReservePrimaryUSD
}

func creditReserveForModel(model, tier string) float64 {
	m := strings.ToLower(strings.TrimSpace(model))
	if strings.Contains(m, "mini") || strings.Contains(m, "nano") || strings.EqualFold(strings.TrimSpace(tier), TierBackground) {
		return creditReserveBackgroundUSD
	}
	return creditReservePrimaryUSD
}

const (
	// Conservative server-side context reserve when a request references
	// opaque upstream conversation history (previous_response_id or
	// conversation) whose token count is not visible on the wire.
	opaqueHistoryReserveTokens = 1_000_000
	// Minimum feasible output headroom (USD) reserved on uncapped API-key
	// requests when input cost alone approaches or exceeds the base reserve.
	creditMinOutputRoomUSD = 0.25
)

func countDenseTextTokens(s string) int {
	tokens := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') {
				start := i
				isLower := b >= 'a' && b <= 'z'
				i++
				for i < len(s) {
					c := s[i]
					if isLower && c >= 'a' && c <= 'z' {
						i++
						continue
					}
					if !isLower && c >= 'A' && c <= 'Z' {
						i++
						continue
					}
					break
				}
				runLen := i - start
				tokens += max(1, (runLen+3)/4)
			} else if b >= '0' && b <= '9' {
				start := i
				for i < len(s) && s[i] >= '0' && s[i] <= '9' {
					i++
				}
				runLen := i - start
				tokens += max(1, (runLen+2)/3)
			} else if b == ' ' || b == '\t' || b == '\n' || b == '\r' {
				start := i
				for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
					i++
				}
				if runLen := i - start; runLen >= 4 {
					tokens += runLen / 4
				}
			} else {
				tokens++
				i++
			}
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		if size < 1 {
			size = 1
		}
		tokens += 2
		i += size
	}
	return tokens
}

func accumulateDenseInputTokens(v any) (tokens int, contentBytes int) {
	switch x := v.(type) {
	case string:
		return countDenseTextTokens(x), len(x)
	case []any:
		for _, elem := range x {
			t, b := accumulateDenseInputTokens(elem)
			tokens += t
			contentBytes += b
		}
	case map[string]any:
		for k, val := range x {
			kt := countDenseTextTokens(k)
			vt, vb := accumulateDenseInputTokens(val)
			tokens += kt + vt
			contentBytes += len(k) + vb
		}
	}
	return tokens, contentBytes
}

// nonBillableControlKeys lists small request-control fields whose keys/values
// are configuration metadata rather than billable prompt/tool content. Every
// other top-level field (input, messages, instructions, prompt, system, tools,
// functions, tool_choice, text, response_format, etc.) is walked conservatively.
var nonBillableControlKeys = map[string]bool{
	"model":                 true,
	"reasoning":             true,
	"reasoning_effort":      true,
	"service_tier":          true,
	"stream":                true,
	"stream_options":        true,
	"store":                 true,
	"max_output_tokens":     true,
	"max_completion_tokens": true,
	"max_tokens":            true,
	"temperature":           true,
	"top_p":                 true,
	"top_logprobs":          true,
	"logprobs":              true,
	"n":                     true,
	"seed":                  true,
	"user":                  true,
	"prompt_cache_key":      true,
	"previous_response_id":  true,
	"conversation":          true,
	"metadata":              true,
	"client_metadata":       true,
	"parallel_tool_calls":   true,
	"include":               true,
	"truncation":            true,
	"background":            true,
	"presence_penalty":      true,
	"frequency_penalty":     true,
	"modalities":            true,
	"type":                  true,
	"event_id":              true,
}

func estimateRequestInputTokens(rawBody []byte) (int, bool) {
	byBytes := (len(rawBody) + 2) / 3
	if len(rawBody) == 0 {
		return 0, false
	}
	var fields map[string]any
	if json.Unmarshal(rawBody, &fields) != nil || fields == nil {
		return byBytes, false
	}
	hasOpaqueHistory := false
	if prev, ok := fields["previous_response_id"].(string); ok && strings.TrimSpace(prev) != "" {
		hasOpaqueHistory = true
	}
	if conv, ok := fields["conversation"]; ok && conv != nil {
		switch c := conv.(type) {
		case string:
			if strings.TrimSpace(c) != "" {
				hasOpaqueHistory = true
			}
		case map[string]any:
			if len(c) > 0 {
				hasOpaqueHistory = true
			}
		}
	}
	denseTokens := 0
	contentBytes := 0
	for key, val := range fields {
		if nonBillableControlKeys[key] {
			continue
		}
		t, b := accumulateDenseInputTokens(val)
		denseTokens += t
		contentBytes += b
	}
	est := byBytes
	if contentBytes > 0 {
		overheadBytes := max(0, len(rawBody)-contentBytes)
		denseTotal := denseTokens + (overheadBytes+2)/3
		if denseTotal > est {
			est = denseTotal
		}
	}
	return est, hasOpaqueHistory
}

// creditReserveForRequest scales the atomic in-flight reservation to cover the
// worst-case uncached token spend implied by input payload size, dense text,
// opaque server-side conversation history, and explicit output token caps so
// large requests cannot cross the safety floor.
func creditReserveForRequest(model, tier string, rawBody []byte) float64 {
	base := creditReserveForModel(model, tier)
	if len(rawBody) == 0 {
		return base
	}
	var req struct {
		MaxOutputTokens     int `json:"max_output_tokens"`
		MaxCompletionTokens int `json:"max_completion_tokens"`
		MaxTokens           int `json:"max_tokens"`
		N                   int `json:"n"`
	}
	_ = json.Unmarshal(rawBody, &req)
	n := req.N
	if n < 1 {
		n = 1
	}
	maxOut := max(req.MaxOutputTokens, max(req.MaxCompletionTokens, req.MaxTokens))
	if maxOut < 0 {
		maxOut = 0
	}
	estInput, hasOpaqueHistory := estimateRequestInputTokens(rawBody)
	if hasOpaqueHistory {
		estInput += opaqueHistoryReserveTokens
	}
	floor := base * float64(n)
	if maxOut > 0 {
		estCost := codex.EstimateTokenCostUSD(model, estInput, 0, maxOut*n, false)
		if estCost > floor {
			return estCost
		}
		return floor
	}
	inCost := codex.EstimateTokenCostUSD(model, estInput, 0, 0, false)
	minOutRoom := math.Min(base, creditMinOutputRoomUSD) * float64(n)
	need := inCost + minOutRoom
	if need > floor {
		return need
	}
	return floor
}

// boundAPIKeyOutputTokens injects or clamps max_output_tokens on official
// OpenAI API-key requests so an uncapped turn cannot exceed its reserved
// budget and cross the zero-overage safety floor.
func boundAPIKeyOutputTokens(rawBody []byte, model string, budgetUSD float64) ([]byte, bool) {
	if len(rawBody) == 0 || budgetUSD <= 0 {
		return rawBody, true
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(rawBody, &fields) != nil || fields == nil {
		return rawBody, true
	}
	estInput, hasOpaqueHistory := estimateRequestInputTokens(rawBody)
	if hasOpaqueHistory {
		estInput += opaqueHistoryReserveTokens
	}
	inCost := codex.EstimateTokenCostUSD(model, estInput, 0, 0, false)
	outRatePer1M := codex.EstimateTokenCostUSD(model, estInput, 0, 1_000_000, false) - inCost
	if outRatePer1M <= 0 {
		return rawBody, true
	}
	availOutUSD := budgetUSD - inCost
	if availOutUSD <= 0 {
		return nil, false
	}
	maxAffordable := int(math.Floor((availOutUSD / outRatePer1M) * 1_000_000))
	if maxAffordable < 1 {
		return nil, false
	}
	var curMax int
	if raw, ok := fields["max_output_tokens"]; ok {
		_ = json.Unmarshal(raw, &curMax)
	}
	if curMax > 0 && curMax <= maxAffordable {
		return rawBody, true
	}
	fields["max_output_tokens"], _ = json.Marshal(maxAffordable)
	out, err := json.Marshal(fields)
	if err != nil {
		return rawBody, true
	}
	return out, true
}

type creditReservation struct {
	pool        *Pool
	acct        codex.StoredAccount
	reservedUSD float64
	released    bool
}

func (r *creditReservation) Complete(delta codex.CreditCallDelta) {
	if r == nil || r.pool == nil {
		return
	}
	unlock := r.pool.lockCredit()
	defer unlock()
	if r.released {
		return
	}
	if r.pool.CodexStore != nil && r.acct.AuthMode == codex.AuthModeAPIKey {
		if err := r.pool.CodexStore.RecordCreditCall(r.acct, delta, r.pool.now()); err != nil {
			// Ledger write failed: keep the reservation quarantined in-flight so
			// another turn cannot spend against the unrecorded headroom.
			r.released = true
			if delta.CostUSD > r.reservedUSD {
				r.pool.addInFlightLocked(r.acct.ID, delta.CostUSD-r.reservedUSD)
			}
			return
		}
	}
	r.releaseLocked()
}

// CompleteUnreconciled records conservative observed spend for a turn that
// delivered output but ended without upstream usage accounting, and quarantines
// any remaining reserved headroom until calibrated/reconciled.
func (r *creditReservation) CompleteUnreconciled(delta codex.CreditCallDelta) {
	if r == nil || r.pool == nil {
		return
	}
	unlock := r.pool.lockCredit()
	defer unlock()
	if r.released {
		return
	}
	if r.pool.CodexStore != nil && r.acct.AuthMode == codex.AuthModeAPIKey {
		if err := r.pool.CodexStore.RecordCreditCall(r.acct, delta, r.pool.now()); err != nil {
			r.released = true
			if delta.CostUSD > r.reservedUSD {
				r.pool.addInFlightLocked(r.acct.ID, delta.CostUSD-r.reservedUSD)
			}
			return
		}
	}
	r.released = true
	if r.reservedUSD > 0 {
		releaseAmt := math.Min(r.reservedUSD, math.Max(0, delta.CostUSD))
		if releaseAmt > 0 {
			r.pool.subInFlightLocked(r.acct.ID, releaseAmt)
		}
	}
}

func (r *creditReservation) Release() {
	if r == nil || r.pool == nil {
		return
	}
	unlock := r.pool.lockCredit()
	defer unlock()
	r.releaseLocked()
}

func (r *creditReservation) releaseLocked() {
	if r.released {
		return
	}
	r.released = true
	if r.reservedUSD <= 0 {
		return
	}
	r.pool.subInFlightLocked(r.acct.ID, r.reservedUSD)
}

type AccountCreditStatus struct {
	ID                    string     `json:"id"`
	Alias                 string     `json:"alias"`
	Email                 string     `json:"email,omitempty"`
	IsRelay               bool       `json:"is_relay,omitempty"`
	BaseURL               string     `json:"base_url,omitempty"`
	WireAPI               string     `json:"wire_api,omitempty"`
	Models                []string   `json:"models,omitempty"`
	GrantUSD              float64    `json:"grant_usd"`
	BaselineUsedUSD       float64    `json:"baseline_used_usd"`
	MeteredUSD            float64    `json:"metered_usd"`
	UsedUSD               float64    `json:"used_usd"`
	RemainingUSD          float64    `json:"remaining_usd"`
	SafetyFloorUSD        float64    `json:"safety_floor_usd"`
	InFlightUSD           float64    `json:"in_flight_usd,omitempty"`
	UsableUSD             float64    `json:"usable_usd"`
	AtSafetyFloor         bool       `json:"at_safety_floor,omitempty"`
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
	CardOnFile            bool       `json:"card_on_file,omitempty"`
	NoCardVerified        bool       `json:"no_card_verified,omitempty"`
	NoCardVerifiedAt      *time.Time `json:"no_card_verified_at,omitempty"`
	FreeCreditAllowed     bool       `json:"free_credit_allowed,omitempty"`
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
	rawUsableUSD    float64
}

func (s AccountCreditStatus) depleted() bool {
	grant, rem := s.rawGrantUSD, s.rawRemainingUSD
	if grant == 0 {
		grant, rem = s.GrantUSD, s.RemainingUSD
	}
	return s.Exhausted || (grant > 0 && rem <= 0)
}

func (s AccountCreditStatus) spendable(minReserveUSD float64) bool {
	if !s.hasKey || s.Expired || s.CoolingDown || s.depleted() || s.AtSafetyFloor {
		return false
	}
	if s.rawGrantUSD <= 0 {
		return s.IsRelay
	}
	if s.IsRelay {
		return s.rawUsableUSD > 0
	}
	if !s.FreeCreditAllowed {
		return false
	}
	return s.ExpiresAt != nil && s.rawUsableUSD > 0 && s.rawUsableUSD+1e-9 >= minReserveUSD
}

type CreditsReport struct {
	Accounts               []AccountCreditStatus `json:"accounts"`
	SafetyFloorUSD         float64               `json:"safety_floor_usd"`
	TotalGrantUSD          float64               `json:"total_grant_usd"`
	TotalUsedUSD           float64               `json:"total_used_usd"`
	TotalRemainingUSD      float64               `json:"total_remaining_usd"`
	TotalUsableUSD         float64               `json:"total_usable_usd"`
	TotalInFlightUSD       float64               `json:"total_in_flight_usd,omitempty"`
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

func (p *Pool) snapshotCreditState() (*codex.CreditLedger, map[string]float64, error) {
	unlock := p.lockCredit()
	defer unlock()
	ledger, err := p.CodexStore.LoadCreditLedger()
	if err != nil {
		return nil, nil, err
	}
	return ledger, maps.Clone(p.inFlightMapLocked()), nil
}

func (p *Pool) RecordAPIKeyUsage(acct codex.StoredAccount, delta codex.CreditCallDelta) {
	if p == nil || p.CodexStore == nil || acct.AuthMode != codex.AuthModeAPIKey {
		return
	}
	unlock := p.lockCredit()
	defer unlock()
	_ = p.CodexStore.RecordCreditCall(acct, delta, p.now())
}

func (p *Pool) MarkAPIKeyExhausted(acct codex.StoredAccount) {
	if p == nil || p.CodexStore == nil || acct.AuthMode != codex.AuthModeAPIKey {
		return
	}
	unlock := p.lockCredit()
	defer unlock()
	_ = p.CodexStore.MarkCreditExhausted(acct, p.now())
}

func (p *Pool) creditBudgetBlockedLocked(acct codex.StoredAccount, native bool, reserveUSD float64, includeInFlight bool, now time.Time) (bool, codex.CreditEntry) {
	if acct.SubscriptionExpiresAt != nil && !acct.SubscriptionExpiresAt.After(now) {
		return true, codex.CreditEntry{}
	}
	if native && p.isCoolingDown(BackendCodex, acct.ID, now) {
		return true, codex.CreditEntry{}
	}
	if p.CodexStore == nil {
		return !acct.IsRelay(), codex.CreditEntry{}
	}
	if !acct.IsRelay() {
		expectedIdentity := acct.NoCardProofIdentity()
		if expectedIdentity == "" {
			return true, codex.CreditEntry{}
		}
		data, err := p.CodexStore.Load()
		if err != nil {
			return true, codex.CreditEntry{}
		}
		live := data.ByID(acct.ID)
		if live == nil || live.AuthMode != codex.AuthModeAPIKey || live.IsRelay() {
			return true, codex.CreditEntry{}
		}
		if live.NoCardProofIdentity() != expectedIdentity {
			return true, codex.CreditEntry{}
		}
		acct = *live
		if acct.SubscriptionExpiresAt == nil || !acct.SubscriptionExpiresAt.After(now) {
			return true, codex.CreditEntry{}
		}
		if conflictingCreditRoutes(data.Accounts, now)[acct.ID] {
			return true, codex.CreditEntry{}
		}
	} else {
		if data, err := p.CodexStore.Load(); err == nil {
			if live := data.ByID(acct.ID); live != nil && !live.IsRelay() {
				return true, codex.CreditEntry{}
			}
		}
	}
	ledger, err := p.CodexStore.LoadCreditLedger()
	if err != nil {
		return true, codex.CreditEntry{}
	}
	entry, _ := ledger.Lookup(acct)
	if entry.Exhausted || (!acct.IsRelay() && (acct.SubscriptionExpiresAt == nil || !entry.OfficialFreeCreditAllowed(acct, now))) {
		return true, entry
	}
	if entry.GrantUSD <= 0 {
		if acct.IsRelay() {
			return false, entry
		}
		return true, entry
	}
	usable := entry.UsableUSDForAccount(acct, now)
	if includeInFlight {
		usable -= p.inFlightMapLocked()[acct.ID]
	}
	if acct.IsRelay() {
		if usable <= 0 {
			return true, entry
		}
		return false, entry
	}
	if usable <= 0 || usable+1e-9 < reserveUSD {
		return true, entry
	}
	return false, entry
}

func (p *Pool) codexCreditBlocked(acct codex.StoredAccount, native bool, reserveUSD float64) bool {
	if p == nil || acct.AuthMode != codex.AuthModeAPIKey {
		return false
	}
	unlock := p.lockCredit()
	defer unlock()
	blocked, _ := p.creditBudgetBlockedLocked(acct, native, reserveUSD, true, p.now())
	return blocked
}

func (p *Pool) codexCreditBlockedIgnoringInFlight(acct codex.StoredAccount, native bool, reserveUSD float64) bool {
	if p == nil || acct.AuthMode != codex.AuthModeAPIKey {
		return false
	}
	unlock := p.lockCredit()
	defer unlock()
	blocked, _ := p.creditBudgetBlockedLocked(acct, native, reserveUSD, false, p.now())
	return blocked
}

// reserveAPIKeyCredit atomically verifies that an API-key org is above its
// zero-overage safety floor after accounting for all active in-flight spend,
// and reserves reserveUSD until Complete or Release is called.
func (p *Pool) reserveAPIKeyCredit(acct codex.StoredAccount, reserveUSD float64, native bool) (*creditReservation, bool) {
	if p == nil || acct.AuthMode != codex.AuthModeAPIKey {
		return nil, true
	}
	unlock := p.lockCredit()
	defer unlock()
	blocked, entry := p.creditBudgetBlockedLocked(acct, native, reserveUSD, true, p.now())
	if blocked {
		return nil, false
	}
	res := &creditReservation{pool: p, acct: acct}
	if entry.GrantUSD > 0 && reserveUSD > 0 {
		actualReserve := reserveUSD
		if acct.IsRelay() {
			usable := entry.UsableUSDForAccount(acct, p.now()) - p.inFlightMapLocked()[acct.ID]
			if usable < actualReserve {
				actualReserve = math.Max(0, usable)
			}
		}
		if actualReserve > 0 {
			p.addInFlightLocked(acct.ID, actualReserve)
			res.reservedUSD = actualReserve
		}
	}
	return res, true
}

func (p *Pool) CreditsSummary() (*CreditsReport, error) {
	now := p.now()
	if p == nil || p.CodexStore == nil {
		return &CreditsReport{Accounts: []AccountCreditStatus{}, SafetyFloorUSD: codex.CreditSafetyFloorUSD, UpdatedAt: now.UTC()}, nil
	}
	data, err := p.CodexStore.Load()
	if err != nil {
		return nil, err
	}
	ledger, inFlight, err := p.snapshotCreditState()
	if err != nil {
		return nil, err
	}

	return p.creditForecast(data.Accounts, ledger, inFlight, now), nil
}

// conflictingCreditRoutes quarantines non-expired official API-key accounts
// that share an OpenAI organization ID or API key, because separate ledger
// rows for one billing org cannot enforce an independent safety floor.
func conflictingCreditRoutes(accounts []codex.StoredAccount, now time.Time) map[string]bool {
	return codex.ConflictingOfficialAPIKeyIDs(accounts, now)
}

func (p *Pool) creditForecast(accounts []codex.StoredAccount, ledger *codex.CreditLedger, inFlight map[string]float64, now time.Time) *CreditsReport {
	var officialAccts []codex.StoredAccount
	var relayAccts []codex.StoredAccount
	conflicts := conflictingCreditRoutes(accounts, now)
	for _, acct := range accounts {
		if acct.AuthMode != codex.AuthModeAPIKey || conflicts[acct.ID] {
			continue
		}
		if acct.IsRelay() {
			relayAccts = append(relayAccts, acct)
		} else {
			officialAccts = append(officialAccts, acct)
		}
	}
	sortAPIKeyAccountsByExpiry(officialAccts)
	sortAPIKeyAccountsByExpiry(relayAccts)
	apiAccts := make([]codex.StoredAccount, 0, len(officialAccts)+len(relayAccts))
	apiAccts = append(apiAccts, officialAccts...)
	apiAccts = append(apiAccts, relayAccts...)

	out := &CreditsReport{
		Accounts:       make([]AccountCreditStatus, 0, len(apiAccts)),
		SafetyFloorUSD: codex.CreditSafetyFloorUSD,
		UpdatedAt:      now.UTC(),
	}
	var rawTotalBurn float64
	var rawTotalUsable float64
	var rawTotalInFlight float64
	var officialFloorCount int
	var maxOfficialFloor float64
	for _, acct := range apiAccts {
		entry, ok := ledger.Lookup(acct)
		expired := acct.SubscriptionExpiresAt != nil && !acct.SubscriptionExpiresAt.After(now)
		used := entry.UsedUSD()
		rem := entry.RemainingUSD(now, acct.SubscriptionExpiresAt)
		floor := entry.EffectiveSafetyFloorUSD(acct)
		if !acct.IsRelay() && !expired && entry.GrantUSD > 0 {
			if officialFloorCount == 0 || floor > maxOfficialFloor {
				maxOfficialFloor = floor
			}
			officialFloorCount++
		}
		reserved := inFlight[acct.ID]
		freeAllowed := entry.OfficialFreeCreditAllowed(acct, now)
		usableNoInFlight := entry.UsableUSDForAccount(acct, now)
		rawUsable := usableNoInFlight - reserved
		if rawUsable < 0 || (!acct.IsRelay() && (!freeAllowed || acct.SubscriptionExpiresAt == nil || acct.AuthData.Key == nil || strings.TrimSpace(*acct.AuthData.Key) == "")) {
			rawUsable = 0
		}
		atFloor := !expired && !entry.Exhausted && entry.GrantUSD > 0 && rem > 0 && usableNoInFlight <= 0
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

		var wireAPI string
		var models []string
		if acct.IsRelay() {
			wireAPI = acct.RelayWireAPI()
			models = acct.AuthData.Models
		}
		proofMatches := entry.NoCardVerified && entry.NoCardProofMatches(acct)
		var verifiedAt *time.Time
		if proofMatches {
			verifiedAt = entry.NoCardVerifiedAt
		}
		st := AccountCreditStatus{
			ID:                acct.ID,
			Alias:             acct.Name,
			Email:             acct.EmailString(),
			IsRelay:           acct.IsRelay(),
			BaseURL:           acct.RelayBaseURL(),
			WireAPI:           wireAPI,
			Models:            models,
			GrantUSD:          roundCents(entry.GrantUSD),
			BaselineUsedUSD:   roundMicroUSD(entry.BaselineUsedUSD),
			MeteredUSD:        roundMicroUSD(entry.MeteredUSD),
			UsedUSD:           roundCents(used),
			RemainingUSD:      roundCents(rem),
			SafetyFloorUSD:    roundCents(floor),
			InFlightUSD:       roundCents(reserved),
			UsableUSD:         roundCents(rawUsable),
			AtSafetyFloor:     atFloor,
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
			CardOnFile:        entry.CardOnFile,
			NoCardVerified:    proofMatches,
			NoCardVerifiedAt:  verifiedAt,
			FreeCreditAllowed: freeAllowed,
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
			rawUsableUSD:      rawUsable,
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
		case !acct.IsRelay() && entry.CardOnFile:
			if acct.SubscriptionExpiresAt != nil {
				d := roundTenths(math.Max(0, acct.SubscriptionExpiresAt.Sub(now).Hours()/24.0))
				st.DaysUntilExpiry = &d
			}
			st.ForecastStatus = "card_on_file"
		case !acct.IsRelay() && !freeAllowed:
			if acct.SubscriptionExpiresAt != nil {
				d := roundTenths(math.Max(0, acct.SubscriptionExpiresAt.Sub(now).Hours()/24.0))
				st.DaysUntilExpiry = &d
			}
			st.ForecastStatus = "unverified_billing"
		case atFloor:
			if acct.SubscriptionExpiresAt != nil {
				d := roundTenths(math.Max(0, acct.SubscriptionExpiresAt.Sub(now).Hours()/24.0))
				st.DaysUntilExpiry = &d
			}
			st.ForecastStatus = "safety_floor"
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
			rawTotalUsable += rawUsable
			rawTotalInFlight += reserved
			rawTotalBurn += rawBurn
		} else {
			rawTotalBurn += ledger.Trailing24hBurnRateUSDPerDay(acct, now)
		}
		out.TotalUsedUSD += used
		if st.spendable(creditReservePlatformUSD) {
			out.ActivePoolAccounts++
		}
	}
	out.TotalGrantUSD = roundCents(out.TotalGrantUSD)
	if officialFloorCount > 0 {
		out.SafetyFloorUSD = roundCents(maxOfficialFloor)
	}
	out.TotalUsedUSD = roundCents(out.TotalUsedUSD)
	out.TotalRemainingUSD = roundCents(out.TotalRemainingUSD)
	out.TotalUsableUSD = roundCents(rawTotalUsable)
	out.TotalInFlightUSD = roundCents(rawTotalInFlight)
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
		budget := burnPerHour * availHours
		if burnPerHour > 0 && budget >= st.rawRemainingUSD {
			availHours -= st.rawRemainingUSD / burnPerHour
		} else {
			unspent += st.rawRemainingUSD - budget
			availHours = 0
		}
	}
	out.RequiredBurnUSDPerDay = roundCents(maxReqPerDay)
	out.ProjectedUnspentUSD = roundCents(math.Max(0, unspent))
	return out
}
