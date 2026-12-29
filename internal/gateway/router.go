// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const (
	TierPrimary    = "primary"
	TierBackground = "background"

	HeaderTier    = "X-Quotaswitch-Tier"
	HeaderTask    = "X-Quotaswitch-Task"
	HeaderAuth    = "X-Quotaswitch-Auth"
	HeaderAccount = "X-Quotaswitch-Account"
	HeaderModel   = "X-Quotaswitch-Model"

	ModelProfileAuto       = "quotaswitch/auto"
	ModelProfilePrimary    = "quotaswitch/primary"
	ModelProfileBackground = "quotaswitch/background"

	DefaultCodexModel = "gpt-6.3-astra"
	CreditFallback    = "api_credit_fallback"

	DefaultAPIKeyPrimaryModel    = "gpt-5.4"
	DefaultAPIKeyBackgroundModel = "gpt-5.4-mini"
	DefaultAgyModel              = usage.DefaultModel
	DefaultAgyPrimaryModel       = DefaultAgyModel + "-high"
	DefaultAgyFlashModel         = "gemini-3.8-flash-low"
)

var ErrInvalidRoutingTier = errors.New("invalid X-Quotaswitch-Tier value")

type RouteDecision struct {
	Tier           string
	Explicit       bool
	ProfileModel   bool
	RequestedModel string
}

// ClassifyRequest resolves the routing tier ("primary" or "background") from
// X-Quotaswitch-Tier, X-Quotaswitch-Task, router profile aliases, and model family.
func ClassifyRequest(model, tierHeader, taskHeader string) (RouteDecision, error) {
	cleanedModel := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	lowerModel := strings.ToLower(cleanedModel)

	d := RouteDecision{
		Tier:           TierPrimary,
		RequestedModel: cleanedModel,
	}

	switch strings.ToLower(strings.TrimSpace(tierHeader)) {
	case "", "auto":
	case "primary", "interactive", "foreground", "pro", "opus", "neon", "carbon":
		d.Tier = TierPrimary
		d.Explicit = true
	case "background", "subagent", "batch", "cheap", "economy", "flash", "mini", "fast", "autopilot", "promo":
		d.Tier = TierBackground
		d.Explicit = true
	default:
		return RouteDecision{}, fmt.Errorf("%w %q (expected primary, background, subagent, batch, cheap, or auto)", ErrInvalidRoutingTier, strings.TrimSpace(tierHeader))
	}

	if !d.Explicit {
		switch strings.ToLower(strings.TrimSpace(taskHeader)) {
		case "":
		case "background", "subagent", "batch", "cheap", "economy", "summarize", "summary",
			"classify", "classification", "extract", "extraction", "triage", "lint",
			"test", "ci", "cron", "autopilot", "worker", "eval", "index":
			d.Tier = TierBackground
			d.Explicit = true
		case "primary", "interactive", "foreground", "architect", "architecture",
			"design", "review", "audit", "chat", "code", "plan", "debug":
			d.Tier = TierPrimary
			d.Explicit = true
		}
	}

	switch lowerModel {
	case "quotaswitch/background", "qs/background", "quotaswitch/subagent", "qs/subagent",
		"quotaswitch/batch", "qs/batch", "quotaswitch/cheap", "qs/cheap",
		"auto:background", "auto:subagent", "auto:batch", "auto:cheap":
		d.ProfileModel = true
		if !d.Explicit {
			d.Tier = TierBackground
			d.Explicit = true
		}
	case "quotaswitch/primary", "qs/primary", "auto:primary",
		"quotaswitch/auto", "qs/auto", "auto":
		d.ProfileModel = true
	}

	if !d.Explicit && !d.ProfileModel {
		if isCheapOpenAIModel(lowerModel) || isFlashAgyModel(lowerModel) {
			d.Tier = TierBackground
		}
	}
	return d, nil
}

func isCheapOpenAIModel(lower string) bool {
	if isAgyFamilyModel(lower) {
		return false
	}
	return strings.Contains(lower, "-mini") || strings.Contains(lower, "-nano")
}

func isFlashAgyModel(lower string) bool {
	l := strings.ToLower(strings.TrimSpace(lower))
	return strings.HasPrefix(l, "gemini-") && strings.Contains(l, "flash")
}

func isAgyFamilyModel(model string) bool {
	l := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(model), "models/"))
	return strings.HasPrefix(l, "claude-") || strings.HasPrefix(l, "gemini-") || strings.HasPrefix(l, "gpt-oss-")
}

func isFastCodexSlug(model string) bool {
	l := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(l, "astra") || strings.Contains(l, "terra") || strings.Contains(l, "mini")
}

func splitCodexEffortSuffix(model string) (base, effort string) {
	cleaned := strings.TrimSpace(model)
	lower := strings.ToLower(cleaned)
	for _, eff := range []string{"max", "xhigh", "high", "medium", "low", "minimal"} {
		suffix := "-" + eff
		if strings.HasSuffix(lower, suffix) {
			b := cleaned[:len(cleaned)-len(suffix)]
			if b != "" && !strings.EqualFold(b, "gpt-3.1-pro") && !strings.EqualFold(b, "gemini-3.1-pro") {
				return b, eff
			}
		}
	}
	return cleaned, ""
}

func normalizeAuthPref(authPref string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(authPref)) {
	case "", "auto":
		return "auto", nil
	case "credits_first", "background", "autopilot":
		return "credits_first", nil
	case "api_key", "apikey", "credits":
		return "api_key", nil
	case "relay":
		return "relay", nil
	case "oauth":
		return "oauth", nil
	default:
		return "", fmt.Errorf("unknown Codex auth mode %q", authPref)
	}
}

type routeStep struct {
	Backend       string
	AcctFilter    string
	AuthPref      string
	Tier          string
	PromoFallback bool
}

// PlanChatRoutes returns the ordered backend/auth attempts for /v1/chat/completions.
func PlanChatRoutes(decision RouteDecision, acctFilter, authPref string) ([]routeStep, error) {
	normAuth, err := normalizeAuthPref(authPref)
	if err != nil {
		return nil, err
	}
	pinned := strings.TrimSpace(acctFilter) != ""

	if decision.Tier == TierBackground && decision.Explicit {
		if normAuth == "api_key" {
			return []routeStep{{
				Backend:    BackendCodex,
				AcctFilter: acctFilter,
				AuthPref:   "api_key",
				Tier:       TierBackground,
			}}, nil
		}
		if normAuth == "credits_first" {
			steps := []routeStep{{
				Backend:    BackendCodex,
				AcctFilter: acctFilter,
				AuthPref:   "api_key",
				Tier:       TierBackground,
			}}
			if isAgyFamilyModel(decision.RequestedModel) {
				steps = append(steps, routeStep{
					Backend:       BackendAgy,
					AcctFilter:    acctFilter,
					AuthPref:      "oauth",
					Tier:          TierBackground,
					PromoFallback: true,
				})
				if !pinned {
					steps = append(steps, routeStep{
						Backend:       BackendCodex,
						AcctFilter:    "",
						AuthPref:      "oauth",
						Tier:          TierBackground,
						PromoFallback: true,
					})
				}
				return steps, nil
			}
			steps = append(steps, routeStep{
				Backend:       BackendCodex,
				AcctFilter:    acctFilter,
				AuthPref:      "oauth",
				Tier:          TierBackground,
				PromoFallback: true,
			})
			return steps, nil
		}
		// Strict subscription-first: OAuth seats first, API credits fallback only when OAuth exhausted.
		if isAgyFamilyModel(decision.RequestedModel) {
			steps := []routeStep{{
				Backend:    BackendAgy,
				AcctFilter: acctFilter,
				AuthPref:   "oauth",
				Tier:       TierBackground,
			}}
			if !pinned {
				steps = append(steps, routeStep{
					Backend:    BackendCodex,
					AcctFilter: "",
					AuthPref:   normAuth,
					Tier:       TierBackground,
				})
			}
			return steps, nil
		}
		steps := []routeStep{{
			Backend:    BackendCodex,
			AcctFilter: acctFilter,
			AuthPref:   normAuth,
			Tier:       TierBackground,
		}}
		if !pinned && normAuth == "auto" {
			steps = append(steps, routeStep{
				Backend:       BackendAgy,
				AcctFilter:    "",
				AuthPref:      "oauth",
				Tier:          TierBackground,
				PromoFallback: true,
			})
		}
		return steps, nil
	}

	if decision.ProfileModel {
		steps := []routeStep{{
			Backend:    BackendCodex,
			AcctFilter: acctFilter,
			AuthPref:   authPref,
			Tier:       TierPrimary,
		}}
		if normAuth == "auto" {
			steps = append(steps, routeStep{
				Backend:    BackendAgy,
				AcctFilter: acctFilter,
				AuthPref:   "oauth",
				Tier:       TierPrimary,
			})
		}
		return steps, nil
	}

	if isAgyFamilyModel(decision.RequestedModel) {
		return []routeStep{{
			Backend:    BackendAgy,
			AcctFilter: acctFilter,
			AuthPref:   "oauth",
			Tier:       decision.Tier,
		}}, nil
	}
	return []routeStep{{
		Backend:    BackendCodex,
		AcctFilter: acctFilter,
		AuthPref:   authPref,
		Tier:       decision.Tier,
	}}, nil
}

func responseModelFor(reqModel string, d RouteDecision, servedModel string) string {
	trimmed := strings.TrimSpace(reqModel)
	if servedModel != "" && (trimmed == "" || d.ProfileModel || (d.Explicit && d.Tier == TierBackground)) {
		return servedModel
	}
	if trimmed == "" {
		return servedModel
	}
	return reqModel
}

func (d RouteDecision) APIKeyModel() string {
	if !d.ProfileModel && d.RequestedModel != "" && !isAgyFamilyModel(d.RequestedModel) {
		base, _ := splitCodexEffortSuffix(d.RequestedModel)
		lower := strings.ToLower(base)
		codexOnly := (strings.HasPrefix(lower, "gpt-6") && lower != DefaultCodexModel) || strings.HasPrefix(lower, "gpt-5.6") ||
			strings.Contains(lower, "-codex") || lower == "codex"
		if !codexOnly {
			if d.Tier == TierBackground && d.Explicit && !isCheapOpenAIModel(lower) {
				return DefaultAPIKeyBackgroundModel
			}
			return base
		}
	}
	if d.Tier == TierBackground {
		return DefaultAPIKeyBackgroundModel
	}
	return DefaultAPIKeyPrimaryModel
}

func relayModelFor(d RouteDecision, requestedModel string, acct codex.StoredAccount) (string, bool) {
	req := strings.TrimPrefix(strings.TrimSpace(requestedModel), "models/")
	if req == "" {
		req = strings.TrimPrefix(strings.TrimSpace(d.RequestedModel), "models/")
	}
	if !d.ProfileModel && req != "" && !isAgyFamilyModel(req) {
		base, _ := splitCodexEffortSuffix(req)
		if acct.HasModelAllowlist() {
			if acct.SupportsModel(req) {
				return req, true
			}
			if base != req && acct.SupportsModel(base) {
				return base, true
			}
			return "", false
		}
		if d.Tier == TierBackground && d.Explicit && !isCheapOpenAIModel(strings.ToLower(base)) {
			return DefaultAPIKeyBackgroundModel, true
		}
		return base, true
	}
	fallbackModel := d.APIKeyModel()
	if acct.HasModelAllowlist() {
		if acct.SupportsModel(fallbackModel) {
			return fallbackModel, true
		}
		if d.ProfileModel && len(acct.AuthData.Models) > 0 {
			return acct.AuthData.Models[0], true
		}
		return "", false
	}
	return fallbackModel, true
}

func codexOAuthModelFor(d RouteDecision, codexHome string) (string, string) {
	entries := LoadCodexModelEntries(codexHome)
	primaryCodex, fastCodex := primaryAndFastCodex(entries)
	if d.ProfileModel || d.RequestedModel == "" || isAgyFamilyModel(d.RequestedModel) {
		if d.Tier == TierBackground {
			return fastCodex, "low"
		}
		return primaryCodex, defaultEffortForModel(primaryCodex)
	}
	model := strings.TrimPrefix(strings.TrimSpace(d.RequestedModel), "models/")
	_, upstream, eff := resolveCodexModel(model, entries, primaryCodex, fastCodex)
	if d.Tier == TierBackground {
		if d.Explicit && !isFastCodexSlug(upstream) {
			return fastCodex, "low"
		}
		if eff == "" || d.Explicit {
			eff = "low"
		}
	}
	return upstream, eff
}

func agyModelFor(d RouteDecision, upstreamModel string) string {
	if d.ProfileModel || upstreamModel == "" || !isAgyFamilyModel(upstreamModel) {
		if d.Tier == TierBackground {
			return DefaultAgyFlashModel
		}
		return DefaultAgyPrimaryModel
	}
	if d.Tier == TierBackground && d.Explicit && !isFlashAgyModel(upstreamModel) {
		return DefaultAgyFlashModel
	}
	return upstreamModel
}

// RouterModelEntries exposes virtual task-aware smart-router model IDs on /v1/models.
func RouterModelEntries() []ModelEntry {
	mimes := defaultImageMimeTypes()
	return []ModelEntry{
		{
			ModelID:            ModelProfileAuto,
			DisplayName:        "QuotaSwitch Smart Router (Auto)",
			Description:        "Strict subscription-first routing: OAuth seats first, falling back to API credits above the safety floor only when OAuth is exhausted",
			Provider:           "quotaswitch",
			MaxTokens:          500000,
			MaxOutputTokens:    65536,
			SupportsThinking:   boolPtr(true),
			ThinkingBudget:     32768,
			SupportedMimeTypes: mimes,
			SupportsImages:     boolPtr(true),
		},
		{
			ModelID:            ModelProfilePrimary,
			DisplayName:        "QuotaSwitch Smart Router (Primary)",
			Description:        "Prefers the highest-headroom OAuth seat; falls back to API credits above the safety floor only when OAuth is exhausted",
			Provider:           "quotaswitch",
			MaxTokens:          500000,
			MaxOutputTokens:    65536,
			SupportsThinking:   boolPtr(true),
			ThinkingBudget:     32768,
			SupportedMimeTypes: mimes,
			SupportsImages:     boolPtr(true),
		},
		{
			ModelID:            ModelProfileBackground,
			DisplayName:        "QuotaSwitch Smart Router (Background)",
			Description:        "Uses secondary OAuth seats first, falling back to API credits above the safety floor only when OAuth seats are exhausted",
			Provider:           "quotaswitch",
			MaxTokens:          272000,
			MaxOutputTokens:    65536,
			SupportsThinking:   boolPtr(true),
			ThinkingBudget:     16384,
			SupportedMimeTypes: mimes,
			SupportsImages:     boolPtr(true),
		},
	}
}

type RouterStats struct {
	PrimaryRequests       atomic.Int64
	BackgroundRequests    atomic.Int64
	PromoCreditRequests   atomic.Int64
	PromoFallbackRequests atomic.Int64
}

func (s *RouterStats) Record(tier, authMode string, promoFallback bool) {
	if s == nil {
		return
	}
	if strings.EqualFold(tier, TierBackground) {
		s.BackgroundRequests.Add(1)
	} else {
		s.PrimaryRequests.Add(1)
	}
	if authMode == codex.AuthModeAPIKey || authMode == "api_key" {
		s.PromoCreditRequests.Add(1)
	} else if promoFallback {
		s.PromoFallbackRequests.Add(1)
	}
}

type RoutingTierTarget struct {
	Tier     string `json:"tier"`
	Mode     string `json:"mode"`
	Provider string `json:"provider,omitempty"`
	Account  string `json:"account,omitempty"`
	Model    string `json:"model,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

type CodexCreditTarget struct {
	Account        string     `json:"account"`
	Mode           string     `json:"mode"`
	Model          string     `json:"model"`
	RemainingUSD   float64    `json:"remaining_usd"`
	UsableUSD      float64    `json:"usable_usd"`
	SafetyFloorUSD float64    `json:"safety_floor_usd"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
}

type CodexRelayTarget struct {
	Account        string     `json:"account"`
	BaseURL        string     `json:"base_url"`
	WireAPI        string     `json:"wire_api,omitempty"`
	Models         []string   `json:"models,omitempty"`
	RemainingUSD   *float64   `json:"remaining_usd,omitempty"`
	UsableUSD      *float64   `json:"usable_usd,omitempty"`
	SafetyFloorUSD float64    `json:"safety_floor_usd"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
}

func (r CodexRelayTarget) SupportsModel(model string) bool {
	if len(r.Models) == 0 {
		return true
	}
	cleaned := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	if cleaned == "" {
		return true
	}
	base, _ := splitCodexEffortSuffix(cleaned)
	for _, allowed := range r.Models {
		norm := strings.TrimPrefix(strings.TrimSpace(allowed), "models/")
		if strings.EqualFold(norm, cleaned) || (base != cleaned && strings.EqualFold(norm, base)) {
			return true
		}
	}
	return false
}

type RoutingSummary struct {
	CodexOAuthStatus        string             `json:"codex_oauth_status"`
	CodexOAuthDisabled      bool               `json:"codex_oauth_disabled"`
	CodexOAuthCooldownUntil *time.Time         `json:"codex_oauth_cooldown_until,omitempty"`
	CodexCredit             *CodexCreditTarget `json:"codex_credit"`
	CodexRelay              *CodexRelayTarget  `json:"codex_relay,omitempty"`
	CodexRelays             []CodexRelayTarget `json:"codex_relays,omitempty"`
	OAuthCandidates         int                `json:"oauth_candidates"`
	HealthWriteFailed       bool               `json:"health_write_failed"`
	AutopilotState          string             `json:"autopilot_state"`
	Primary                 RoutingTierTarget  `json:"primary"`
	Background              RoutingTierTarget  `json:"background"`
	PrimaryRequests         int64              `json:"primary_requests"`
	BackgroundRequests      int64              `json:"background_requests"`
	PromoCreditRequests     int64              `json:"promo_credit_requests"`
	PromoFallbackRequests   int64              `json:"promo_fallback_requests"`
}

func (p *Pool) preferAgyPrimary(acctFilter, authPref string) bool {
	if p == nil {
		return false
	}
	normAuth, err := normalizeAuthPref(authPref)
	if err != nil || normAuth != "auto" {
		return false
	}
	codexCands, _ := p.CodexCandidatesForTier(acctFilter, "oauth", TierPrimary)
	agyCands, _ := p.AgyCandidatesForTier(acctFilter, TierPrimary)
	if len(codexCands) == 0 {
		return len(agyCands) > 0
	}
	if len(agyCands) == 0 {
		return false
	}
	c, hasC := p.codexHeadroom(codexCands[0].Account)
	aPct, hasA := p.SeatHeadroom(BackendAgy, agyCands[0].ID)
	return hasA && (!hasC || aPct > c.remainingPct)
}

func (p *Pool) RoutingSummary(codexHome string, stats *RouterStats) (RoutingSummary, *CreditsReport, error) {
	out := RoutingSummary{
		AutopilotState: "idle",
		Primary:        RoutingTierTarget{Tier: TierPrimary, Mode: "unavailable"},
		Background:     RoutingTierTarget{Tier: TierBackground, Mode: "unavailable"},
	}
	if stats != nil {
		out.PrimaryRequests = stats.PrimaryRequests.Load()
		out.BackgroundRequests = stats.BackgroundRequests.Load()
		out.PromoCreditRequests = stats.PromoCreditRequests.Load()
		out.PromoFallbackRequests = stats.PromoFallbackRequests.Load()
	}
	if p == nil {
		return out, nil, nil
	}
	gate, gateStatus := p.CodexOAuthGate()
	out.CodexOAuthStatus = gateStatus
	out.CodexOAuthDisabled = gateStatus == codex.OAuthPoolStatusDisabled
	if gate != nil && gate.CooldownUntil != nil {
		cu := *gate.CooldownUntil
		out.CodexOAuthCooldownUntil = &cu
	}

	primaryCodex, fastCodex := primaryAndFastCodex(LoadCodexModelEntries(codexHome))
	codexOAuth, _ := p.CodexCandidatesForTier("", "oauth", TierPrimary)
	for _, seat := range codexOAuth {
		// Routing is capacity telemetry. A temporary request cooldown does not
		// make a seat unhealthy or remove it from the pool. Hard quota state is
		// still excluded by codexCandidatesForRequest and the headroom check.
		if e, known := p.codexHeadroom(seat.Account); !known || e.remainingPct > CodexSessionReservePct {
			out.OAuthCandidates++
		}
	}
	p.health.mu.Lock()
	out.HealthWriteFailed = p.health.writeFailed
	p.health.mu.Unlock()
	agyPrimary, _ := p.AgyCandidatesForTier("", TierPrimary)

	// Determine primary interactive seat target (highest headroom across Codex & Antigravity).
	bestCodexPct, hasCodexPct := -1, false
	if len(codexOAuth) > 0 {
		if e, ok := p.codexHeadroom(codexOAuth[0].Account); ok {
			bestCodexPct, hasCodexPct = e.remainingPct, true
		}
	}
	bestAgyPct, hasAgyPct := -1, false
	if len(agyPrimary) > 0 {
		if pct, ok := p.SeatHeadroom(BackendAgy, agyPrimary[0].ID); ok {
			bestAgyPct, hasAgyPct = pct, true
		}
	}

	chooseAgyPrimary := len(codexOAuth) == 0 && len(agyPrimary) > 0
	if len(codexOAuth) > 0 && len(agyPrimary) > 0 && hasAgyPct && (!hasCodexPct || bestAgyPct > bestCodexPct) {
		chooseAgyPrimary = true
	}
	switch {
	case chooseAgyPrimary:
		detail := "primary seat"
		if hasAgyPct {
			detail = fmt.Sprintf("%d%% headroom", bestAgyPct)
		}
		out.Primary = RoutingTierTarget{
			Tier:     TierPrimary,
			Mode:     "oauth_headroom_first",
			Provider: BackendAgy,
			Account:  agyPrimary[0].DisplayName,
			Model:    DefaultAgyPrimaryModel,
			Detail:   detail,
		}
	case len(codexOAuth) > 0:
		detail := "primary seat"
		if hasCodexPct {
			detail = fmt.Sprintf("%d%% headroom", bestCodexPct)
		}
		out.Primary = RoutingTierTarget{
			Tier:     TierPrimary,
			Mode:     "oauth_headroom_first",
			Provider: BackendCodex,
			Account:  codexOAuth[0].DisplayName,
			Model:    primaryCodex,
			Detail:   detail,
		}
	}

	// Candidate reconciliation above may have imported a live API key into an empty store.
	credits, creditsErr := p.CreditsSummary()
	var activePrimaryCredit, activeBackgroundCredit *AccountCreditStatus
	var activeRelay *AccountCreditStatus
	if credits != nil {
		for i := range credits.Accounts {
			st := &credits.Accounts[i]
			if st.IsRelay {
				if st.spendable(0) {
					if activeRelay == nil {
						activeRelay = st
					}
					target := CodexRelayTarget{
						Account:        registry.SafeAlias(st.Alias, st.ID),
						BaseURL:        st.BaseURL,
						WireAPI:        st.WireAPI,
						Models:         st.Models,
						SafetyFloorUSD: st.SafetyFloorUSD,
						ExpiresAt:      st.ExpiresAt,
					}
					if st.rawGrantUSD > 0 {
						rem := st.RemainingUSD
						usable := st.UsableUSD
						target.RemainingUSD = &rem
						target.UsableUSD = &usable
					}
					out.CodexRelays = append(out.CodexRelays, target)
				}
				continue
			}
			if activeBackgroundCredit == nil && st.spendable(creditReserveBackgroundUSD) {
				activeBackgroundCredit = st
			}
			if activePrimaryCredit == nil && st.spendable(creditReservePrimaryUSD) {
				activePrimaryCredit = st
			}
			if out.CodexCredit == nil && st.rawGrantUSD > 0 && st.spendable(creditReservePrimaryUSD) {
				out.CodexCredit = &CodexCreditTarget{
					Account:        registry.SafeAlias(st.Alias, st.ID),
					Mode:           CreditFallback,
					Model:          DefaultCodexModel,
					RemainingUSD:   st.RemainingUSD,
					UsableUSD:      st.UsableUSD,
					SafetyFloorUSD: st.SafetyFloorUSD,
					ExpiresAt:      st.ExpiresAt,
				}
			}
		}
		if len(out.CodexRelays) > 0 {
			cp := out.CodexRelays[0]
			out.CodexRelay = &cp
		}
	}

	creditLabel := func(st *AccountCreditStatus) (string, string) {
		name := st.Alias
		if name == "" {
			name = st.Email
		}
		if name == "" {
			name = st.ID
		}
		detail := fmt.Sprintf("$%.2f left ($%.2f usable)", st.RemainingUSD, st.UsableUSD)
		if st.DaysUntilExpiry != nil {
			detail = fmt.Sprintf("$%.2f left ($%.2f usable) · %.1fd", st.RemainingUSD, st.UsableUSD, *st.DaysUntilExpiry)
		}
		return name, detail
	}

	relayLabel := func(st *AccountCreditStatus) (string, string, string) {
		name := st.Alias
		if name == "" {
			name = st.ID
		}
		model := DefaultAPIKeyPrimaryModel
		if len(st.Models) > 0 {
			model = st.Models[0]
		}
		detail := st.BaseURL
		if st.rawGrantUSD > 0 {
			detail = fmt.Sprintf("%s · $%.2f usable", st.BaseURL, st.UsableUSD)
		}
		return name, model, detail
	}

	// Strict 3-tier order: (1) OAuth seats -> (2) official API credits -> (3) third-party relays.
	switch {
	case len(codexOAuth) > 0:
		cand := codexOAuth[0]
		// Background demotes the active seat only among ready candidates.
		if cand.Active && len(codexOAuth) > 1 && !p.isCoolingDown(BackendCodex, codexOAuth[1].ID, p.now()) {
			cand = codexOAuth[1]
		}
		detail := "secondary seat"
		if cand.Active {
			detail = "shared seat"
		}
		if activeBackgroundCredit != nil || activeRelay != nil {
			out.AutopilotState = "oauth_first_credit_fallback"
		} else {
			out.AutopilotState = "oauth_only"
		}
		out.Background = RoutingTierTarget{
			Tier:     TierBackground,
			Mode:     "oauth_first",
			Provider: BackendCodex,
			Account:  cand.DisplayName,
			Model:    fastCodex,
			Detail:   detail,
		}
	case len(agyPrimary) > 0:
		cand := agyPrimary[0]
		// Background demotes the active seat only among ready candidates.
		if cand.Active && len(agyPrimary) > 1 && !p.isCoolingDown(BackendAgy, agyPrimary[1].ID, p.now()) {
			cand = agyPrimary[1]
		}
		detail := "secondary Flash seat"
		if cand.Active {
			detail = "Flash bucket"
		}
		if activeBackgroundCredit != nil || activeRelay != nil {
			out.AutopilotState = "oauth_first_credit_fallback"
		} else {
			out.AutopilotState = "oauth_only"
		}
		out.Background = RoutingTierTarget{
			Tier:     TierBackground,
			Mode:     "oauth_first",
			Provider: BackendAgy,
			Account:  cand.DisplayName,
			Model:    DefaultAgyFlashModel,
			Detail:   detail,
		}
	case activeBackgroundCredit != nil:
		name, detail := creditLabel(activeBackgroundCredit)
		out.AutopilotState = CreditFallback
		out.Background = RoutingTierTarget{
			Tier:     TierBackground,
			Mode:     CreditFallback,
			Provider: "openai-api-key",
			Account:  name,
			Model:    DefaultAPIKeyBackgroundModel,
			Detail:   detail,
		}
	case activeRelay != nil:
		name, model, detail := relayLabel(activeRelay)
		out.AutopilotState = "relay_fallback"
		out.Background = RoutingTierTarget{
			Tier:     TierBackground,
			Mode:     "relay_fallback",
			Provider: "codex-relay",
			Account:  name,
			Model:    model,
			Detail:   detail,
		}
	}
	if out.Primary.Mode == "unavailable" {
		if activePrimaryCredit != nil {
			name, detail := creditLabel(activePrimaryCredit)
			out.Primary = RoutingTierTarget{
				Tier:     TierPrimary,
				Mode:     "api_credits_only",
				Provider: "openai-api-key",
				Account:  name,
				Model:    DefaultAPIKeyPrimaryModel,
				Detail:   detail,
			}
		} else if activeRelay != nil {
			name, model, detail := relayLabel(activeRelay)
			out.Primary = RoutingTierTarget{
				Tier:     TierPrimary,
				Mode:     "relay_fallback",
				Provider: "codex-relay",
				Account:  name,
				Model:    model,
				Detail:   detail,
			}
		}
	}
	return out, credits, creditsErr
}

func extractCodexStreamHeadroom(ev map[string]any) (int, bool) {
	rl, ok := ev["rate_limits"].(map[string]any)
	if !ok {
		rl = ev
	}
	minRem := 100
	found := false
	for _, key := range []string{"primary_window", "secondary_window"} {
		win, ok := rl[key].(map[string]any)
		if !ok {
			continue
		}
		rawUsed, exists := win["used_percent"]
		if !exists {
			continue
		}
		var used float64
		switch v := rawUsed.(type) {
		case float64:
			used = v
		case int:
			used = float64(v)
		default:
			continue
		}
		rem := int(math.Round(100 - used))
		if rem < 0 {
			rem = 0
		} else if rem > 100 {
			rem = 100
		}
		if !found || rem < minRem {
			minRem = rem
			found = true
		}
	}
	return minRem, found
}
